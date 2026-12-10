package vpc

import (
	"net/netip"
	"strings"
	"testing"
)

func mustAddr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatalf("parse addr %q: %v", s, err)
	}
	return a
}

func mustPrefix(t *testing.T, s string) netip.Prefix {
	t.Helper()
	p, err := netip.ParsePrefix(s)
	if err != nil {
		t.Fatalf("parse prefix %q: %v", s, err)
	}
	return p
}

// testSpec is the two leaf fabric used across the package tests.
//
// VPC red has one IP-VRF (L3VNI 20010) and two segments. Every segment uses a
// different VLAN on every node:
//
//	segment web  VLAN 110 on leaf1, 120 on leaf2
//	segment db   VLAN 210 on leaf1, 220 on leaf2
func testSpec(t *testing.T) *Spec {
	t.Helper()
	return &Spec{
		Fabric: Fabric{
			ASN: 65000,
			Nodes: []Node{
				{
					Name:     "leaf1",
					Loopback: mustAddr(t, "10.0.0.11"),
					Uplinks: []Uplink{{
						Interface: "eth1",
						Address:   mustPrefix(t, "10.0.0.0/31"),
						PeerNode:  "leaf2",
					}},
				},
				{
					Name:     "leaf2",
					Loopback: mustAddr(t, "10.0.0.12"),
					Uplinks: []Uplink{{
						Interface: "eth1",
						Address:   mustPrefix(t, "10.0.0.1/31"),
						PeerNode:  "leaf1",
					}},
				},
			},
		},
		VPCs: []VPC{{
			Name:  "red",
			L3VNI: 20010,
			Segments: []Segment{
				{
					Name:    "web",
					L2VNI:   10010,
					Subnet:  mustPrefix(t, "10.10.10.0/24"),
					Gateway: mustAddr(t, "10.10.10.1"),
					VLANs:   map[string]uint16{"leaf1": 110, "leaf2": 120},
					Ports:   map[string][]string{"leaf1": {"eth2"}, "leaf2": {"eth2"}},
				},
				{
					Name:    "db",
					L2VNI:   10011,
					Subnet:  mustPrefix(t, "10.20.20.0/24"),
					Gateway: mustAddr(t, "10.20.20.1"),
					VLANs:   map[string]uint16{"leaf1": 210, "leaf2": 220},
					Ports:   map[string][]string{"leaf1": {"eth2"}, "leaf2": {"eth2"}},
				},
			},
		}},
	}
}

func TestNormalizeDefaults(t *testing.T) {
	s := testSpec(t)
	s.Normalize()

	if s.Fabric.ISISArea != DefaultISISArea {
		t.Errorf("isis area = %q, want %q", s.Fabric.ISISArea, DefaultISISArea)
	}
	for _, n := range s.Fabric.Nodes {
		if n.ASN != 65000 {
			t.Errorf("node %s: asn = %d, want 65000", n.Name, n.ASN)
		}
		if n.RouterID != n.Loopback {
			t.Errorf("node %s: router id = %s, want %s", n.Name, n.RouterID, n.Loopback)
		}
		if n.LoopbackDev != "lo" {
			t.Errorf("node %s: loopback dev = %q, want lo", n.Name, n.LoopbackDev)
		}
	}
	if got, want := s.Fabric.Nodes[0].ISISNET, "49.0001.0a00.000b.0000.00"; got != want {
		t.Errorf("leaf1 isis net = %q, want %q", got, want)
	}
	if got, want := s.Fabric.Nodes[1].ISISNET, "49.0001.0a00.000c.0000.00"; got != want {
		t.Errorf("leaf2 isis net = %q, want %q", got, want)
	}

	v := s.VPCs[0]
	if v.UDPPort != DefaultUDPPort {
		t.Errorf("udp port = %d, want %d", v.UDPPort, DefaultUDPPort)
	}
	if v.GatewayMAC.String() != DefaultAnycastMAC.String() {
		t.Errorf("gateway mac = %s, want %s", v.GatewayMAC, DefaultAnycastMAC)
	}
	if v.VRFTable != 1000 {
		t.Errorf("vrf table = %d, want 1000", v.VRFTable)
	}

	// Normalize must be idempotent.
	before := v.VRFTable
	s.Normalize()
	if s.VPCs[0].VRFTable != before {
		t.Errorf("normalize is not idempotent: %d != %d", s.VPCs[0].VRFTable, before)
	}
}

