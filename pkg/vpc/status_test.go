package vpc

import (
	"testing"
)

const evpnSummaryUp = `BGP router identifier 10.0.0.11, local AS number 65000 vrf-id 0
BGP table version 1
RIB entries 3, using 576 bytes of memory
Peers 1, using 20 KiB of memory

Neighbor        V         AS   MsgRcvd   MsgSent   TblVer  InQ OutQ  Up/Down State/PfxRcd   PfxSnt Desc
10.0.0.12       4      65000        14        14        0    0    0 00:02:31            3        2 N/A

Total number of neighbors 1
`

const evpnSummaryDown = `BGP router identifier 10.0.0.11, local AS number 65000 vrf-id 0
BGP table version 1
RIB entries 0, using 0 bytes of memory
Peers 1, using 20 KiB of memory

Neighbor        V         AS   MsgRcvd   MsgSent   TblVer  InQ OutQ  Up/Down State/PfxRcd   PfxSnt Desc
10.0.0.12       4      65000         0         0        0    0    0   never        Active      0 N/A

Total number of neighbors 1
`

func TestParseEVPNPeersEstablished(t *testing.T) {
	peers := ParseEVPNPeers(evpnSummaryUp)
	if len(peers) != 1 {
		t.Fatalf("got %d peers, want 1: %+v", len(peers), peers)
	}
	p := peers[0]
	if p.Address != "10.0.0.12" {
		t.Errorf("address = %q", p.Address)
	}
	if p.ASN != 65000 {
		t.Errorf("asn = %d", p.ASN)
	}
	if !p.Established() {
		t.Errorf("state = %q, want Established", p.State)
	}
	if p.UpDown != "00:02:31" {
		t.Errorf("up/down = %q", p.UpDown)
	}
	if p.Prefixes != "3" {
		t.Errorf("prefixes = %q, want 3", p.Prefixes)
	}
}

func TestParseEVPNPeersDown(t *testing.T) {
	peers := ParseEVPNPeers(evpnSummaryDown)
	if len(peers) != 1 {
		t.Fatalf("got %d peers, want 1: %+v", len(peers), peers)
	}
	if peers[0].Established() {
		t.Errorf("session should not be established: %+v", peers[0])
	}
	if peers[0].State != "Active" {
		t.Errorf("state = %q, want Active", peers[0].State)
	}
}

func TestParseEVPNPeersIgnoresHeader(t *testing.T) {
	if peers := ParseEVPNPeers("Neighbor V AS MsgRcvd\n"); len(peers) != 0 {
		t.Fatalf("header parsed as a peer: %+v", peers)
	}
	if peers := ParseEVPNPeers(""); len(peers) != 0 {
		t.Fatalf("empty output parsed as a peer: %+v", peers)
	}
}

func TestParseEVPNVNIs(t *testing.T) {
	out := `VNI        Type VxLAN IF              # MACs   # ARPs   # Remote VTEPs  Tenant VRF
10010      L2   vx10010              1        1        1              vrf-red
20010      L3   vx20010              0        0        1              vrf-red
`
	vnis := ParseEVPNVNIs(out)
	if len(vnis) != 2 {
		t.Fatalf("got %d vnis, want 2: %+v", len(vnis), vnis)
	}
	l2, ok := (&NodeStatus{VNIs: vnis}).FindVNI(10010)
	if !ok {
		t.Fatal("vni 10010 not found")
	}
	if l2.Type != "L2" || l2.VxlanIf != "vx10010" || l2.VRF != "vrf-red" {
		t.Errorf("unexpected L2VNI entry: %+v", l2)
	}
	l3, ok := (&NodeStatus{VNIs: vnis}).FindVNI(20010)
	if !ok {
		t.Fatal("vni 20010 not found")
	}
	if l3.Type != "L3" {
		t.Errorf("unexpected L3VNI entry: %+v", l3)
	}
}

