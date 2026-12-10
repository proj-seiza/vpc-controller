package vpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
)

// Controller reconciles the kernel dataplane and the FRR configuration of one
// node towards a Spec.
//
// The control plane is file based: the controller renders the complete frr.conf
// for the node and hands it to the ConfigApplier, which writes it and makes the
// daemons reload. Nothing is pushed command by command into vtysh.
//
// A Controller is bound to a single node's network and control planes: call it
// inside the node (a container, a VM, a network namespace) or through whatever
// remote execution mechanism you use to enter that node.
type Controller struct {
	// Links programs the dataplane and is required.
	Links LinkManager
	// Config installs the FRR configuration and is required.
	Config ConfigApplier
	// Query answers operational commands. It is only needed for Status.
	Query QueryRunner
	// NAT installs the cross VPC translation rules. It is optional.
	NAT NATApplier
	// Services installs the XDP DNAT for VIPs served by nginx. It is
	// optional.
	Services ServiceApplier
	// Sysctl is optional. When set, the kernel tunables the EVPN dataplane
	// needs (reverse path filtering) are applied before the links are created.
	Sysctl SysctlWriter
	// Log receives progress records. It may be nil.
	Log *slog.Logger
}

// NewController returns a Controller.
func NewController(links LinkManager, config ConfigApplier) *Controller {
	return &Controller{Links: links, Config: config}
}

func (c *Controller) log() *slog.Logger {
	if c.Log == nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return c.Log
}

// Apply reconciles the named nodes, or every node when none is named.
func (c *Controller) Apply(ctx context.Context, s *Spec, nodes ...string) error {
	targets, spec, err := c.prepare(s, nodes)
	if err != nil {
		return err
	}
	for _, node := range targets {
		if err := c.applyNode(ctx, spec, node); err != nil {
			return fmt.Errorf("node %q: %w", node, err)
		}
		c.log().Info("node reconciled", "node", node, "vpcs", len(spec.VPCsForNode(node)))
	}
	return nil
}

// Delete removes the tenant configuration from the named nodes, or from every
// node when none is named. The underlay and the EVPN overlay survive.
func (c *Controller) Delete(ctx context.Context, s *Spec, nodes ...string) error {
	targets, spec, err := c.prepare(s, nodes)
	if err != nil {
		return err
	}
	for _, node := range targets {
		if err := c.deleteNode(ctx, spec, node); err != nil {
			return fmt.Errorf("node %q: %w", node, err)
		}
		c.log().Info("node deleted", "node", node)
	}
	return nil
}

// Plan returns the dataplane calls and the generated frr.conf for a node,
// without touching anything. It powers --dry-run and makes the result
// reviewable before it is applied.
func (c *Controller) Plan(s *Spec, node string) (links []string, config []byte, err error) {
	spec := s.Clone()
	spec.Normalize()
	if err := spec.Validate(); err != nil {
		return nil, nil, err
	}
	if _, ok := spec.Node(node); !ok {
		return nil, nil, fmt.Errorf("unknown node %q", node)
	}

	rec := NewRecordingLinkManager()
	control := &recordingConfig{}
	planner := &Controller{Links: rec, Config: control, Log: c.Log}
	if c.Sysctl != nil {
		planner.Sysctl = rec
	}
	if c.NAT != nil {
		planner.NAT = rec
	}
	if c.Services != nil {
		planner.Services = rec
	}
	if err := planner.applyNode(context.Background(), spec, node); err != nil {
		return nil, nil, err
	}
	return rec.Calls(), control.config, nil
}

func (c *Controller) prepare(s *Spec, nodes []string) ([]string, *Spec, error) {
	if c.Links == nil {
		return nil, nil, errors.New("controller has no LinkManager")
	}
	if c.Config == nil {
		return nil, nil, errors.New("controller has no ConfigApplier")
	}
	// Normalize and validate a copy so that the caller's spec is never
	// mutated and concurrent callers cannot observe half defaulted values.
	spec := s.Clone()
	spec.Normalize()
	if err := spec.Validate(); err != nil {
		return nil, nil, err
	}
	return spec.resolveTargets(nodes)
}