func TestCloneIsDeep(t *testing.T) {
	s := testSpec(t)
	s.Normalize()
	c := s.Clone()

	c.Fabric.Nodes[0].Name = "changed"
	c.Fabric.Nodes[0].Uplinks[0].Interface = "changed"
	c.VPCs[0].Name = "changed"
	c.VPCs[0].Segments[0].VLANs["leaf1"] = 999
	c.VPCs[0].Segments[0].Ports["leaf1"] = []string{"changed"}

	if s.Fabric.Nodes[0].Name != "leaf1" {
		t.Error("node name was shared")
	}
	if s.Fabric.Nodes[0].Uplinks[0].Interface != "eth1" {
		t.Error("uplinks were shared")
	}
	if s.VPCs[0].Name != "red" {
		t.Error("vpc name was shared")
	}
	if s.VPCs[0].Segments[0].VLANs["leaf1"] != 110 {
		t.Error("segment vlans were shared")
	}
	if s.VPCs[0].Segments[0].Ports["leaf1"][0] != "eth2" {
		t.Error("segment ports were shared")
	}
}

func TestIsisNET(t *testing.T) {
	tests := map[string]string{
		"10.0.0.11":   "49.0001.0a00.000b.0000.00",
		"10.0.0.12":   "49.0001.0a00.000c.0000.00",
		"192.168.1.1": "49.0001.c0a8.0101.0000.00",
	}
	for in, want := range tests {
		if got := IsisNET(DefaultISISArea, mustAddr(t, in)); got != want {
			t.Errorf("IsisNET(%s) = %q, want %q", in, got, want)
		}
	}
	if got := IsisNET("49.1234", mustAddr(t, "10.0.0.11")); got != "49.1234.0a00.000b.0000.00" {
		t.Errorf("custom area = %q", got)
	}
}

func TestValidateAcceptsTestSpec(t *testing.T) {
	s := testSpec(t)
	s.Normalize()
	if err := s.Validate(); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
}

