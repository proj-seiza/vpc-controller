package vpc

import (
	"fmt"
	"sort"
	"strings"
)

// peer is one BGP session to bring up on a node.
type peer struct {
	Address      string
	ASN          uint32
	UpdateSource string // empty means "let FRR pick the outgoing interface"
}

// NodeCommands returns the configuration lines that align the node's FRR
// control plane with the spec: IS-IS for the underlay, the iBGP EVPN overlay
// over the loopbacks and one VRF instance per VPC.
//
// The lines are the body of the frr.conf file that NodeConfig renders. They are
// idempotent, so recomputing them is safe.
func (s *Spec) NodeCommands(nodeName string) ([]string, error) {
	out, err := s.FabricCommands(nodeName)
	if err != nil {
		return nil, err
	}
	for _, v := range s.VPCsForNode(nodeName) {
		vpcPart, err := s.vpcCommands(nodeName, v)
		if err != nil {
			return nil, err
		}
		out = append(out, vpcPart...)
	}
	return out, nil
}

// FabricCommands returns the node's fabric wide configuration: IS-IS for the
// underlay and the iBGP EVPN overlay between the loopbacks. It does not contain
// anything that belongs to a tenant.
func (s *Spec) FabricCommands(nodeName string) ([]string, error) {
	n, ok := s.Node(nodeName)
	if !ok {
		return nil, fmt.Errorf("unknown node %q", nodeName)
	}
	if n.ASN == 0 {
		n.ASN = s.Fabric.ASN
	}

	var out []string

	// --- underlay: IS-IS -------------------------------------------------
	// The underlay only has to make the loopbacks reachable. IS-IS does that
	// with no addressing tricks, so the evpn overlay can be a plain iBGP
	// session per loopback.
	out = append(out, "router isis "+ISISInstance)
	out = append(out, "net "+n.ISISNET)
	out = append(out, "is-type level-2-only")
	out = append(out, "metric-style wide")
	out = append(out, "log-adjacency-changes")

	// The loopback carries the VTEP address: it is advertised but must not try
	// to form adjacencies, which is what "isis passive" does.
	out = append(out, "interface "+n.LoopbackDev)
	out = append(out, "ip router isis "+ISISInstance)
	out = append(out, "isis passive")

	// The uplinks are point to point links, so tell IS-IS not to run a
	// designated router election on them.
	for _, up := range sortedUplinks(n.Uplinks) {
		out = append(out, "interface "+up.Interface)
		out = append(out, "ip router isis "+ISISInstance)
		out = append(out, "isis network point-to-point")
	}

	// --- overlay: iBGP EVPN between the loopbacks -------------------------
	peers := s.peers(n)
	out = append(out, fmt.Sprintf("router bgp %d", n.ASN))
	if n.RouterID.IsValid() {
		out = append(out, "bgp router-id "+n.RouterID.String())
	}
	// The underlay is IS-IS; nothing needs to be carried in IPv4 unicast.
	out = append(out, "no bgp default ipv4-unicast")

	for _, p := range peers {
		out = append(out, fmt.Sprintf("neighbor %s remote-as %d", p.Address, p.ASN))
		if p.UpdateSource != "" {
			out = append(out, fmt.Sprintf("neighbor %s update-source %s", p.Address, p.UpdateSource))
		}
	}

	// EVPN lives in the default BGP instance: it is the instance that owns the
	// VXLAN VNIs discovered from the kernel.
	out = append(out, "address-family l2vpn evpn")
	for _, p := range peers {
		out = append(out, fmt.Sprintf("neighbor %s activate", p.Address))
	}
	out = append(out, "advertise-all-vni")
	out = append(out, "advertise-svi-ip")
	out = append(out, "exit-address-family")
	// Back to the configure node: inside "router bgp" a bare "vrf NAME" means
	// the BGP VRF policy, not the zebra VRF that owns the L3VNI.
	out = append(out, "exit")

	return out, nil
}

