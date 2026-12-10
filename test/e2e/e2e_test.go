//go:build containerlab

// Package e2e exercises the controller against a real containerlab fabric: two
// FRR VTEPs joined by an IS-IS underlay, each with a host behind it.
//
//	go test -tags containerlab ./test/e2e/ -v -timeout 20m
//
// The test deploys the lab itself unless VPC_LAB_SKIP_DEPLOY=1 is set, in which
// case an already deployed lab is reused.
package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/proj-seiza/vpc-controller/pkg/vpc"
)

// segmentVNIs lists the L2VNIs each leaf is expected to carry. The "cache"
// segment lives only on leaf2, so leaf1 must learn its subnet through EVPN.
var (
	segmentVNIs = map[string][]string{
		"leaf1": {"10010", "10030"},
		"leaf2": {"10010", "10011", "10030", "10040"},
	}
	// The shared VPC's L3VNI exists on every node that imports it, even when
	// the node carries none of its segments.
	vpcVNIs = []string{"20010", "20020", "20030"}
)

// Nodes of the lab and the docker container that backs each one.
var containers = map[string]string{
	"leaf1":   "clab-vpc-lab-leaf1",
	"leaf2":   "clab-vpc-lab-leaf2",
	"client1": "clab-vpc-lab-client1",
	"client2": "clab-vpc-lab-client2",
	"edge":    "clab-vpc-lab-edge",
}

// backend selects how the lab is deployed: "containerlab" (default) or
// "docker", which reproduces the same topology with docker networks and only
// needs docker API access.
var (
	backend  string
	labFile  string
	vpcctl   string
	specFile string
)

func TestMain(m *testing.M) {
	backend = os.Getenv("VPC_LAB_BACKEND")
	if backend == "" {
		backend = "containerlab"
	}
	if backend != "containerlab" && backend != "docker" {
		fmt.Fprintf(os.Stderr, "unknown VPC_LAB_BACKEND %q\n", backend)
		os.Exit(1)
	}

	var err error
	labFile, err = filepath.Abs("../lab/lab.clab.yml")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	specPath := "../spec/lab.json"
	if backend == "docker" {
		// Same topology, different underlay addressing so that the addresses
		// are assignable by the docker IPAM.
		specPath = "../spec/docker-lab.json"
	}
	specFile, err = filepath.Abs(specPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	vpcctl, err = buildBinary()
	if err != nil {
		fmt.Fprintln(os.Stderr, "build vpcctl:", err)
		os.Exit(1)
	}

	deployed := false
	if os.Getenv("VPC_LAB_SKIP_DEPLOY") == "" {
		if err := deploy(); err != nil {
			fmt.Fprintln(os.Stderr, "deploy lab:", err)
			os.Exit(1)
		}
		deployed = true
	}

	code := m.Run()

	if deployed && os.Getenv("VPC_LAB_KEEP") == "" {
		if err := destroy(); err != nil {
			fmt.Fprintln(os.Stderr, "destroy lab:", err)
		}
	}
	os.Exit(code)
}

func buildBinary() (string, error) {
	dir, err := os.MkdirTemp("", "vpcctl")
	if err != nil {
		return "", err
	}
	out := filepath.Join(dir, "vpcctl")
	cmd := exec.Command("go", "build", "-o", out, "./cmd/vpcctl")
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w: %s", err, b)
	}
	return out, nil
}

func deploy() error {
	if backend == "docker" {
		return deployDocker()
	}
	return deployContainerlab()
}

func destroy() error {
	if backend == "docker" {
		return destroyDocker()
	}
	return destroyContainerlab()
}