func (s *Spec) resolveTargets(nodes []string) ([]string, *Spec, error) {
	if len(nodes) == 0 {
		return s.NodeNames(), s, nil
	}
	for _, name := range nodes {
		if _, ok := s.Node(name); !ok {
			return nil, nil, fmt.Errorf("unknown node %q", name)
		}
	}
	return nodes, s, nil
}

func (c *Controller) applyNode(ctx context.Context, s *Spec, node string) error {
	n, ok := s.Node(node)
	if !ok {
		return fmt.Errorf("unknown node %q", node)
	}

	// --- underlay -------------------------------------------------------
	if n.Loopback.IsValid() {
		loop := netip.PrefixFrom(n.Loopback, 32)
		if err := c.Links.AddAddress(n.LoopbackDev, loop); err != nil {
			return fmt.Errorf("add %s to %s: %w", loop, n.LoopbackDev, err)
		}
		if err := c.Links.SetUp(n.LoopbackDev); err != nil {
			return fmt.Errorf("up %s: %w", n.LoopbackDev, err)
		}
	}
	for _, up := range sortedUplinks(n.Uplinks) {
		if err := c.Links.AddAddress(up.Interface, up.Address); err != nil {
			return fmt.Errorf("add %s to %s: %w", up.Address, up.Interface, err)
		}
		if err := c.Links.SetUp(up.Interface); err != nil {
			return fmt.Errorf("up %s: %w", up.Interface, err)
		}
	}

	if err := c.relaxReversePathFilter(s, node); err != nil {
		return err
	}

	// --- tenants --------------------------------------------------------
	for _, v := range s.VPCsForNode(node) {
		if err := c.applyVPC(v, node, n.Loopback, s.IsNATTarget(v.Name)); err != nil {
			return fmt.Errorf("vpc %q: %w", v.Name, err)
		}
	}

	if err := c.applyExternalPeers(s, node); err != nil {
		return err
	}

	if err := c.applyCrossVRFRoutes(s, node); err != nil {
		return err
	}

	if err := c.applyNAT(ctx, s, node); err != nil {
		return err
	}

	if err := c.applyServices(ctx, s, node); err != nil {
		return err
	}

	// --- control plane --------------------------------------------------
	// The configuration is generated as a whole and installed as a file.
	cfg, err := s.NodeConfig(node)
	if err != nil {
		return err
	}
	if err := c.Config.Apply(ctx, node, cfg); err != nil {
		return fmt.Errorf("write frr config: %w", err)
	}

	return nil
}

// relaxReversePathFilter turns off strict reverse path filtering for the
// interfaces created from now on. The FRR EVPN documentation requires it on the
// L3VNI dataplane: VXLAN decapsulated packets arrive on a device that is not
// the route's outgoing interface, and rp_filter would drop them.
func (c *Controller) relaxReversePathFilter(s *Spec, node string) error {
	if c.Sysctl == nil {
		return nil
	}
	if len(s.VPCsForNode(node)) == 0 {
		return nil
	}
	for _, key := range []string{
		"net.ipv4.conf.all.rp_filter",
		"net.ipv4.conf.default.rp_filter",
	} {
		if err := c.Sysctl.SetSysctl(key, "0"); err != nil {
			return fmt.Errorf("sysctl %s=0: %w", key, err)
		}
	}
	return nil
}