// vpcCommands returns the tenant configuration of one VPC on one node.
func (s *Spec) vpcCommands(nodeName string, v VPC) ([]string, error) {
	n, ok := s.Node(nodeName)
	if !ok {
		return nil, fmt.Errorf("unknown node %q", nodeName)
	}
	if n.ASN == 0 {
		n.ASN = s.Fabric.ASN
	}

	var out []string
	vrf := v.VRF()
	// Tell zebra that this VNI is the L3VNI of the tenant VRF.
	out = append(out, "vrf "+vrf)
	out = append(out, fmt.Sprintf("vni %d", v.L3VNI))
	out = append(out, "exit-vrf")

	out = append(out, fmt.Sprintf("router bgp %d vrf %s", n.ASN, vrf))

	// BGP sessions towards routers outside the fabric. The VPC's segment
	// subnets are advertised to them.
	external := v.ExternalPeersForNode(nodeName)
	if len(external) > 0 {
		// Traditional FRR configuration requires an import and export policy
		// on eBGP sessions (RFC 8212). The fabric side is policy free by
		// design: filtering belongs to the external router.
		out = append(out, "no bgp ebgp-requires-policy")
		for _, ep := range external {
			out = append(out, fmt.Sprintf("neighbor %s remote-as %d", ep.Peer, ep.RemoteAS))
			if ep.Password != "" {
				out = append(out, fmt.Sprintf("neighbor %s password %s", ep.Peer, ep.Password))
			}
			if ep.Multihop > 0 {
				out = append(out, fmt.Sprintf("neighbor %s ebgp-multihop %d", ep.Peer, ep.Multihop))
				if ep.Address.IsValid() {
					out = append(out, fmt.Sprintf("neighbor %s update-source %s", ep.Peer, ep.Address.Addr()))
				}
			}
		}
	}

	out = append(out, "address-family ipv4 unicast")
	// Every segment subnet is a connected route in the VRF, so this exports
	// all of them as EVPN type 5 routes and announces them to the external
	// peers.
	out = append(out, "redistribute connected")
	for _, ep := range external {
		out = append(out, fmt.Sprintf("neighbor %s activate", ep.Peer))
	}
	out = append(out, "exit-address-family")
	out = append(out, "address-family l2vpn evpn")
	out = append(out, "advertise ipv4 unicast")
	out = append(out, "exit-address-family")
	// Leave the BGP instance before the next tenant's "vrf" node.
	out = append(out, "exit")

	return out, nil
}

// NodeConfig renders the complete frr.conf of a node: the fabric configuration
// plus every VPC the node takes part in.
//
// The file is the single source of truth for the node's FRR configuration;
// applying it replaces whatever was there before.
func (s *Spec) NodeConfig(nodeName string) ([]byte, error) {
	cmds, err := s.NodeCommands(nodeName)
	if err != nil {
		return nil, err
	}
	return s.renderConfigFile(nodeName, cmds)
}

// NodeConfigFabricOnly renders the node's configuration without any tenant. It
// is what a delete writes: the underlay and the EVPN overlay survive, the
// tenant VRFs do not.
func (s *Spec) NodeConfigFabricOnly(nodeName string) ([]byte, error) {
	cmds, err := s.FabricCommands(nodeName)
	if err != nil {
		return nil, err
	}
	return s.renderConfigFile(nodeName, cmds)
}

func (s *Spec) renderConfigFile(nodeName string, cmds []string) ([]byte, error) {
	if _, ok := s.Node(nodeName); !ok {
		return nil, fmt.Errorf("unknown node %q", nodeName)
	}
	def := s.Fabric.FRRDefaults
	if def == "" {
		def = DefaultFRRDefaults
	}

	var b strings.Builder
	b.WriteString("frr defaults " + def + "\n")
	b.WriteString("hostname " + nodeName + "\n")
	b.WriteString("log syslog informational\n")
	b.WriteString("!\n")
	for _, c := range cmds {
		b.WriteString(c)
		b.WriteString("\n")
	}
	b.WriteString("!\n")
	return []byte(b.String()), nil
}

// peers derives the BGP sessions of a node from its uplinks. The session is
// established against the far node's loopback with "update-source lo": that
// makes the VTEP address of every EVPN route the loopback address, which is
// what the VXLAN devices are bound to, and IS-IS makes those loopbacks
// reachable.
func (s *Spec) peers(n *Node) []peer {
	uplinks := sortedUplinks(n.Uplinks)

	seen := make(map[string]bool, len(uplinks))
	out := make([]peer, 0, len(uplinks))
	for _, up := range uplinks {
		remote, ok := s.Node(up.PeerNode)
		if !ok || !remote.Loopback.IsValid() {
			continue
		}
		p := peer{
			Address:      remote.Loopback.String(),
			ASN:          remote.ASN,
			UpdateSource: n.LoopbackDev,
		}
		if seen[p.Address] {
			continue
		}
		seen[p.Address] = true
		out = append(out, p)
	}

	sort.SliceStable(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out
}

// sortedUplinks copies the uplinks in interface-name order so that rendered
// configuration and plans are stable.
func sortedUplinks(uplinks []Uplink) []Uplink {
	out := make([]Uplink, len(uplinks))
	copy(out, uplinks)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Interface < out[j].Interface })
	return out
}