// FRR 10.7 appends the local VLAN and the bridge to every row.
func TestParseEVPNVNIsFRR107(t *testing.T) {
	out := `VNI        Type VxLAN IF              # MACs   # ARPs   # Remote VTEPs  Tenant VRF      VLAN       BRIDGE
10010      L2   vx10010               1        1        0               vrf-red         1          br10010
20010      L3   vx20010               0        0        n/a             vrf-red         1          br20010
`
	vnis := ParseEVPNVNIs(out)
	if len(vnis) != 2 {
		t.Fatalf("got %d vnis, want 2: %+v", len(vnis), vnis)
	}
	l2, _ := (&NodeStatus{VNIs: vnis}).FindVNI(10010)
	if l2.Type != "L2" || l2.VRF != "vrf-red" || l2.VxlanIf != "vx10010" {
		t.Errorf("unexpected L2VNI: %+v", l2)
	}
	l3, _ := (&NodeStatus{VNIs: vnis}).FindVNI(20010)
	if l3.Type != "L3" || l3.VRF != "vrf-red" {
		t.Errorf("unexpected L3VNI: %+v", l3)
	}
}

func TestParseEVPNVNIsWithoutTenantColumn(t *testing.T) {
	out := `VNI        Type VxLAN IF              # MACs   # ARPs   # Remote VTEPs
10010      L2   vx10010              1        1        1
`
	vnis := ParseEVPNVNIs(out)
	if len(vnis) != 1 {
		t.Fatalf("got %d vnis, want 1: %+v", len(vnis), vnis)
	}
	if vnis[0].VRF != "" {
		t.Errorf("vrf = %q, want empty", vnis[0].VRF)
	}
}

func TestParseEVPNVNIsIgnoresEmpty(t *testing.T) {
	if vnis := ParseEVPNVNIs(""); len(vnis) != 0 {
		t.Fatalf("empty output parsed: %+v", vnis)
	}
	if vnis := ParseEVPNVNIs("VNI Type VxLAN IF\n"); len(vnis) != 0 {
		t.Fatalf("header parsed: %+v", vnis)
	}
}

const isisNeighborsUp = `Area 1:
  System Id           Interface   L  State        Holdtime  SNPA
  leaf2               eth1        2  Up           28        0000.0000.0000
`

const isisNeighborsDown = `Area 1:
  System Id           Interface   L  State        Holdtime  SNPA
  leaf2               eth1        2  Init         28        0000.0000.0000
`

func TestParseISISNeighbors(t *testing.T) {
	neighbors := ParseISISNeighbors(isisNeighborsUp)
	if len(neighbors) != 1 {
		t.Fatalf("got %d neighbors, want 1: %+v", len(neighbors), neighbors)
	}
	n := neighbors[0]
	if n.SystemID != "leaf2" || n.IfName != "eth1" || n.Level != "2" || n.State != "Up" {
		t.Errorf("unexpected neighbor: %+v", n)
	}
	if !n.Up() {
		t.Error("neighbor should be up")
	}

	st := &NodeStatus{ISIS: neighbors}
	if !st.AllISISUp() {
		t.Error("AllISISUp should report true")
	}
}

func TestParseISISNeighborsDown(t *testing.T) {
	neighbors := ParseISISNeighbors(isisNeighborsDown)
	if len(neighbors) != 1 {
		t.Fatalf("got %d neighbors, want 1: %+v", len(neighbors), neighbors)
	}
	st := &NodeStatus{ISIS: neighbors}
	if st.AllISISUp() {
		t.Error("AllISISUp should report false for a non Up adjacency")
	}
}

func TestParseISISNeighborsIgnoresHeaderAndEmpty(t *testing.T) {
	if n := ParseISISNeighbors(""); len(n) != 0 {
		t.Fatalf("empty output parsed: %+v", n)
	}
	header := "Area 1:\nSystem Id  Interface  L  State  Holdtime  SNPA\n"
	if n := ParseISISNeighbors(header); len(n) != 0 {
		t.Fatalf("header parsed as a neighbor: %+v", n)
	}
	if (&NodeStatus{}).AllISISUp() {
		t.Error("a node without neighbors must not report the underlay as up")
	}
}