// applyVPC programs one VPC on one node: its IP-VRF first, then every segment
// the node participates in. The VLAN is the node's own VLAN for that segment:
// the same segment is a different VLAN everywhere, which is the point of the
// model.
func (c *Controller) applyVPC(v VPC, node string, local netip.Addr, natTarget bool) error {
	vrf := v.VRF()

	// The IP-VRF: a VRF device plus the L3VNI that carries routed traffic
	// between VTEPs. Its bridge holds nothing but the L3VNI VXLAN device and
	// has no address.
	if err := c.Links.EnsureVRF(vrf, v.VRFTable); err != nil {
		return fmt.Errorf("vrf %s: %w", vrf, err)
	}
	if err := c.Links.SetUp(vrf); err != nil {
		return fmt.Errorf("up %s: %w", vrf, err)
	}

	l3bridge := L3BridgeName(v.L3VNI)
	if err := c.Links.EnsureBridge(l3bridge, nil); err != nil {
		return fmt.Errorf("bridge %s: %w", l3bridge, err)
	}
	if err := c.Links.SetMaster(l3bridge, vrf); err != nil {
		return fmt.Errorf("enslave %s to %s: %w", l3bridge, vrf, err)
	}
	l3vxlan := VXLANName(v.L3VNI)
	if err := c.Links.EnsureVXLAN(l3vxlan, v.L3VNI, local, v.UDPPort, false); err != nil {
		return fmt.Errorf("vxlan %s: %w", l3vxlan, err)
	}
	if err := c.Links.SetMaster(l3vxlan, l3bridge); err != nil {
		return fmt.Errorf("enslave %s to %s: %w", l3vxlan, l3bridge, err)
	}
	if err := c.Links.SetUp(l3vxlan); err != nil {
		return fmt.Errorf("up %s: %w", l3vxlan, err)
	}
	if err := c.Links.SetUp(l3bridge); err != nil {
		return fmt.Errorf("up %s: %w", l3bridge, err)
	}

	// Each segment is an L2VNI: a bridge that doubles as the SVI for the
	// segment's anycast gateway.
	for _, sg := range v.SegmentsForNode(node) {
		vlan, _ := sg.VLANFor(node)

		bridge := L2BridgeName(sg.L2VNI)
		if err := c.Links.EnsureBridge(bridge, v.GatewayMACFor(node, sg.Name).HardwareAddr()); err != nil {
			return fmt.Errorf("bridge %s: %w", bridge, err)
		}
		if err := c.Links.SetMaster(bridge, vrf); err != nil {
			return fmt.Errorf("enslave %s to %s: %w", bridge, vrf, err)
		}
		if sg.Gateway.IsValid() && sg.Subnet.IsValid() {
			gw := netip.PrefixFrom(sg.Gateway, sg.Subnet.Bits())
			if err := c.Links.AddAddress(bridge, gw); err != nil {
				return fmt.Errorf("add %s to %s: %w", gw, bridge, err)
			}
		}

		vxlan := VXLANName(sg.L2VNI)
		if err := c.Links.EnsureVXLAN(vxlan, sg.L2VNI, local, v.UDPPort, false); err != nil {
			return fmt.Errorf("vxlan %s: %w", vxlan, err)
		}
		if err := c.Links.SetMaster(vxlan, bridge); err != nil {
			return fmt.Errorf("enslave %s to %s: %w", vxlan, bridge, err)
		}
		if err := c.Links.SetUp(vxlan); err != nil {
			return fmt.Errorf("up %s: %w", vxlan, err)
		}
		if v.AnycastEnabled() {
			// The anycast gateway answers ARP/ND from the EVPN table, so the
			// request never floods the fabric.
			if err := c.Links.SetNeighSuppress(vxlan, true); err != nil {
				return fmt.Errorf("neigh_suppress %s: %w", vxlan, err)
			}
		}

		// Access ports: a tagged sub-interface carrying this node's VLAN.
		for _, port := range sg.Ports[node] {
			access := AccessInterfaceName(port, vlan)
			if err := c.Links.EnsureVLAN(access, port, vlan); err != nil {
				return fmt.Errorf("vlan %s: %w", access, err)
			}
			if err := c.Links.SetMaster(access, bridge); err != nil {
				return fmt.Errorf("enslave %s to %s: %w", access, bridge, err)
			}
			if err := c.Links.SetUp(access); err != nil {
				return fmt.Errorf("up %s: %w", access, err)
			}
		}

		if err := c.Links.SetUp(bridge); err != nil {
			return fmt.Errorf("up %s: %w", bridge, err)
		}

		// A VPC that other VPCs NAT into has to answer ARP for the
		// translated address, even when the translation happens on another
		// node: the host sees the translated address as on-link.
		if natTarget {
			if err := c.enableProxyARP(bridge, vxlan); err != nil {
				return err
			}
		}
	}

	return nil
}

