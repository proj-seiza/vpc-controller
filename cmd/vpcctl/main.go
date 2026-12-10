// Command vpcctl reconciles the EVPN/VXLAN VPC described by a JSON spec on the
// node it runs on.
//
// The dataplane is programmed with netlink. The control plane is generated as a
// complete frr.conf and installed as a file; FRR picks it up when the daemons
// restart. vtysh is only used to read status.
//
// It is meant to be executed inside each fabric node (for example with
// containerlab + docker exec), where it programs the local kernel and writes
// the local FRR configuration.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/proj-seiza/vpc-controller/pkg/frr"
	"github.com/proj-seiza/vpc-controller/pkg/nat"
	"github.com/proj-seiza/vpc-controller/pkg/netlinkd"
	"github.com/proj-seiza/vpc-controller/pkg/vpc"
	"github.com/proj-seiza/vpc-controller/pkg/xdp"
)

const usage = `vpcctl manages an EVPN/VXLAN VPC on the local node.

usage: vpcctl <command> [flags]

commands:
  apply      reconcile the node towards the spec (writes frr.conf)
  delete     remove the tenant configuration from the node
  plan       print the dataplane calls and the generated frr.conf
  status     show the IS-IS neighbours, EVPN sessions and VNI table
  validate   check the spec and print a summary

flags:
  --spec PATH        spec file, "-" for stdin (default "spec.json")
  --node NAME        fabric node to act on (default: the hostname)
  --frr-conf PATH    generated configuration file (default /etc/frr/frr.conf)
  --reload MODE      how FRR picks the file up: vtysh|command|none (default vtysh)
  --reload-command C command to run when --reload=command
  --vtysh PATH       vtysh binary, used for status only (default "vtysh")
  --timeout DUR      timeout for a single operation (default 20s)
  --verbose          log every netdev change
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "vpcctl:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("missing command")
	}
	command := args[0]

	switch command {
	case "-h", "--help", "help":
		fmt.Print(usage)
		return nil
	case "apply", "delete", "plan", "status", "validate":
	default:
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("unknown command %q", command)
	}

	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		specPath  = fs.String("spec", "spec.json", "spec file, - for stdin")
		nodeName  = fs.String("node", "", "fabric node name (default: hostname)")
		frrConf   = fs.String("frr-conf", frr.DefaultConfigPath, "generated configuration file")
		reload    = fs.String("reload", string(frr.ReloadVtysh), "reload mode: vtysh|command|none")
		reloadCmd = fs.String("reload-command", "", "command to run when --reload=command")
		vtyshBin  = fs.String("vtysh", "vtysh", "vtysh binary (status only)")
		timeout   = fs.Duration("timeout", frr.DefaultReloadTimeout, "timeout for a single operation")
		verbose   = fs.Bool("verbose", false, "log every netdev change")
		dryRun    = fs.Bool("dry-run", false, "plan only")
	)
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	spec, err := loadSpec(*specPath)
	if err != nil {
		return err
	}
	spec.Normalize()
	if err := spec.Validate(); err != nil {
		return err
	}

	// Only the commands that act on a node need one; validate only looks at
	// the fabric as a whole.
	var node string
	if command != "validate" {
		node, err = resolveNode(*nodeName)
		if err != nil {
			return err
		}
		if _, ok := spec.Node(node); !ok {
			return fmt.Errorf("node %q is not part of the fabric (nodes: %s)", node, strings.Join(spec.NodeNames(), ", "))
		}
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	links := netlinkd.New()
	links.Log = logger

	writer := &frr.FileConfig{
		Path:    *frrConf,
		Reload:  frr.ReloadPolicy(*reload),
		Command: strings.Fields(*reloadCmd),
		Timeout: *timeout,
		Log:     logger,
	}
	controller := vpc.NewController(links, writer)
	controller.Log = logger
	controller.Sysctl = links
	controller.Query = &frr.Client{Binary: *vtyshBin, Timeout: *timeout}
	controller.NAT = natApplier{}
	controller.Services = serviceApplier{}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	switch command {
	case "validate":
		printSummary(spec)
		return nil

	case "plan":
		calls, cfg, err := controller.Plan(spec, node)
		if err != nil {
			return err
		}
		printPlan(node, *frrConf, calls, cfg)
		return nil

	case "apply":
		if *dryRun {
			calls, cfg, err := controller.Plan(spec, node)
			if err != nil {
				return err
			}
			printPlan(node, *frrConf, calls, cfg)
			return nil
		}
		if err := controller.Apply(ctx, spec, node); err != nil {
			return err
		}
		fmt.Printf("applied %d vpc(s) on %s\n", len(spec.VPCsForNode(node)), node)
		return nil

	case "delete":
		if err := controller.Delete(ctx, spec, node); err != nil {
			return err
		}
		fmt.Printf("deleted %d vpc(s) on %s\n", len(spec.VPCsForNode(node)), node)
		return nil

	case "status":
		st, err := controller.Status(ctx, spec, node)
		if err != nil {
			return err
		}
		printStatus(st)
		return nil
	}
	return nil
}

// serviceApplier adapts the XDP package to the controller interface.
type serviceApplier struct{}

func (serviceApplier) ApplyServices(_ context.Context, bindings []vpc.ServiceBinding) error {
	for _, b := range bindings {
		if len(b.VIPs) == 0 {
			if err := xdp.Detach(b.Front); err != nil {
				return err
			}
			if err := xdp.Detach(b.Backend); err != nil {
				return err
			}
			continue
		}
		vips := make([]xdp.VIP, len(b.VIPs))
		for i, v := range b.VIPs {
			vips[i] = xdp.VIP{Address: v.Address, Port: v.Port, Backend: v.Backend, BackendPort: v.BackendPort}
		}
		prog, err := xdp.Load(vips)
		if err != nil {
			return err
		}
		if err := prog.Attach(b.Front, b.Backend); err != nil {
			prog.Close()
			return err
		}
		// The programs are attached through netlink, so they keep running
		// after the handles are released.
		if err := prog.Close(); err != nil {
			return err
		}
	}
	return nil
}

// natApplier adapts the nftables package to the controller interface.
type natApplier struct{}

func (natApplier) ApplyNAT(ctx context.Context, rules []vpc.NATRuleSpec) error {
	payload := make([]nat.Rule, len(rules))
	for i, r := range rules {
		payload[i] = nat.Rule{Source: r.Source, Destination: r.Destination, SNAT: r.SNAT}
	}
	return nat.Apply(ctx, payload)
}

func loadSpec(path string) (*vpc.Spec, error) {
	var (
		data []byte
		err  error
	)
	if path == "-" {
		data, err = os.ReadFile("/dev/stdin")
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("read spec: %w", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	var spec vpc.Spec
	if err := dec.Decode(&spec); err != nil {
		return nil, fmt.Errorf("parse spec %s: %w", path, err)
	}
	return &spec, nil
}

func resolveNode(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	host, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("cannot determine node name, pass --node: %w", err)
	}
	return host, nil
}

func printSummary(spec *vpc.Spec) {
	fmt.Printf("fabric asn %d, isis area %s, %d node(s): %s\n",
		spec.Fabric.ASN, spec.Fabric.ISISArea, len(spec.Fabric.Nodes), strings.Join(spec.NodeNames(), ", "))
	for _, n := range spec.Fabric.Nodes {
		fmt.Printf("  node %-8s loopback %-12s isis net %s\n", n.Name, n.Loopback, n.ISISNET)
	}
	for _, v := range spec.VPCs {
		fmt.Printf("  vpc %s l3vni %d vrf %s gateway mac %s\n", v.Name, v.L3VNI, v.VRF(), v.GatewayMAC)
		for _, sg := range v.Segments {
			fmt.Printf("    segment %-8s l2vni %-6d subnet %-16s gateway %s\n", sg.Name, sg.L2VNI, sg.Subnet, sg.Gateway)
			for _, node := range spec.NodeNames() {
				if vlan, ok := sg.VLANs[node]; ok {
					fmt.Printf("      %-10s vlan %d\n", node, vlan)
				}
			}
		}
		for _, ep := range v.ExternalPeers {
			fmt.Printf("    external peer %-15s as %-6d on %s:%s\n", ep.Peer, ep.RemoteAS, ep.Node, ep.Interface)
		}
	}
}

func printPlan(node, path string, calls []string, cfg []byte) {
	fmt.Printf("# plan for node %s\n", node)
	fmt.Println("## dataplane (netlink)")
	for _, c := range calls {
		fmt.Println("  " + c)
	}
	fmt.Printf("## control plane (%s)\n", path)
	fmt.Print(string(cfg))
}

func printStatus(st *vpc.NodeStatus) {
	fmt.Printf("node %s\n", st.Node)
	fmt.Println("isis neighbors:")
	if len(st.ISIS) == 0 {
		fmt.Println("  (none)")
	}
	for _, n := range st.ISIS {
		fmt.Printf("  %s level %s via %s %s\n", n.SystemID, n.Level, n.IfName, n.State)
	}
	fmt.Println("evpn peers:")
	if len(st.Peers) == 0 {
		fmt.Println("  (none)")
	}
	for _, p := range st.Peers {
		fmt.Printf("  %s as %d %s up %s pfx %s\n", p.Address, p.ASN, p.State, p.UpDown, p.Prefixes)
	}
	fmt.Println("vnis:")
	if len(st.VNIs) == 0 {
		fmt.Println("  (none)")
	}
	for _, v := range st.VNIs {
		fmt.Printf("  vni %d type %s if %s vrf %s\n", v.VNI, v.Type, v.VxlanIf, v.VRF)
	}
}