// clabCmd returns the command used to run containerlab. The default is the
// containerlab binary in PATH; VPC_CLAB_CMD points at a wrapper when
// containerlab has to be driven from a privileged container, for example when
// the caller cannot use sudo.
func clabCmd(args ...string) (string, error) {
	base := []string{"containerlab"}
	if v := os.Getenv("VPC_CLAB_CMD"); v != "" {
		base = strings.Fields(v)
	}
	out, err := exec.Command(base[0], append(base[1:], args...)...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w: %s", strings.Join(base, " "), strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

func deployContainerlab() error {
	_, err := clabCmd("deploy", "-t", labFile)
	return err
}

func destroyContainerlab() error {
	_, err := clabCmd("destroy", "-t", labFile, "--cleanup")
	return err
}

// --- helpers ---------------------------------------------------------------

func sh(t *testing.T, command string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(command, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	out := stdout.String() + stderr.String()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", command, strings.Join(args, " "), err, out)
	}
	return out, nil
}

func mustSh(t *testing.T, command string, args ...string) string {
	t.Helper()
	out, err := sh(t, command, args...)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return out
}

func container(node string) string {
	c, ok := containers[node]
	if !ok {
		return node
	}
	return c
}

// execIn runs a command inside a lab node.
func execIn(t *testing.T, node string, args ...string) (string, error) {
	t.Helper()
	return sh(t, "docker", append([]string{"exec", container(node)}, args...)...)
}

func mustExecIn(t *testing.T, node string, args ...string) string {
	t.Helper()
	out, err := execIn(t, node, args...)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return out
}

// shell runs a shell line inside a lab node.
func shell(t *testing.T, node, script string) (string, error) {
	t.Helper()
	return execIn(t, node, "/bin/sh", "-c", script)
}

func mustShell(t *testing.T, node, script string) string {
	t.Helper()
	out, err := shell(t, node, script)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return out
}

// installAgent copies vpcctl and the spec into every leaf.
func installAgent(t *testing.T) {
	t.Helper()
	for _, leaf := range []string{"leaf1", "leaf2"} {
		mustSh(t, "docker", "cp", vpcctl, container(leaf)+":/usr/local/bin/vpcctl")
		mustSh(t, "docker", "cp", specFile, container(leaf)+":/tmp/spec.json")
		mustExecIn(t, leaf, "chmod", "0755", "/usr/local/bin/vpcctl")
	}
}

func applyNode(t *testing.T, node string) string {
	t.Helper()
	return mustExecIn(t, node, "/usr/local/bin/vpcctl", "apply", "--spec", "/tmp/spec.json", "--node", node)
}

func deleteNode(t *testing.T, node string) string {
	t.Helper()
	return mustExecIn(t, node, "/usr/local/bin/vpcctl", "delete", "--spec", "/tmp/spec.json", "--node", node)
}

func vtysh(t *testing.T, node, command string) string {
	t.Helper()
	return mustExecIn(t, node, "vtysh", "-c", command)
}

// waitFor polls cond until it is true or the timeout expires.
func waitFor(t *testing.T, what string, timeout time.Duration, cond func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		ok, detail := cond()
		if ok {
			return
		}
		last = detail
		time.Sleep(2 * time.Second)
	}
	t.Fatalf("timed out after %s waiting for %s\nlast observation:\n%s", timeout, what, last)
}

// applyFabric installs the agent, prepares the service backend and reconciles
// both leaves.
func applyFabric(t *testing.T) {
	t.Helper()
	installAgent(t)
	setupServiceBackend(t, "leaf2")
	t.Log(applyNode(t, "leaf1"))
	t.Log(applyNode(t, "leaf2"))
}

// setupServiceBackend builds the nginx side of the XDP DNAT: a network
// namespace with a veth towards the node, and nginx listening on the backend
// address. The node side of the veth (svc0) is what the controller attaches the
// reverse DNAT program to.
func setupServiceBackend(t *testing.T, node string) {
	t.Helper()
	mustShell(t, node, `
set -e
ip netns add svc 2>/dev/null || true
ip link add svc0 type veth peer name svc1 2>/dev/null || true
ip link set svc1 netns svc 2>/dev/null || true
ip addr add 10.99.0.1/24 dev svc0 2>/dev/null || true
ip link set svc0 up
ip netns exec svc ip addr add 10.99.0.2/24 dev svc1 2>/dev/null || true
ip netns exec svc ip link set svc1 up
ip netns exec svc ip link set lo up
ip netns exec svc ip route add default via 10.99.0.1 2>/dev/null || true

# containerlab nodes have no default route; add one so that apk can fetch
ip route show default | grep -q . || ip route add default via 172.20.20.1 2>/dev/null || true
command -v nginx >/dev/null 2>&1 || apk add --no-cache nginx >/dev/null 2>&1
# The reverse DNAT adjusts the checksum incrementally, so the replies must not
# carry a partial (offloaded) checksum.
command -v ethtool >/dev/null 2>&1 || apk add --no-cache ethtool >/dev/null 2>&1
ip netns exec svc ethtool -K svc1 tx off 2>/dev/null || true
mkdir -p /run/nginx /var/log/nginx
cat > /etc/nginx/http.d/vpc.conf <<'CONF'
server {
    listen 10.99.0.2:8080;
    location / {
        return 200 "vpc service ok\n";
    }
}
CONF
pkill nginx 2>/dev/null || true
sleep 0.3
ip netns exec svc nginx -g 'daemon off;' >/var/log/nginx/vpc.log 2>&1 &
sleep 1
`)
}

// configureHosts tags the host interfaces with the VLAN that its leaf uses for
// each segment. This is what makes the per-node VLAN visible end to end:
// client1 speaks 110/210/310, client2 speaks 120/220/320, and each pair is the
// same segment.
func configureHosts(t *testing.T) {
	t.Helper()

	type hostIface struct {
		vlan int
		ip   string
	}
	hosts := map[string]struct {
		ifaces []hostIface
		gwDev  string // interface that carries the anycast gateway subnet
	}{
		// client1 is in red/web and blue/app only. It has no local interface
		// for red/db, so reaching it requires routing through the L3VNI.
		"client1": {
			ifaces: []hostIface{
				{vlan: 110, ip: "10.10.10.10/24"},
				{vlan: 310, ip: "10.30.30.10/24"},
			},
			gwDev: "eth1.110",
		},
		"client2": {
			ifaces: []hostIface{
				{vlan: 120, ip: "10.10.10.11/24"},
				{vlan: 220, ip: "10.20.20.11/24"},
				{vlan: 320, ip: "10.30.30.11/24"},
				// shared services segment, global address space
				{vlan: 530, ip: "203.0.113.11/24"},
			},
			gwDev: "eth1.120",
		},
	}

	for node, host := range hosts {
		var b strings.Builder
		b.WriteString("set -e\n")
		b.WriteString("ip link set eth1 up\n")
		for _, it := range host.ifaces {
			// Tests share the lab, so the configuration must be replayable.
			fmt.Fprintf(&b, "ip link show eth1.%d >/dev/null 2>&1 || ip link add link eth1 name eth1.%d type vlan id %d\n", it.vlan, it.vlan, it.vlan)
			fmt.Fprintf(&b, "ip link set eth1.%d up\n", it.vlan)
			fmt.Fprintf(&b, "ip addr add %s dev eth1.%d 2>/dev/null || true\n", it.ip, it.vlan)
		}
		// One default route is enough: the anycast gateway routes to the
		// segments this host does not have locally. "replace" is needed because
		// docker already installed a default route on the trunk interface.
		fmt.Fprintf(&b, "ip route replace default via 10.10.10.1 dev %s\n", host.gwDev)
		mustShell(t, node, b.String())
	}
}

// --- tests -----------------------------------------------------------------

// TestISISUnderlay proves the underlay is up before anything else: the two
// leaves must form an IS-IS adjacency over eth1.
func TestISISUnderlay(t *testing.T) {
	applyFabric(t)

	for _, leaf := range []string{"leaf1", "leaf2"} {
		leaf := leaf
		waitFor(t, "an IS-IS adjacency on "+leaf, 90*time.Second, func() (bool, string) {
			out := vtysh(t, leaf, "show isis neighbor")
			return strings.Contains(out, "eth1") && strings.Contains(out, " Up "), out
		})
	}

	// The loopbacks must be reachable over the underlay, which is what the
	// EVPN sessions are built on.
	waitFor(t, "leaf1 to reach leaf2's loopback over the underlay", 60*time.Second, func() (bool, string) {
		out, err := execIn(t, "leaf1", "ping", "-c", "2", "-W", "2", "10.0.0.12")
		return err == nil, out
	})
}

// TestApplyConverges applies the spec on both leaves and checks that each node
// got exactly its own VLAN for each segment.
func TestApplyConverges(t *testing.T) {
	applyFabric(t)

	// Per node VLANs: the same segments, different VLANs on each leaf.
	want := map[string]map[string]string{
		"leaf1": {"eth2.110": "110", "eth2.310": "310"},
		"leaf2": {"eth2.120": "120", "eth2.220": "220", "eth2.320": "320"},
	}
	for node, ifaces := range want {
		for iface, vlan := range ifaces {
			out := mustShell(t, node, "ip -d link show "+iface)
			if !hasVLAN(out, vlan) {
				t.Fatalf("%s %s: expected vlan id %s, got:\n%s", node, iface, vlan, out)
			}
		}
	}

	// No cross contamination between the nodes.
	if out, _ := shell(t, "leaf1", "ip -d link show eth2.120"); hasVLAN(out, "120") {
		t.Fatalf("leaf1 unexpectedly has leaf2's VLAN 120:\n%s", out)
	}
	if out, _ := shell(t, "leaf2", "ip -d link show eth2.110"); hasVLAN(out, "110") {
		t.Fatalf("leaf2 unexpectedly has leaf1's VLAN 110:\n%s", out)
	}

	// One VXLAN device per VNI, bound to the node loopback. A segment that
	// only exists on leaf2 must not leak onto leaf1.
	for _, leaf := range []string{"leaf1", "leaf2"} {
		for _, vni := range segmentVNIs[leaf] {
			assertContains(t, mustShell(t, leaf, "ip -d link show vx"+vni), "id "+vni, leaf+" vx"+vni)
		}
		for _, vni := range vpcVNIs {
			assertContains(t, mustShell(t, leaf, "ip -d link show vx"+vni), "id "+vni, leaf+" vx"+vni)
		}
	}
	if out, _ := shell(t, "leaf1", "ip link show vx10011"); strings.Contains(out, "vx10011") &&
		!strings.Contains(out, "does not exist") {
		t.Fatalf("leaf1 must not have the leaf2-only segment:\n%s", out)
	}
	assertContains(t, mustShell(t, "leaf1", "ip -d link show vx10010"), "local 10.0.0.11", "leaf1 vtep address")
	assertContains(t, mustShell(t, "leaf2", "ip -d link show vx10010"), "local 10.0.0.12", "leaf2 vtep address")

	// The segment bridges and the L3VNI bridge live in the tenant VRF.
	assertContains(t, mustShell(t, "leaf1", "ip -d link show br10010"), "vrf-red", "leaf1 segment bridge in vrf")

	// The anycast gateway answers ARP/ND from the EVPN table: every segment
	// VXLAN port has neighbour suppression on.
	for _, leaf := range []string{"leaf1", "leaf2"} {
		for _, vni := range segmentVNIs[leaf] {
			out := mustShell(t, leaf, "bridge -d link show dev vx"+vni)
			assertContains(t, out, "neigh_suppress on", leaf+" vx"+vni+" neigh_suppress")
		}
	}
	assertContains(t, mustShell(t, "leaf1", "ip -d link show br20010"), "vrf-red", "leaf1 l3vni bridge in vrf")

	// Re-applying must converge without error.
	if out := applyNode(t, "leaf1"); !strings.Contains(out, "applied") {
		t.Fatalf("second apply failed:\n%s", out)
	}
}

// TestEVPNControlPlane checks that the EVPN sessions come up over the loopbacks
// and that zebra learned every L2VNI plus both L3VNIs from the kernel.
func TestEVPNControlPlane(t *testing.T) {
	applyFabric(t)

	waitFor(t, "the EVPN session between the loopbacks", 120*time.Second, func() (bool, string) {
		out := vtysh(t, "leaf1", "show bgp l2vpn evpn summary")
		return strings.Contains(out, "10.0.0.12") && !strings.Contains(out, "Active") && !strings.Contains(out, "Idle"), out
	})

	for _, leaf := range []string{"leaf1", "leaf2"} {
		leaf := leaf
		waitFor(t, "zebra to know every VNI on "+leaf, 120*time.Second, func() (bool, string) {
			out := vtysh(t, leaf, "show evpn vni")
			for _, vni := range append(append([]string{}, segmentVNIs[leaf]...), vpcVNIs...) {
				if !strings.Contains(out, vni) {
					return false, out
				}
			}
			return true, out
		})
	}

	// The L3VNIs must be bound to their tenant VRFs, and the L2VNIs must be
	// recognised as L2. The library parses the same output it reports from
	// `vpcctl status`.
	for _, leaf := range []string{"leaf1", "leaf2"} {
		out := vtysh(t, leaf, "show evpn vni")
		vnis := vpc.ParseEVPNVNIs(out)
		checkVNI(t, leaf, vnis, 20010, "L3", "vrf-red")
		checkVNI(t, leaf, vnis, 20020, "L3", "vrf-blue")
		checkVNI(t, leaf, vnis, 10010, "L2", "vrf-red")
		checkVNI(t, leaf, vnis, 10030, "L2", "vrf-blue")
		checkVNI(t, leaf, vnis, 20030, "L3", "vrf-shared")
		if leaf == "leaf2" {
			checkVNI(t, leaf, vnis, 10011, "L2", "vrf-red")
			checkVNI(t, leaf, vnis, 10040, "L2", "vrf-shared")
		}
	}

	// Head end replication: the remote VTEP must be known for the segment.
	waitFor(t, "leaf1 to learn leaf2's VTEP for VNI 10010", 120*time.Second, func() (bool, string) {
		out := vtysh(t, "leaf1", "show evpn vni 10010")
		return strings.Contains(out, "10.0.0.12"), out
	})
}

// TestCrossLeafL2 is the dataplane proof: two hosts in the same segment,
// separated by the fabric, on different VLANs, can reach each other. It runs
// once per segment, including a segment of the second VPC.
func TestCrossLeafL2(t *testing.T) {
	applyFabric(t)
	configureHosts(t)

	segments := map[string]string{
		"red/web":  "10.10.10.11",
		"blue/app": "10.30.30.11",
	}
	for name, target := range segments {
		target := target
		waitFor(t, "client1 to reach client2 in "+name, 120*time.Second, func() (bool, string) {
			out, err := shell(t, "client1", "ping -c 3 -W 2 "+target)
			return err == nil && !strings.Contains(out, "100% packet loss"), out
		})
	}
}

// TestAnycastGatewayMAC checks that both hosts resolve the distributed gateway
// to the same anycast MAC, which is what makes it a distributed gateway.
func TestAnycastGatewayMAC(t *testing.T) {
	applyFabric(t)
	configureHosts(t)

	waitFor(t, "both hosts to resolve the gateway to the anycast MAC", 120*time.Second, func() (bool, string) {
		var detail string
		for _, client := range []string{"client1", "client2"} {
			out, err := execIn(t, client, "ping", "-c", "2", "-W", "2", "10.10.10.1")
			if err != nil || strings.Contains(out, "100% packet loss") {
				return false, out
			}
			neigh, err := shell(t, client, "ip neigh show 10.10.10.1")
			if err != nil || !strings.Contains(strings.ToLower(neigh), "aa:bb:cc:00:00:01") {
				return false, neigh
			}
			detail += client + ": " + neigh
		}
		return true, detail
	})
}

// TestRoutedTraffic proves the IP-VRF carries routed traffic between VTEPs.
// client1 has no interface in red/db, so reaching 10.20.20.11 requires the
// type 5 route that leaf2 advertises, the L3VNI, and the anycast gateway.
func TestRoutedTraffic(t *testing.T) {
	applyFabric(t)
	configureHosts(t)

	// leaf1 must install the leaf2-only subnet in the tenant VRF.
	waitFor(t, "leaf1 to install the leaf2-only subnet from a type 5 route", 150*time.Second, func() (bool, string) {
		out := vtysh(t, "leaf1", "show ip route vrf vrf-red")
		return strings.Contains(out, "10.20.20.0/24") && strings.Contains(out, "B>*"), out
	})

	// Leaf2 must advertise it as an EVPN type 5 route.
	waitFor(t, "leaf2 to advertise the leaf2-only subnet as a type 5 route", 60*time.Second, func() (bool, string) {
		out := vtysh(t, "leaf2", "show bgp l2vpn evpn route type prefix")
		return strings.Contains(out, "10.20.20.0") && strings.Contains(out, "[5]:"), out
	})

	// client1 (red/web on leaf1) reaches client2 (red/db on leaf2) only if the
	// routed path over the L3VNI works.
	waitFor(t, "client1 to reach the leaf2-only segment", 150*time.Second, func() (bool, string) {
		out, err := shell(t, "client1", "ping -c 3 -W 2 10.20.20.11")
		return err == nil && !strings.Contains(out, "100% packet loss"), out
	})

	// And the return path must work too.
	waitFor(t, "client2 to reach client1 across the fabric", 150*time.Second, func() (bool, string) {
		out, err := shell(t, "client2", "ping -c 3 -W 2 10.10.10.10")
		return err == nil && !strings.Contains(out, "100% packet loss"), out
	})
}

// TestSharedSegment proves that a shared services VPC with global addresses is
// reachable from the tenant VPCs through VRF route leaking (FRR "import vrf").
//
// The shared segment only exists on leaf2, so client1 has neither an interface
// nor a connected route for 203.0.113.0/24: the packet must be leaked into
// vrf-red on leaf1 and carried over the shared VPC's L3VNI.
func TestSharedSegment(t *testing.T) {
	applyFabric(t)
	configureHosts(t)

	// leaf1 carries no shared segment, but the imported VPC gives it the VRF
	// and the L3VNI the leaked route needs.
	assertContains(t, mustShell(t, "leaf1", "ip -d link show vx20030"), "id 20030", "leaf1 shared L3VNI")
	if out, _ := shell(t, "leaf1", "ip link show vx10040"); strings.Contains(out, "vx10040") &&
		!strings.Contains(out, "does not exist") {
		t.Fatalf("leaf1 must not carry the shared segment's L2VNI:\n%s", out)
	}

	// leaf1 reaches the shared prefix through a route pointing at the
	// imported VRF device (no BGP leak, so nothing is re-advertised to EVPN).
	waitFor(t, "leaf1 to cross-reference the shared VRF", 150*time.Second, func() (bool, string) {
		out := vtysh(t, "leaf1", "show ip route vrf vrf-red")
		return strings.Contains(out, "203.0.113.0/24") && strings.Contains(out, "vrf-shared"), out
	})

	// The shared VRF must learn the prefix over its own L3VNI, otherwise the
	// cross-reference has nothing to resolve against.
	waitFor(t, "leaf1 to learn the shared prefix over the L3VNI", 150*time.Second, func() (bool, string) {
		out := vtysh(t, "leaf1", "show ip route vrf vrf-shared")
		return strings.Contains(out, "203.0.113.0/24"), out
	})

	// And the tenant prefixes are cross-referenced back from the shared VRF.
	waitFor(t, "leaf2 to cross-reference the tenant VRF from vrf-shared", 150*time.Second, func() (bool, string) {
		out := vtysh(t, "leaf2", "show ip route vrf vrf-shared")
		return strings.Contains(out, "10.10.10.0/24") && strings.Contains(out, "vrf-red"), out
	})

	waitFor(t, "client1 to reach the shared services host", 150*time.Second, func() (bool, string) {
		out, err := shell(t, "client1", "ping -c 3 -W 2 203.0.113.11")
		return err == nil && !strings.Contains(out, "100% packet loss"), out
	})
}

// configureEdge sets up the router outside the fabric. It is deliberately not
// managed by the controller: in a real deployment this is the provider or
// customer router.
func configureEdge(t *testing.T) {
	t.Helper()
	mustShell(t, "edge", "ip link set eth1 up; ip addr add 198.51.100.2/24 dev eth1 2>/dev/null || true")
	mustExecIn(t, "edge", "vtysh",
		"-c", "configure terminal",
		"-c", "router bgp 64500",
		"-c", "no bgp ebgp-requires-policy",
		"-c", "bgp router-id 198.51.100.2",
		"-c", "neighbor 198.51.100.3 remote-as 65000",
		"-c", "address-family ipv4 unicast",
		"-c", "neighbor 198.51.100.3 activate",
		"-c", "exit-address-family",
		"-c", "end")
}

// TestExternalBGP checks the session towards a router outside the fabric and
// that the VPC's segments are advertised to it, including a segment that only
// exists on the other leaf (so it has to travel EVPN first, then eBGP).
func TestExternalBGP(t *testing.T) {
	applyFabric(t)
	configureEdge(t)

	// The session lives inside the tenant VRF on the fabric side.
	waitFor(t, "the eBGP session towards the edge router", 150*time.Second, func() (bool, string) {
		out := vtysh(t, "leaf1", "show bgp vrf vrf-red summary")
		if !strings.Contains(out, "198.51.100.2") {
			return false, out
		}
		return !strings.Contains(out, "Active") && !strings.Contains(out, "Idle"), out
	})

	// The segment local to leaf1.
	waitFor(t, "the edge router to learn the local segment", 120*time.Second, func() (bool, string) {
		out := vtysh(t, "edge", "show ip route")
		return strings.Contains(out, "10.10.10.0/24"), out
	})

	// The segment that only exists on leaf2: EVPN carries it to leaf1, which
	// then advertises it to the external peer.
	waitFor(t, "the edge router to learn the leaf2-only segment", 150*time.Second, func() (bool, string) {
		out := vtysh(t, "edge", "show ip route")
		return strings.Contains(out, "10.20.20.0/24"), out
	})

	// Only the configured VPC is exported, never another tenant's segment.
	if out := vtysh(t, "edge", "show ip route"); strings.Contains(out, "10.30.30.0/24") {
		t.Fatalf("the edge router must not receive another VPC's segment:\n%s", out)
	}
	if out := vtysh(t, "edge", "show ip route"); strings.Contains(out, "203.0.113.0/24") {
		t.Fatalf("the edge router must not receive the shared VPC's segment:\n%s", out)
	}
}

// TestNAT checks that a VPC can be source NATed into another VPC.
//
// client1 (red/web) connects to the shared host: the shared host must see the
// translation address 203.0.113.100 instead of the tenant address.
func TestNAT(t *testing.T) {
	applyFabric(t)
	configureHosts(t)

	// The shared segment is reachable (this also proves the return path of the
	// translated address).
	waitFor(t, "client1 to reach the shared host", 150*time.Second, func() (bool, string) {
		out, err := shell(t, "client1", "ping -c 2 -W 2 203.0.113.11")
		return err == nil && !strings.Contains(out, "100% packet loss"), out
	})

	// Listen on the shared host and connect from the tenant VPC. The
	// connection is held open so that the peer address can be observed.
	mustShell(t, "client2", "pkill nc 2>/dev/null; sleep 1; nc -l -p 9999 >/tmp/nc.out 2>&1 &")
	defer shell(t, "client2", "pkill nc")
	mustShell(t, "client1", "(sleep 8) | nc -w 10 203.0.113.11 9999 >/dev/null 2>&1 &")

	// 203.0.113.100 is CB007164, printed byte swapped by the kernel as
	// 647100CB. The listener is dual stack, so the accepted socket shows up
	// in tcp6 with a v4 mapped address.
	waitFor(t, "the shared host to see the translated source address", 45*time.Second, func() (bool, string) {
		out, err := shell(t, "client2", "cat /proc/net/tcp /proc/net/tcp6 2>/dev/null")
		if err != nil {
			return false, out
		}
		return strings.Contains(strings.ToUpper(out), "647100CB"), out
	})

	// The tenant address must not leak to the shared host.
	out, _ := shell(t, "client2", "cat /proc/net/tcp /proc/net/tcp6 2>/dev/null")
	if strings.Contains(strings.ToUpper(out), "0A0A0A0A") {
		t.Fatalf("the tenant address leaked through the NAT:\n%s", out)
	}
}

// TestServiceVIP checks the eBPF/XDP DNAT: a request to the VIP on port 80 is
// handed to nginx on the node and the reply comes back to the VPC.
func TestServiceVIP(t *testing.T) {
	applyFabric(t)
	configureHosts(t)

	// The VIP is a /32 in the red VRF on leaf2, so EVPN attracts the traffic
	// there and the XDP program on the VNI device rewrites it.
	waitFor(t, "leaf1 to learn the service VIP", 120*time.Second, func() (bool, string) {
		out := vtysh(t, "leaf1", "show ip route vrf vrf-red")
		return strings.Contains(out, "10.50.50.100/32"), out
	})

	waitFor(t, "client1 to fetch the VIP through the XDP DNAT", 120*time.Second, func() (bool, string) {
		out, err := shell(t, "client1", "wget -q -O - -T 3 http://10.50.50.100/")
		return err == nil && strings.Contains(out, "vpc service ok"), out
	})
}

// TestDeleteRemovesDataplane checks that the teardown really removes the VXLAN
// devices and leaves the underlay and the other node alone.
func TestDeleteRemovesDataplane(t *testing.T) {
	applyFabric(t)

	mustExecIn(t, "leaf1", "ip", "link", "show", "vx10010")

	if out := deleteNode(t, "leaf1"); !strings.Contains(out, "deleted") {
		t.Fatalf("delete failed:\n%s", out)
	}

	for _, iface := range []string{"vx10010", "vx10011", "vx20010", "br10010", "br20010", "vrf-red"} {
		out, _ := shell(t, "leaf1", "ip link show "+iface)
		if strings.Contains(out, iface) && !strings.Contains(out, "does not exist") {
			t.Errorf("%s survived the delete:\n%s", iface, out)
		}
	}
	// leaf2 is untouched.
	assertContains(t, mustExecIn(t, "leaf2", "ip", "link", "show", "vx10010"), "vx10010", "leaf2 vxlan")
	// The underlay survives.
	assertContains(t, vtysh(t, "leaf1", "show isis neighbor"), "eth1", "underlay after delete")
}

// TestPlanStable guards against the plan depending on where it is computed.
func TestPlanStable(t *testing.T) {
	installAgent(t)
	hostOut := mustSh(t, vpcctl, "plan", "--spec", specFile, "--node", "leaf1")
	containerOut := mustExecIn(t, "leaf1", "/usr/local/bin/vpcctl", "plan", "--spec", "/tmp/spec.json", "--node", "leaf1")
	if hostOut != containerOut {
		t.Fatalf("plan differs between host and container\n--- host ---\n%s\n--- container ---\n%s", hostOut, containerOut)
	}

	var spec map[string]any
	if err := json.Unmarshal([]byte(mustRead(t, specFile)), &spec); err != nil {
		t.Fatalf("spec is not valid json: %v", err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// hasVLAN reports whether "ip -d link show" described a VLAN device with the
// given id. iproute2 prints "vlan protocol 802.1Q id 110" and older versions
// "vlan id 110", so both are accepted.
func hasVLAN(out, vlan string) bool {
	if !strings.Contains(out, "vlan ") {
		return false
	}
	return strings.Contains(out, "protocol 802.1Q id "+vlan) || strings.Contains(out, "vlan id "+vlan)
}

// checkVNI asserts that a VNI is known with the expected type and tenant VRF.
func checkVNI(t *testing.T, node string, vnis []vpc.VNIStatus, vni uint32, wantType, wantVRF string) {
	t.Helper()
	for _, v := range vnis {
		if v.VNI != vni {
			continue
		}
		if v.Type != wantType || v.VRF != wantVRF {
			t.Fatalf("%s: vni %d = type %s vrf %q, want type %s vrf %q",
				node, vni, v.Type, v.VRF, wantType, wantVRF)
		}
		return
	}
	t.Fatalf("%s: vni %d not found", node, vni)
}

func assertContains(t *testing.T, haystack, needle, what string) {
	t.Helper()
	if !strings.Contains(haystack, needle) {
		t.Fatalf("%s: expected to find %q in:\n%s", what, needle, haystack)
	}
}