// applyExternalPeers prepares the links towards the routers outside the fabric.
// The peering port (or its VLAN sub-interface) is addressed and put in the
// tenant VRF so that the eBGP session is established inside that VRF.
func (c *Controller) applyExternalPeers(s *Spec, node string) error {
	for _, v := range s.VPCsForNode(node) {
		for _, ep := range v.ExternalPeersForNode(node) {
			link := ep.Interface
			if ep.VLAN != 0 {
				link = AccessInterfaceName(ep.Interface, ep.VLAN)
				if err := c.Links.EnsureVLAN(link, ep.Interface, ep.VLAN); err != nil {
					return fmt.Errorf("vpc %q: vlan %s: %w", v.Name, link, err)
				}
				if err := c.Links.SetUp(ep.Interface); err != nil {
					return fmt.Errorf("vpc %q: up %s: %w", v.Name, ep.Interface, err)
				}
			}
			if err := c.Links.AddAddress(link, ep.Address); err != nil {
				return fmt.Errorf("vpc %q: add %s to %s: %w", v.Name, ep.Address, link, err)
			}
			if err := c.Links.SetMaster(link, v.VRF()); err != nil {
				return fmt.Errorf("vpc %q: enslave %s to %s: %w", v.Name, link, v.VRF(), err)
			}
			if err := c.Links.SetUp(link); err != nil {
				return fmt.Errorf("vpc %q: up %s: %w", v.Name, link, err)
			}
		}
	}
	return nil
}

// applyServices programs the XDP DNAT that hands VIP traffic to nginx.
//
// The VIP is made local on the node (a /32 on the tenant VRF) so that EVPN
// attracts the traffic there; the front interface is the VPC's VNI device,
// where the routed traffic from the other VTEPs arrives.
func (c *Controller) applyServices(ctx context.Context, s *Spec, node string) error {
	if c.Services == nil {
		return nil
	}

	var bindings []ServiceBinding
	byPair := make(map[string]int)
	for _, v := range s.VPCsForNode(node) {
		for _, svc := range v.ServicesForNode(node) {
			if err := c.Links.AddAddress(v.VRF(), netip.PrefixFrom(svc.VIP, 32)); err != nil {
				return fmt.Errorf("vpc %q: add vip %s to %s: %w", v.Name, svc.VIP, v.VRF(), err)
			}
			// The backend port belongs to the tenant VRF: the DNATed packet
			// has to be routed to nginx inside that VRF, and the reply has to
			// come back through it.
			if err := c.Links.SetMaster(svc.BackendInterface, v.VRF()); err != nil {
				return fmt.Errorf("vpc %q: enslave %s to %s: %w", v.Name, svc.BackendInterface, v.VRF(), err)
			}
			if err := c.Links.SetUp(svc.BackendInterface); err != nil {
				return fmt.Errorf("vpc %q: up %s: %w", v.Name, svc.BackendInterface, err)
			}
			// The reverse DNAT rewrites the reply's source to the VIP, which
			// is a local address. The kernel drops such a packet as a martian
			// unless the backend interface accepts local sources.
			if err := c.enableAcceptLocal(svc.BackendInterface); err != nil {
				return err
			}
			front := v.FrontInterfaceFor(svc)
			key := front + "\x00" + svc.BackendInterface
			idx, ok := byPair[key]
			if !ok {
				bindings = append(bindings, ServiceBinding{Front: front, Backend: svc.BackendInterface})
				idx = len(bindings) - 1
				byPair[key] = idx
			}
			for _, p := range svc.Ports {
				bindings[idx].VIPs = append(bindings[idx].VIPs, ServiceVIP{
					Address:     svc.VIP,
					Port:        p.Port,
					Backend:     svc.Backend,
					BackendPort: p.BackendPort,
				})
			}
		}
	}

	if err := c.Services.ApplyServices(ctx, bindings); err != nil {
		return fmt.Errorf("xdp services: %w", err)
	}
	return nil
}