func TestValidate(t *testing.T) {
	web := func(s *Spec) *Segment { return &s.VPCs[0].Segments[0] }
	db := func(s *Spec) *Segment { return &s.VPCs[0].Segments[1] }

	tests := []struct {
		name   string
		mutate func(*Spec)
		want   string
	}{
		{
			name:   "nodes share a vlan within a segment",
			mutate: func(s *Spec) { web(s).VLANs["leaf2"] = 110 },
			want:   "every node must use a different VLAN",
		},
		{
			name: "one node reuses a vlan across segments",
			mutate: func(s *Spec) {
				db(s).VLANs["leaf1"] = 110
			},
			want: "already uses vlan",
		},
		{
			name:   "gateway outside subnet",
			mutate: func(s *Spec) { web(s).Gateway = mustAddr(t, "10.99.99.1") },
			want:   "outside subnet",
		},
		{
			name:   "missing l3vni",
			mutate: func(s *Spec) { s.VPCs[0].L3VNI = 0 },
			want:   "a VPC always has an IP-VRF",
		},
		{
			name:   "no segments",
			mutate: func(s *Spec) { s.VPCs[0].Segments = nil },
			want:   "segments must not be empty",
		},
		{
			name:   "duplicate segment name",
			mutate: func(s *Spec) { db(s).Name = "web" },
			want:   "duplicate segment name",
		},
		{
			name:   "l2vni collides with l3vni",
			mutate: func(s *Spec) { web(s).L2VNI = 20010 },
			want:   "already used",
		},
		{
			name: "duplicate l2vni across vpcs",
			mutate: func(s *Spec) {
				s.VPCs = append(s.VPCs, VPC{
					Name:  "blue",
					L3VNI: 20020,
					Segments: []Segment{{
						Name:    "app",
						L2VNI:   10010,
						Subnet:  mustPrefix(t, "10.30.30.0/24"),
						Gateway: mustAddr(t, "10.30.30.1"),
						VLANs:   map[string]uint16{"leaf1": 310, "leaf2": 320},
					}},
				})
			},
			want: "already used",
		},
		{
			name:   "unknown node in vlans",
			mutate: func(s *Spec) { web(s).VLANs["spine1"] = 130 },
			want:   "unknown node",
		},
		{
			name:   "vlan out of range",
			mutate: func(s *Spec) { web(s).VLANs["leaf1"] = 5000 },
			want:   "out of range",
		},
		{
			name:   "subnet has host bits",
			mutate: func(s *Spec) { web(s).Subnet = mustPrefix(t, "10.10.10.7/24") },
			want:   "host bits",
		},
		{
			name: "duplicate vrf name",
			mutate: func(s *Spec) {
				s.VPCs = append(s.VPCs, VPC{
					Name:  "RED",
					L3VNI: 20020,
					Segments: []Segment{{
						Name:    "app",
						L2VNI:   10020,
						Subnet:  mustPrefix(t, "10.30.30.0/24"),
						Gateway: mustAddr(t, "10.30.30.1"),
						VLANs:   map[string]uint16{"leaf1": 310, "leaf2": 320},
					}},
				})
			},
			want: "collides",
		},
		{
			name: "port without vlan",
			mutate: func(s *Spec) {
				delete(web(s).VLANs, "leaf2")
				web(s).Ports["leaf2"] = []string{"eth3"}
			},
			want: "has ports but no vlan",
		},
		{
			name:   "duplicate node name",
			mutate: func(s *Spec) { s.Fabric.Nodes[1].Name = "leaf1" },
			want:   "duplicate node name",
		},
		{
			name:   "uplink without peer node",
			mutate: func(s *Spec) { s.Fabric.Nodes[0].Uplinks[0].PeerNode = "" },
			want:   "peer_node must be set",
		},
		{
			name:   "uplink peering with itself",
			mutate: func(s *Spec) { s.Fabric.Nodes[0].Uplinks[0].PeerNode = "leaf1" },
			want:   "must not be the node itself",
		},
		{
			name:   "uplink peering with an unknown node",
			mutate: func(s *Spec) { s.Fabric.Nodes[0].Uplinks[0].PeerNode = "spine1" },
			want:   "is not a fabric node",
		},
		{
			name:   "duplicate loopback",
			mutate: func(s *Spec) { s.Fabric.Nodes[1].Loopback = mustAddr(t, "10.0.0.11") },
			want:   "already used by",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := testSpec(t)
			s.Normalize()
			tc.mutate(s)
			err := s.Validate()
			if err == nil {
				t.Fatalf("expected an error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

func TestVLANForAndSegmentsForNode(t *testing.T) {
	s := testSpec(t)
	v := s.VPCs[0]

	segs := v.SegmentsForNode("leaf1")
	if len(segs) != 2 {
		t.Fatalf("leaf1 has %d segments, want 2", len(segs))
	}
	if vlan, ok := segs[0].VLANFor("leaf1"); !ok || vlan != 110 {
		t.Errorf("web/leaf1 vlan = %d/%v, want 110/true", vlan, ok)
	}
	if vlan, ok := segs[1].VLANFor("leaf1"); !ok || vlan != 210 {
		t.Errorf("db/leaf1 vlan = %d/%v, want 210/true", vlan, ok)
	}
	if vlan, ok := v.Segments[0].VLANFor("leaf2"); !ok || vlan != 120 {
		t.Errorf("web/leaf2 vlan = %d/%v, want 120/true", vlan, ok)
	}
	if _, ok := v.Segments[0].VLANFor("spine1"); ok {
		t.Errorf("spine1 should not participate")
	}
}

func TestVRFsAndNames(t *testing.T) {
	s := testSpec(t)
	if got, want := s.VPCs[0].VRF(), "vrf-red"; got != want {
		t.Errorf("vrf = %q, want %q", got, want)
	}

	longest := uint32(MaxVNI)
	for _, name := range []string{
		VRFName(strings.Repeat("a", 64)),
		VRFName("prod-eu-west-1"),
		L2BridgeName(longest),
		L3BridgeName(longest),
		VXLANName(longest),
		AccessInterfaceName("swp1", MaxVLAN),
	} {
		if len(name) > maxIfaceName {
			t.Errorf("derived name %q is %d bytes, over the %d byte limit", name, len(name), maxIfaceName)
		}
		if name == "" {
			t.Errorf("derived name is empty")
		}
	}

	tests := map[string]string{
		"red":               "vrf-red",
		"Prod-EU_West 1":    "vrf-prod-eu-wes",
		"a":                 "vrf-a",
		"!!invalid chars!!": "vrf-invalid-cha",
		"-":                 "",
	}
	for in, want := range tests {
		if got := VRFName(in); got != want {
			t.Errorf("VRFName(%q) = %q, want %q", in, got, want)
		}
	}
}
