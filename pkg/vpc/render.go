package vpc

import (
	"fmt"
	"sort"
)

// peer is one BGP session to bring up on a node.
type peer struct {
	Address      string
	ASN          uint32
	UpdateSource string // empty means "let FRR pick the outgoing interface"
}

// NodeCommands returns the vtysh configuration commands that align the node's
// FRR control plane with the spec: IS-IS for the underlay, the iBGP EVPN
// overlay over the loopbacks and one VRF instance per VPC.
//
// The commands are plain configuration lines (no "configure terminal"); the
// FRR client wraps them. They are idempotent, so reconciling twice is safe.
func (s *Spec) NodeCommands(nodeName string) ([]string, error) {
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

	// --- tenants: one IP-VRF per VPC -------------------------------------
	for _, v := range s.VPCsForNode(nodeName) {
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
			// Traditional FRR configuration requires an import and export
			// policy on eBGP sessions (RFC 8212). The fabric side is policy
			// free by design: filtering belongs to the external router.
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
		// Every segment subnet is a connected route in the VRF, so this
		// exports all of them as EVPN type 5 routes and announces them to the
		// external peers.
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
	}

	return out, nil
}

// VRFDeleteCommands returns the commands that drop the tenant VRF stanzas.
//
// They must run after the VRF devices are gone: FRR refuses to delete a VRF
// that is still in use ("Only inactive VRFs can be deleted" on FRR 10.7), and
// the L3VNI association disappears with the device.
func (s *Spec) VRFDeleteCommands(nodeName string) ([]string, error) {
	if _, ok := s.Node(nodeName); !ok {
		return nil, fmt.Errorf("unknown node %q", nodeName)
	}

	var out []string
	for _, v := range s.VPCsForNode(nodeName) {
		out = append(out, "no vrf "+v.VRF())
	}
	return out, nil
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