// enableAcceptLocal lets an interface accept packets whose source address is
// local to the node. The reverse DNAT needs it: the reply leaves nginx with the
// backend address and is rewritten to the VIP, which the node owns.
func (c *Controller) enableAcceptLocal(iface string) error {
	if c.Sysctl == nil {
		return nil
	}
	for key, value := range map[string]string{
		"net.ipv4.conf." + iface + ".accept_local": "1",
		"net.ipv4.conf." + iface + ".rp_filter":    "0",
	} {
		if err := c.Sysctl.SetSysctl(key, value); err != nil {
			return fmt.Errorf("sysctl %s=%s: %w", key, value, err)
		}
	}
	return nil
}

// enableProxyARP lets the segment answer ARP for addresses that it can route
// (the translated address of a NAT rule lives in another VRF, on another
// node), instead of letting the hosts on the segment see an unreachable
// neighbour.
func (c *Controller) enableProxyARP(links ...string) error {
	if c.Sysctl == nil {
		return nil
	}
	for _, link := range links {
		key := "net.ipv4.conf." + link + ".proxy_arp"
		if err := c.Sysctl.SetSysctl(key, "1"); err != nil {
			return fmt.Errorf("sysctl %s=1: %w", key, err)
		}
	}
	return nil
}

// applyNAT installs the source NAT rules of the node.
//
// A rule of VPC A towards VPC B translates A's sources into an address of B, so
// that B can route the replies back. The translated address is made local in
// B's VRF on this node (and therefore advertised into EVPN), which is what
// makes the return path work from any VTEP.
func (c *Controller) applyNAT(ctx context.Context, s *Spec, node string) error {
	if c.NAT == nil {
		return nil
	}

	var rules []NATRuleSpec
	for _, v := range s.VPCsForNode(node) {
		for _, r := range v.NATForNode(node) {
			target, ok := s.VPC(r.To)
			if !ok {
				continue
			}

			sources := r.Source
			if len(sources) == 0 {
				for _, sg := range v.Segments {
					if sg.Subnet.IsValid() {
						sources = append(sources, sg.Subnet)
					}
				}
			}
			dests := r.Destination
			if len(dests) == 0 {
				for _, sg := range target.Segments {
					if sg.Subnet.IsValid() {
						dests = append(dests, sg.Subnet)
					}
				}
			}

			for _, src := range sources {
				for _, dst := range dests {
					rules = append(rules, NATRuleSpec{Source: src, Destination: dst, SNAT: r.SNAT})
				}
			}

			if r.SNAT.IsValid() {
				// Hold the translated address locally in the target VRF so
				// that the reply is delivered here and conntrack can undo the
				// translation.
				if err := c.Links.AddAddress(target.VRF(), netip.PrefixFrom(r.SNAT, 32)); err != nil {
					return fmt.Errorf("vpc %q: add nat address %s to %s: %w", v.Name, r.SNAT, target.VRF(), err)
				}
			}
		}
	}

	if err := c.NAT.ApplyNAT(ctx, rules); err != nil {
		return fmt.Errorf("nat: %w", err)
	}
	return nil
}

// applyCrossVRFRoutes installs the routes that let a VPC reach the VPCs it
// imports (a shared services VPC, for example).
//
// The route points at the imported VRF device, so the kernel re-resolves the
// packet in that VRF's table. Nothing is exported to BGP, which keeps the
// imported prefixes out of EVPN and therefore out of the re-advertisement loop
// that "import vrf" would create.
func (c *Controller) applyCrossVRFRoutes(s *Spec, node string) error {
	for _, v := range s.VPCsForNode(node) {
		for _, dep := range v.ImportVRFs {
			imported, ok := s.VPC(dep)
			if !ok {
				continue
			}
			for _, sg := range imported.Segments {
				if !sg.Subnet.IsValid() {
					continue
				}
				if err := c.Links.EnsureRoute(v.VRFTable, sg.Subnet, imported.VRF()); err != nil {
					return fmt.Errorf("vpc %q: route %s via %s: %w", v.Name, sg.Subnet, imported.VRF(), err)
				}
			}
		}
	}
	return nil
}

