package vpc

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// NodeStatus is the converged state of one node, as reported by FRR.
type NodeStatus struct {
	Node  string            `json:"node"`
	Peers []PeerStatus      `json:"peers"`
	VNIs  []VNIStatus       `json:"vnis"`
	ISIS  []ISISNeighbor    `json:"isis_neighbors"`
	Raw   map[string]string `json:"raw,omitempty"`
}

// PeerStatus is one EVPN BGP session.
type PeerStatus struct {
	Address  string `json:"address"`
	ASN      uint32 `json:"asn"`
	State    string `json:"state"`
	UpDown   string `json:"up_down"`
	Prefixes string `json:"prefixes"`
}

// Established reports whether the session is up.
func (p PeerStatus) Established() bool { return p.State == "Established" }

// VNIStatus is one VNI as known to zebra.
type VNIStatus struct {
	VNI     uint32 `json:"vni"`
	Type    string `json:"type"`
	VxlanIf string `json:"vxlan_if,omitempty"`
	VRF     string `json:"vrf,omitempty"`
}

// ISISNeighbor is one IS-IS adjacency of the underlay.
type ISISNeighbor struct {
	SystemID string `json:"system_id"`
	IfName   string `json:"interface"`
	Level    string `json:"level"`
	State    string `json:"state"`
}

// Up reports whether the adjacency is usable.
func (n ISISNeighbor) Up() bool { return n.State == "Up" }

// Status queries FRR on the node and returns the parsed state: the IS-IS
// underlay, the EVPN sessions and the VNI table.
func (c *Controller) Status(ctx context.Context, s *Spec, node string) (*NodeStatus, error) {
	if _, ok := s.Node(node); !ok {
		return nil, fmt.Errorf("unknown node %q", node)
	}

	if c.Query == nil {
		return nil, fmt.Errorf("controller has no QueryRunner")
	}
	summary, err := c.Query.Query(ctx, "show bgp l2vpn evpn summary")
	if err != nil {
		return nil, fmt.Errorf("show bgp l2vpn evpn summary: %w", err)
	}
	vnis, err := c.Query.Query(ctx, "show evpn vni")
	if err != nil {
		return nil, fmt.Errorf("show evpn vni: %w", err)
	}

	st := &NodeStatus{
		Node:  node,
		Peers: ParseEVPNPeers(summary),
		VNIs:  ParseEVPNVNIs(vnis),
		Raw: map[string]string{
			"show bgp l2vpn evpn summary": summary,
			"show evpn vni":               vnis,
		},
	}

	// The underlay is reported best effort: a node without IS-IS configured
	// is still worth showing.
	if isis, err := c.Query.Query(ctx, "show isis neighbor"); err == nil {
		st.ISIS = ParseISISNeighbors(isis)
		st.Raw["show isis neighbor"] = isis
	}

	return st, nil
}

// ParseEVPNPeers extracts the neighbour table from "show bgp l2vpn evpn
// summary".
func ParseEVPNPeers(out string) []PeerStatus {
	var peers []PeerStatus
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		addr, err := netip.ParseAddr(fields[0])
		if err != nil || !addr.Is4() {
			continue
		}
		// The second column is the BGP version (4). Requiring it keeps
		// header and totals lines out of the result.
		if fields[1] != "4" {
			continue
		}
		asn, err := strconv.ParseUint(fields[2], 10, 32)
		if err != nil {
			continue
		}
		p := PeerStatus{
			Address:  fields[0],
			ASN:      uint32(asn),
			UpDown:   fields[8],
			Prefixes: fields[9],
		}
		if _, err := strconv.ParseUint(fields[9], 10, 32); err == nil {
			// A numeric State/PfxRcd means the session is up.
			p.State = "Established"
		} else {
			p.State = fields[9]
			p.Prefixes = ""
		}
		peers = append(peers, p)
	}
	return peers
}

// ParseEVPNVNIs extracts the VNI table from "show evpn vni".
//
// The number of trailing columns differs between FRR releases (newer versions
// add the local VLAN and the bridge), so the tenant VRF is read from the column
// the header puts it in rather than from the end of the line.
func ParseEVPNVNIs(out string) []VNIStatus {
	var vnis []VNIStatus
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		vni, err := strconv.ParseUint(fields[0], 10, 32)
		if err != nil {
			continue
		}
		if fields[1] != "L2" && fields[1] != "L3" {
			continue
		}
		entry := VNIStatus{
			VNI:     uint32(vni),
			Type:    fields[1],
			VxlanIf: fields[2],
		}
		entry.VRF = vrfFromFields(fields)
		vnis = append(vnis, entry)
	}
	return vnis
}

// vrfFromFields returns the tenant VRF of a show-evpn-vni row.
//
// Everything between the VxLAN interface and the tenant VRF is a counter (or
// "n/a"), so the first non numeric field is the VRF. This survives the columns
// FRR 10.7 appended (local VLAN and bridge) and the older layout that ended
// with the VRF.
func vrfFromFields(fields []string) string {
	for _, f := range fields[3:] {
		if f == "n/a" {
			continue
		}
		if _, err := strconv.ParseUint(f, 10, 32); err == nil {
			continue
		}
		return f
	}
	return ""
}

// ParseISISNeighbors extracts the adjacency table from "show isis neighbor".
func ParseISISNeighbors(out string) []ISISNeighbor {
	var neighbors []ISISNeighbor
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		// System Id  Interface  L  State  Holdtime  SNPA
		if !isISISState(fields[3]) {
			continue
		}
		neighbors = append(neighbors, ISISNeighbor{
			SystemID: fields[0],
			IfName:   fields[1],
			Level:    fields[2],
			State:    fields[3],
		})
	}
	return neighbors
}

func isISISState(s string) bool {
	switch s {
	case "Up", "Init", "Down":
		return true
	}
	return false
}

// FindVNI returns the VNI entry with the given id.
func (s *NodeStatus) FindVNI(vni uint32) (VNIStatus, bool) {
	for _, v := range s.VNIs {
		if v.VNI == vni {
			return v, true
		}
	}
	return VNIStatus{}, false
}

// AllISISUp reports whether at least one adjacency exists and all of them are
// in the Up state.
func (s *NodeStatus) AllISISUp() bool {
	if len(s.ISIS) == 0 {
		return false
	}
	for _, n := range s.ISIS {
		if !n.Up() {
			return false
		}
	}
	return true
}