func (c *Controller) deleteNode(ctx context.Context, s *Spec, node string) error {
	vpcs := s.VPCsForNode(node)

	// 1. Stop serving VIPs and translating before anything else disappears.
	if c.Services != nil {
		var detach []ServiceBinding
		for _, v := range s.VPCsForNode(node) {
			for _, svc := range v.ServicesForNode(node) {
				detach = append(detach, ServiceBinding{
					Front:   v.FrontInterfaceFor(svc),
					Backend: svc.BackendInterface,
				})
			}
		}
		if len(detach) > 0 {
			if err := c.Services.ApplyServices(ctx, detach); err != nil {
				return fmt.Errorf("xdp services: %w", err)
			}
		}
	}

	if c.NAT != nil {
		if err := c.NAT.ApplyNAT(ctx, nil); err != nil {
			return fmt.Errorf("nat: %w", err)
		}
	}

	// 2. Replace the node configuration with the fabric only version. The
	// tenant VRFs and their sessions disappear from frr.conf, and the daemons
	// reload it.
	cfg, err := s.NodeConfigFabricOnly(node)
	if err != nil {
		return err
	}
	if err := c.Config.Apply(ctx, node, cfg); err != nil {
		return fmt.Errorf("write frr config: %w", err)
	}

	// 3. Tear the dataplane down: segment devices, the L3VNI, the external
	// peer sub-interfaces and finally the tenant VRF itself. FRR derives the
	// VNI to VRF association from the kernel, so this has to follow the
	// configuration change.
	for i := len(vpcs) - 1; i >= 0; i-- {
		v := vpcs[i]
		segs := v.SegmentsForNode(node)
		for j := len(segs) - 1; j >= 0; j-- {
			sg := segs[j]
			vlan, ok := sg.VLANFor(node)
			if !ok {
				continue
			}
			for _, port := range sg.Ports[node] {
				access := AccessInterfaceName(port, vlan)
				if err := c.Links.DeleteLink(access); err != nil {
					return fmt.Errorf("delete %s: %w", access, err)
				}
			}
			if err := c.Links.DeleteLink(VXLANName(sg.L2VNI)); err != nil {
				return fmt.Errorf("delete %s: %w", VXLANName(sg.L2VNI), err)
			}
			if err := c.Links.DeleteLink(L2BridgeName(sg.L2VNI)); err != nil {
				return fmt.Errorf("delete %s: %w", L2BridgeName(sg.L2VNI), err)
			}
		}
		if err := c.Links.DeleteLink(VXLANName(v.L3VNI)); err != nil {
			return fmt.Errorf("delete %s: %w", VXLANName(v.L3VNI), err)
		}
		if err := c.Links.DeleteLink(L3BridgeName(v.L3VNI)); err != nil {
			return fmt.Errorf("delete %s: %w", L3BridgeName(v.L3VNI), err)
		}
		// Only the VLAN sub-interface is ours; when the peer runs on the port
		// itself the port belongs to the topology and is left alone.
		for _, ep := range v.ExternalPeersForNode(node) {
			if ep.VLAN == 0 {
				continue
			}
			access := AccessInterfaceName(ep.Interface, ep.VLAN)
			if err := c.Links.DeleteLink(access); err != nil {
				return fmt.Errorf("delete %s: %w", access, err)
			}
		}
		if err := c.Links.DeleteLink(v.VRF()); err != nil {
			return fmt.Errorf("delete %s: %w", v.VRF(), err)
		}
	}

	return nil
}
