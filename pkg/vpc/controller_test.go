package vpc

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func splitLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

func assertLines(t *testing.T, what string, got []string, want string) {
	t.Helper()
	expected := splitLines(want)
	if len(got) != len(expected) {
		t.Fatalf("%s: got %d lines, want %d\n--- got ---\n%s\n--- want ---\n%s",
			what, len(got), len(expected), strings.Join(got, "\n"), strings.Join(expected, "\n"))
	}
	for i := range expected {
		if got[i] != expected[i] {
			t.Fatalf("%s: line %d\n got: %s\nwant: %s", what, i+1, got[i], expected[i])
		}
	}
}

// configBody strips the generated header, the separators and the trailing
// newline so that a generated file can be compared block by block.
func configBody(cfg []byte) []string {
	var out []string
	for _, line := range strings.Split(string(cfg), "\n") {
		line = strings.TrimRight(line, " ")
		if line == "" || line == "!" {
			continue
		}
		if strings.HasPrefix(line, "frr defaults ") ||
			strings.HasPrefix(line, "hostname ") ||
			strings.HasPrefix(line, "log syslog ") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// TestPlanPerNodeVLAN is the core property of the library: every segment is a
// different VLAN on every node.
func TestPlanPerNodeVLAN(t *testing.T) {
	spec := testSpec(t)
	c := &Controller{Links: NewRecordingLinkManager(), Config: &recordingConfig{}}

	leaf1Calls, _, err := c.Plan(spec, "leaf1")
	if err != nil {
		t.Fatalf("plan leaf1: %v", err)
	}
	leaf2Calls, _, err := c.Plan(spec, "leaf2")
	if err != nil {
		t.Fatalf("plan leaf2: %v", err)
	}

	assertLines(t, "leaf1 dataplane", leaf1Calls, `
		addr lo 10.0.0.11/32
		up lo
		addr eth1 10.0.0.0/31
		up eth1
		vrf vrf-red table 1000
		up vrf-red
		bridge br20010
		master br20010 -> vrf-red
		vxlan vx20010 vni 20010 local 10.0.0.11 port 4789 learning false
		master vx20010 -> br20010
		up vx20010
		up br20010
		bridge br10010 mac aa:bb:cc:00:00:01
		master br10010 -> vrf-red
		addr br10010 10.10.10.1/24
		vxlan vx10010 vni 10010 local 10.0.0.11 port 4789 learning false
		master vx10010 -> br10010
		up vx10010
		neigh_suppress vx10010 true
		vlan eth2.110 parent eth2 vid 110
		master eth2.110 -> br10010
		up eth2.110
		up br10010
		bridge br10011 mac aa:bb:cc:00:00:01
		master br10011 -> vrf-red
		addr br10011 10.20.20.1/24
		vxlan vx10011 vni 10011 local 10.0.0.11 port 4789 learning false
		master vx10011 -> br10011
		up vx10011
		neigh_suppress vx10011 true
		vlan eth2.210 parent eth2 vid 210
		master eth2.210 -> br10011
		up eth2.210
		up br10011
	`)

	assertLines(t, "leaf2 dataplane", leaf2Calls, `
		addr lo 10.0.0.12/32
		up lo
		addr eth1 10.0.0.1/31
		up eth1
		vrf vrf-red table 1000
		up vrf-red
		bridge br20010
		master br20010 -> vrf-red
		vxlan vx20010 vni 20010 local 10.0.0.12 port 4789 learning false
		master vx20010 -> br20010
		up vx20010
		up br20010
		bridge br10010 mac aa:bb:cc:00:00:01
		master br10010 -> vrf-red
		addr br10010 10.10.10.1/24
		vxlan vx10010 vni 10010 local 10.0.0.12 port 4789 learning false
		master vx10010 -> br10010
		up vx10010
		neigh_suppress vx10010 true
		vlan eth2.120 parent eth2 vid 120
		master eth2.120 -> br10010
		up eth2.120
		up br10010
		bridge br10011 mac aa:bb:cc:00:00:01
		master br10011 -> vrf-red
		addr br10011 10.20.20.1/24
		vxlan vx10011 vni 10011 local 10.0.0.12 port 4789 learning false
		master vx10011 -> br10011
		up vx10011
		neigh_suppress vx10011 true
		vlan eth2.220 parent eth2 vid 220
		master eth2.220 -> br10011
		up eth2.220
		up br10011
	`)

	if strings.Contains(strings.Join(leaf1Calls, "\n"), ".120 ") {
		t.Errorf("leaf1 plan leaks leaf2's VLAN 120")
	}
	if strings.Contains(strings.Join(leaf2Calls, "\n"), ".110 ") {
		t.Errorf("leaf2 plan leaks leaf1's VLAN 110")
	}
}

// TestNodeConfigGolden pins the generated configuration file: IS-IS underlay,
// iBGP EVPN over the loopbacks, one VRF per VPC.
func TestNodeConfigGolden(t *testing.T) {
	spec := testSpec(t)
	c := &Controller{Links: NewRecordingLinkManager(), Config: &recordingConfig{}}

	_, cfg, err := c.Plan(spec, "leaf1")
	if err != nil {
		t.Fatalf("plan leaf1: %v", err)
	}

	// The file starts with the profile, the hostname and the logging line.
	head := strings.SplitN(string(cfg), "\n", 4)
	if head[0] != "frr defaults traditional" {
		t.Errorf("first line = %q", head[0])
	}
	if head[1] != "hostname leaf1" {
		t.Errorf("second line = %q", head[1])
	}

	assertLines(t, "leaf1 frr.conf", configBody(cfg), `
		router isis UNDERLAY
		net 49.0001.0a00.000b.0000.00
		is-type level-2-only
		metric-style wide
		log-adjacency-changes
		interface lo
		ip router isis UNDERLAY
		isis passive
		interface eth1
		ip router isis UNDERLAY
		isis network point-to-point
		router bgp 65000
		bgp router-id 10.0.0.11
		no bgp default ipv4-unicast
		neighbor 10.0.0.12 remote-as 65000
		neighbor 10.0.0.12 update-source lo
		address-family l2vpn evpn
		neighbor 10.0.0.12 activate
		advertise-all-vni
		advertise-svi-ip
		exit-address-family
		exit
		vrf vrf-red
		vni 20010
		exit-vrf
		router bgp 65000 vrf vrf-red
		address-family ipv4 unicast
		redistribute connected
		exit-address-family
		address-family l2vpn evpn
		advertise ipv4 unicast
		exit-address-family
		exit
	`)

	joined := string(cfg)
	// The L2VNIs are learned from the kernel, they must not be configured.
	if strings.Contains(joined, "10010") || strings.Contains(joined, "10011") {
		t.Errorf("the L2VNIs must not appear in the configuration, they are learned from netlink:\n%s", joined)
	}
	// The underlay must not carry tenant routes.
	if strings.Contains(joined, "network 10.0.0.11/32") {
		t.Errorf("the loopback must be advertised by IS-IS, not by BGP")
	}
}

// TestFabricOnlyConfigKeepsTheUnderlay checks what a delete writes.
func TestFabricOnlyConfigKeepsTheUnderlay(t *testing.T) {
	spec := testSpec(t)
	spec.Normalize()
	cfg, err := spec.NodeConfigFabricOnly("leaf1")
	if err != nil {
		t.Fatalf("fabric only config: %v", err)
	}
	body := strings.Join(configBody(cfg), "\n")
	if !strings.Contains(body, "router isis UNDERLAY") {
		t.Errorf("the underlay must survive a delete:\n%s", body)
	}
	if strings.Contains(body, "vrf vrf-red") || strings.Contains(body, "vni 20010") {
		t.Errorf("the tenant configuration must be gone after a delete:\n%s", body)
	}
}

func TestApplySingleNode(t *testing.T) {
	spec := testSpec(t)
	links := NewRecordingLinkManager()
	control := &recordingConfig{}
	c := NewController(links, control)

	if err := c.Apply(context.Background(), spec, "leaf2"); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(links.Calls()) == 0 {
		t.Fatalf("no dataplane calls recorded")
	}
	if control.node != "leaf2" || len(control.config) == 0 {
		t.Fatalf("configuration was not installed (node=%q, %d bytes)", control.node, len(control.config))
	}
	if !strings.Contains(string(control.config), "hostname leaf2") {
		t.Errorf("the configuration is not for leaf2:\n%s", control.config)
	}
	joined := strings.Join(links.Calls(), "\n")
	if !strings.Contains(joined, "vlan eth2.120") || !strings.Contains(joined, "vlan eth2.220") {
		t.Errorf("leaf2 did not get its own VLANs:\n%s", joined)
	}
	if strings.Contains(joined, "eth2.110") || strings.Contains(joined, "eth2.210") {
		t.Errorf("leaf2 got leaf1's VLANs:\n%s", joined)
	}
	if strings.Contains(joined, "addr lo 10.0.0.11/32") {
		t.Errorf("applying leaf2 touched leaf1's loopback:\n%s", joined)
	}
}

func TestApplyIsIdempotent(t *testing.T) {
	spec := testSpec(t)
	links := NewRecordingLinkManager()
	control := &recordingConfig{}
	c := NewController(links, control)

	if err := c.Apply(context.Background(), spec, "leaf1"); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	firstLinks := strings.Join(links.Calls(), "\n")
	firstConfig := string(control.config)

	links.Reset()
	if err := c.Apply(context.Background(), spec, "leaf1"); err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if second := strings.Join(links.Calls(), "\n"); firstLinks != second {
		t.Fatalf("apply is not deterministic:\n--- first ---\n%s\n--- second ---\n%s", firstLinks, second)
	}
	if second := string(control.config); firstConfig != second {
		t.Fatalf("the generated configuration is not deterministic:\n--- first ---\n%s\n--- second ---\n%s", firstConfig, second)
	}
}

// TestDeleteOrder checks that the tenant configuration is removed before the
// dataplane disappears, and that the underlay is left alone.
func TestDeleteOrder(t *testing.T) {
	spec := testSpec(t)
	var events []string
	links := &tracingLinks{RecordingLinkManager: NewRecordingLinkManager(), events: &events}
	control := &tracingConfig{events: &events}
	c := NewController(links, control)

	if err := c.Delete(context.Background(), spec, "leaf1"); err != nil {
		t.Fatalf("delete: %v", err)
	}

	assertLines(t, "delete order", events, `
		config leaf1
		link delete eth2.210
		link delete vx10011
		link delete br10011
		link delete eth2.110
		link delete vx10010
		link delete br10010
		link delete vx20010
		link delete br20010
		link delete vrf-red
	`)
}

// tracingLinks and tracingConfig append every action to one ordered log.
type tracingLinks struct {
	*RecordingLinkManager
	events *[]string
}

func (t *tracingLinks) DeleteLink(name string) error {
	*t.events = append(*t.events, "link delete "+name)
	return t.RecordingLinkManager.DeleteLink(name)
}

type tracingConfig struct{ events *[]string }

func (t *tracingConfig) Apply(_ context.Context, node string, _ []byte) error {
	*t.events = append(*t.events, "config "+node)
	return nil
}

func TestApplyUnknownNode(t *testing.T) {
	spec := testSpec(t)
	c := NewController(NewRecordingLinkManager(), &recordingConfig{})
	err := c.Apply(context.Background(), spec, "spine1")
	if err == nil || !strings.Contains(err.Error(), "unknown node") {
		t.Fatalf("expected unknown node error, got %v", err)
	}
}

func TestApplyRejectsInvalidSpec(t *testing.T) {
	spec := testSpec(t)
	spec.VPCs[0].Segments[0].Gateway = mustAddr(t, "192.168.0.1")
	c := NewController(NewRecordingLinkManager(), &recordingConfig{})
	if err := c.Apply(context.Background(), spec, "leaf1"); err == nil {
		t.Fatal("expected validation error")
	}
}

func TestApplyDoesNotMutateCallerSpec(t *testing.T) {
	spec := testSpec(t)
	// Deliberately leave the spec un-normalized: defaults must not leak back.
	c := NewController(NewRecordingLinkManager(), &recordingConfig{})
	if err := c.Apply(context.Background(), spec, "leaf1"); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if spec.Fabric.ISISArea != "" {
		t.Errorf("apply mutated the caller's spec: isis area = %q", spec.Fabric.ISISArea)
	}
	if spec.Fabric.Nodes[0].ISISNET != "" {
		t.Errorf("apply mutated the caller's spec: isis net = %q", spec.Fabric.Nodes[0].ISISNET)
	}
	if !spec.VPCs[0].GatewayMAC.IsZero() {
		t.Errorf("apply mutated the caller's spec: gateway mac = %s", spec.VPCs[0].GatewayMAC)
	}
}

func TestApplyPropagatesConfigError(t *testing.T) {
	spec := testSpec(t)
	c := NewController(NewRecordingLinkManager(), failingConfig{})
	err := c.Apply(context.Background(), spec, "leaf1")
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected the config error to be reported, got %v", err)
	}
}

type failingConfig struct{}

func (failingConfig) Apply(context.Context, string, []byte) error { return errBoom }

var errBoom = errors.New("boom")

func TestPlanRelaxesReversePathFilteringBeforeCreatingLinks(t *testing.T) {
	spec := testSpec(t)
	rec := NewRecordingLinkManager()
	c := &Controller{Links: rec, Config: &recordingConfig{}, Sysctl: rec}

	calls, _, err := c.Plan(spec, "leaf1")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}

	sysctlIdx, vxlanIdx := -1, -1
	for i, call := range calls {
		switch {
		case strings.HasPrefix(call, "sysctl net.ipv4.conf.default.rp_filter=0"):
			sysctlIdx = i
		case strings.HasPrefix(call, "vxlan vx20010"):
			vxlanIdx = i
		}
	}
	if sysctlIdx < 0 {
		t.Fatalf("rp_filter was not relaxed:\n%s", strings.Join(calls, "\n"))
	}
	if vxlanIdx < 0 {
		t.Fatalf("no vxlan in the plan:\n%s", strings.Join(calls, "\n"))
	}
	if sysctlIdx > vxlanIdx {
		t.Errorf("rp_filter must be relaxed before the vxlan device is created")
	}
}

func TestSegmentWithoutPortsStillBuildsTheL2Domain(t *testing.T) {
	spec := testSpec(t)
	spec.VPCs[0].Segments[1].Ports = nil
	c := &Controller{Links: NewRecordingLinkManager(), Config: &recordingConfig{}}

	links, _, err := c.Plan(spec, "leaf1")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	joined := strings.Join(links, "\n")
	if !strings.Contains(joined, "vx10011") {
		t.Errorf("the db segment lost its vxlan device:\n%s", joined)
	}
	if strings.Contains(joined, "eth2.210") {
		t.Errorf("a segment without ports must not create an access interface:\n%s", joined)
	}
}

func TestNodeWithoutSegmentsGetsOnlyUnderlay(t *testing.T) {
	spec := testSpec(t)
	spec.VPCs[0].Segments[0].VLANs = map[string]uint16{"leaf2": 120}
	spec.VPCs[0].Segments[0].Ports = map[string][]string{"leaf2": {"eth2"}}
	spec.VPCs[0].Segments[1].VLANs = map[string]uint16{"leaf2": 220}
	spec.VPCs[0].Segments[1].Ports = map[string][]string{"leaf2": {"eth2"}}
	c := &Controller{Links: NewRecordingLinkManager(), Config: &recordingConfig{}}

	links, cfg, err := c.Plan(spec, "leaf1")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	joined := strings.Join(links, "\n")
	if strings.Contains(joined, "vrf-red") {
		t.Errorf("leaf1 should have no tenant dataplane:\n%s", joined)
	}
	body := strings.Join(configBody(cfg), "\n")
	if !strings.Contains(body, "router isis UNDERLAY") {
		t.Errorf("leaf1 should still get the IS-IS underlay")
	}
	if strings.Contains(body, "vrf vrf-red") {
		t.Errorf("leaf1 should have no tenant VRF config")
	}
}

// addSharedVPC adds a shared services VPC that only leaf2 carries, and makes
// the tenant VPC import it.
func addSharedVPC(t *testing.T, s *Spec) {
	t.Helper()
	s.VPCs = append(s.VPCs, VPC{
		Name:       "shared",
		L3VNI:      20030,
		ImportVRFs: []string{"red"},
		Segments: []Segment{{
			Name:    "svc",
			L2VNI:   10040,
			Subnet:  mustPrefix(t, "203.0.113.0/24"),
			Gateway: mustAddr(t, "203.0.113.1"),
			VLANs:   map[string]uint16{"leaf2": 530},
			Ports:   map[string][]string{"leaf2": {"eth2"}},
		}},
	})
	s.VPCs[0].ImportVRFs = []string{"shared"}
}

func TestImportedVPCPresentWithoutSegments(t *testing.T) {
	spec := testSpec(t)
	addSharedVPC(t, spec)
	c := &Controller{Links: NewRecordingLinkManager(), Config: &recordingConfig{}}

	// leaf1 carries no shared segment, but it imports the shared VPC, so its
	// VRF and L3VNI must still be installed for the leaked routes.
	links, cfg, err := c.Plan(spec, "leaf1")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	joined := strings.Join(links, "\n")
	for _, want := range []string{"vrf vrf-shared table", "vx20030 vni 20030", "master vx20030 -> br20030"} {
		if !strings.Contains(joined, want) {
			t.Errorf("leaf1 is missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "br10040") {
		t.Errorf("leaf1 must not get the shared segment's L2 dataplane:\n%s", joined)
	}
	// The shared prefix is reached through a route pointing at the imported
	// VRF device, not through a BGP leak.
	if !strings.Contains(joined, "203.0.113.0/24 dev vrf-shared") {
		t.Errorf("leaf1 must cross-reference the shared VRF:\n%s", joined)
	}
	if strings.Contains(string(cfg), "import vrf") {
		t.Errorf("routes must not be leaked through BGP (that causes an EVPN re-advertisement loop)")
	}

	// leaf2 carries the segment and imports the tenant VPC back.
	links2, _, err := c.Plan(spec, "leaf2")
	if err != nil {
		t.Fatalf("plan leaf2: %v", err)
	}
	joined2 := strings.Join(links2, "\n")
	for _, want := range []string{"br10040", "vlan eth2.530", "vx20030"} {
		if !strings.Contains(joined2, want) {
			t.Errorf("leaf2 is missing %q:\n%s", want, joined2)
		}
	}
	if !strings.Contains(joined2, "10.10.10.0/24 dev vrf-red") {
		t.Errorf("leaf2's shared VRF must cross-reference the tenant VRF:\n%s", joined2)
	}
}

func TestValidateImportVRFs(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Spec)
		want   string
	}{
		{
			name:   "unknown vpc",
			mutate: func(s *Spec) { s.VPCs[0].ImportVRFs = []string{"nope"} },
			want:   "unknown VPC",
		},
		{
			name:   "self import",
			mutate: func(s *Spec) { s.VPCs[0].ImportVRFs = []string{"red"} },
			want:   "must not reference itself",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := testSpec(t)
			s.Normalize()
			tc.mutate(s)
			err := s.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func addExternalPeer(t *testing.T, s *Spec) {
	t.Helper()
	s.VPCs[0].ExternalPeers = append(s.VPCs[0].ExternalPeers, ExternalPeer{
		Node:      "leaf1",
		Interface: "eth3",
		Address:   mustPrefix(t, "198.51.100.3/24"),
		Peer:      mustAddr(t, "198.51.100.2"),
		RemoteAS:  64500,
		Password:  "secret",
	})
}

func TestExternalPeerDataplaneAndConfig(t *testing.T) {
	spec := testSpec(t)
	addExternalPeer(t, spec)
	c := &Controller{Links: NewRecordingLinkManager(), Config: &recordingConfig{}}

	links, cfg, err := c.Plan(spec, "leaf1")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}

	joined := strings.Join(links, "\n")
	for _, want := range []string{
		"addr eth3 198.51.100.3/24",
		"master eth3 -> vrf-red",
		"up eth3",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("dataplane is missing %q:\n%s", want, joined)
		}
	}

	body := strings.Join(configBody(cfg), "\n")
	for _, want := range []string{
		"no bgp ebgp-requires-policy",
		"neighbor 198.51.100.2 remote-as 64500",
		"neighbor 198.51.100.2 password secret",
		"neighbor 198.51.100.2 activate",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("frr.conf is missing %q:\n%s", want, body)
		}
	}

	// The neighbour must be configured inside the tenant VRF, not globally.
	idx := strings.Index(body, "router bgp 65000 vrf vrf-red")
	if idx < 0 || !strings.Contains(body[idx:], "neighbor 198.51.100.2 activate") {
		t.Errorf("the external peer must live in the tenant VRF instance:\n%s", body)
	}
	if strings.Contains(body[:idx], "neighbor 198.51.100.2") {
		t.Errorf("the external peer must not be configured in the default instance")
	}
}

func TestExternalPeerWithVLAN(t *testing.T) {
	spec := testSpec(t)
	spec.VPCs[0].ExternalPeers = append(spec.VPCs[0].ExternalPeers, ExternalPeer{
		Node:      "leaf1",
		Interface: "eth2",
		VLAN:      999,
		Address:   mustPrefix(t, "198.51.100.3/24"),
		Peer:      mustAddr(t, "198.51.100.2"),
		RemoteAS:  64500,
	})
	c := &Controller{Links: NewRecordingLinkManager(), Config: &recordingConfig{}}

	links, _, err := c.Plan(spec, "leaf1")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	joined := strings.Join(links, "\n")
	for _, want := range []string{"vlan eth2.999 parent eth2 vid 999", "addr eth2.999 198.51.100.3/24", "master eth2.999 -> vrf-red"} {
		if !strings.Contains(joined, want) {
			t.Errorf("dataplane is missing %q:\n%s", want, joined)
		}
	}
}

// A node that only holds the external session for a VPC still needs the VRF.
func TestExternalPeerOnlyNodeGetsTheVRF(t *testing.T) {
	spec := testSpec(t)
	// leaf1 carries no segment of this VPC; it only holds the session.
	spec.VPCs[0].Segments[0].VLANs = map[string]uint16{"leaf2": 120}
	spec.VPCs[0].Segments[0].Ports = map[string][]string{"leaf2": {"eth2"}}
	spec.VPCs[0].Segments[1].VLANs = map[string]uint16{"leaf2": 220}
	spec.VPCs[0].Segments[1].Ports = map[string][]string{"leaf2": {"eth2"}}
	spec.VPCs[0].ExternalPeers = []ExternalPeer{{
		Node:      "leaf1",
		Interface: "eth3",
		Address:   mustPrefix(t, "198.51.100.3/24"),
		Peer:      mustAddr(t, "198.51.100.2"),
		RemoteAS:  64500,
	}}
	c := &Controller{Links: NewRecordingLinkManager(), Config: &recordingConfig{}}

	links, cfg, err := c.Plan(spec, "leaf1")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if !strings.Contains(strings.Join(links, "\n"), "vrf vrf-red table") {
		t.Errorf("the tenant VRF must exist:\n%s", strings.Join(links, "\n"))
	}
	if !strings.Contains(string(cfg), "neighbor 198.51.100.2 remote-as 64500") {
		t.Errorf("the external peer must be configured")
	}
}

func TestValidateExternalPeers(t *testing.T) {
	valid := func() ExternalPeer {
		return ExternalPeer{
			Node:      "leaf1",
			Interface: "eth3",
			Address:   mustPrefix(t, "198.51.100.3/24"),
			Peer:      mustAddr(t, "198.51.100.2"),
			RemoteAS:  64500,
		}
	}
	tests := []struct {
		name   string
		mutate func(*ExternalPeer)
		want   string
	}{
		{"unknown node", func(ep *ExternalPeer) { ep.Node = "spine1" }, "unknown node"},
		{"missing interface", func(ep *ExternalPeer) { ep.Interface = "" }, "interface must be set"},
		{"peer outside subnet", func(ep *ExternalPeer) { ep.Peer = mustAddr(t, "192.0.2.1") }, "outside the peering subnet"},
		{"missing remote as", func(ep *ExternalPeer) { ep.RemoteAS = 0 }, "remote_as must be set"},
		{"missing address", func(ep *ExternalPeer) { ep.Address = netip.Prefix{} }, "address must be set"},
		{"bad vlan", func(ep *ExternalPeer) { ep.VLAN = 5000 }, "out of range"},
		{"same as", func(ep *ExternalPeer) { ep.RemoteAS = 65000 }, "only configures eBGP peers"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := testSpec(t)
			s.Normalize()
			ep := valid()
			tc.mutate(&ep)
			s.VPCs[0].ExternalPeers = []ExternalPeer{ep}
			err := s.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}

	t.Run("duplicate peer", func(t *testing.T) {
		s := testSpec(t)
		s.Normalize()
		s.VPCs[0].ExternalPeers = []ExternalPeer{valid(), valid()}
		err := s.Validate()
		if err == nil || !strings.Contains(err.Error(), "already configured") {
			t.Fatalf("expected duplicate peer error, got %v", err)
		}
	})
}

func TestAnycastGatewayDisabledUsesPerNodeMAC(t *testing.T) {
	spec := testSpec(t)
	off := false
	spec.VPCs[0].AnycastGateway = &off
	c := &Controller{Links: NewRecordingLinkManager(), Config: &recordingConfig{}}

	leaf1, _, err := c.Plan(spec, "leaf1")
	if err != nil {
		t.Fatalf("plan leaf1: %v", err)
	}
	leaf2, _, err := c.Plan(spec, "leaf2")
	if err != nil {
		t.Fatalf("plan leaf2: %v", err)
	}

	// No neighbour suppression without the anycast gateway.
	for _, plan := range [][]string{leaf1, leaf2} {
		if strings.Contains(strings.Join(plan, "\n"), "neigh_suppress") {
			t.Errorf("neigh_suppress must be off when the anycast gateway is disabled:\n%s", strings.Join(plan, "\n"))
		}
	}

	macOn := func(lines []string) string {
		for _, l := range lines {
			if strings.HasPrefix(l, "bridge br10010 mac ") {
				return strings.TrimPrefix(l, "bridge br10010 mac ")
			}
		}
		return ""
	}
	m1, m2 := macOn(leaf1), macOn(leaf2)
	if m1 == "" || m2 == "" {
		t.Fatalf("no bridge mac in the plans: %q %q", m1, m2)
	}
	if m1 == m2 {
		t.Errorf("each node must derive its own MAC, both used %s", m1)
	}
	if m1 == DefaultAnycastMAC.String() || m2 == DefaultAnycastMAC.String() {
		t.Errorf("the shared anycast MAC must not be used")
	}
	// Stable across runs and segments differ.
	again, _, err := c.Plan(spec, "leaf2")
	if err != nil {
		t.Fatal(err)
	}
	if macOn(again) != m2 {
		t.Errorf("the derived MAC is not stable")
	}
	if v := spec.VPCs[0]; v.GatewayMACFor("leaf1", "web").String() == v.GatewayMACFor("leaf1", "db").String() {
		t.Errorf("segments must not share a MAC when the anycast gateway is off")
	}
}

func TestNATRules(t *testing.T) {
	spec := testSpec(t)
	addSharedVPC(t, spec)
	// red (10.10.10.0/24 and 10.20.20.0/24) is translated into the shared VPC.
	spec.VPCs[0].NAT = []NATRule{{
		Node: "leaf1",
		To:   "shared",
		SNAT: mustAddr(t, "203.0.113.100"),
	}}
	rec := NewRecordingLinkManager()
	c := &Controller{Links: rec, Config: &recordingConfig{}, NAT: rec}

	links, cfg, err := c.Plan(spec, "leaf1")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	joined := strings.Join(links, "\n")

	// One rule per source segment, targeting the shared prefix.
	for _, want := range []string{
		"nat 10.10.10.0/24 -> 203.0.113.0/24 snat 203.0.113.100",
		"nat 10.20.20.0/24 -> 203.0.113.0/24 snat 203.0.113.100",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing NAT rule %q:\n%s", want, joined)
		}
	}
	// The translated address is held in the target VRF so replies come back.
	if !strings.Contains(joined, "addr vrf-shared 203.0.113.100/32") {
		t.Errorf("the SNAT address must be local in the target VRF:\n%s", joined)
	}
	// Nothing is applied on the leaf that has no rule for it.
	leaf2Links, _, err := c.Plan(spec, "leaf2")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(leaf2Links, "\n"), "snat") {
		t.Errorf("leaf2 must not apply the rule:\n%s", strings.Join(leaf2Links, "\n"))
	}
	_ = cfg
}

func TestNATExplicitPrefixes(t *testing.T) {
	spec := testSpec(t)
	addSharedVPC(t, spec)
	spec.VPCs[0].NAT = []NATRule{{
		Node:        "leaf1",
		To:          "shared",
		Source:      []netip.Prefix{mustPrefix(t, "10.10.10.0/25")},
		Destination: []netip.Prefix{mustPrefix(t, "203.0.113.0/25")},
		SNAT:        mustAddr(t, "203.0.113.100"),
	}}
	rec := NewRecordingLinkManager()
	c := &Controller{Links: rec, Config: &recordingConfig{}, NAT: rec}
	links, _, err := c.Plan(spec, "leaf1")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	joined := strings.Join(links, "\n")
	if !strings.Contains(joined, "nat 10.10.10.0/25 -> 203.0.113.0/25 snat 203.0.113.100") {
		t.Errorf("explicit prefixes were not used:\n%s", joined)
	}
	if strings.Contains(joined, "nat 10.20.20.0/24") {
		t.Errorf("only the explicit source prefix must be translated:\n%s", joined)
	}
}

func TestValidateNAT(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Spec)
		want   string
	}{
		{"unknown target", func(s *Spec) { s.VPCs[0].NAT[0].To = "nope" }, "unknown target vpc"},
		{"self", func(s *Spec) { s.VPCs[0].NAT[0].To = "red" }, "cannot NAT into itself"},
		{"unknown node", func(s *Spec) { s.VPCs[0].NAT[0].Node = "spine1" }, "unknown node"},
		{"ipv6 source", func(s *Spec) { s.VPCs[0].NAT[0].Source = []netip.Prefix{mustPrefix(t, "2001:db8::/64")} }, "must be an IPv4 prefix"},
		{"ipv6 snat", func(s *Spec) { s.VPCs[0].NAT[0].SNAT = mustAddr(t, "2001:db8::1") }, "must be IPv4"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := testSpec(t)
			addSharedVPC(t, s)
			s.VPCs[0].NAT = []NATRule{{Node: "leaf1", To: "shared", SNAT: mustAddr(t, "203.0.113.100")}}
			s.Normalize()
			tc.mutate(s)
			err := s.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestServiceVIPPlan(t *testing.T) {
	spec := testSpec(t)
	spec.VPCs[0].Services = []Service{{
		Node:             "leaf2",
		VIP:              mustAddr(t, "10.50.50.100"),
		Backend:          mustAddr(t, "10.99.0.2"),
		BackendInterface: "svc0",
		Ports:            []ServicePort{{Port: 80, BackendPort: 8080}},
	}}
	rec := NewRecordingLinkManager()
	c := &Controller{Links: rec, Config: &recordingConfig{}, Services: rec}

	links, _, err := c.Plan(spec, "leaf2")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	joined := strings.Join(links, "\n")
	for _, want := range []string{
		"addr vrf-red 10.50.50.100/32",
		"master svc0 -> vrf-red",
		"xdp dnat vx20010 -> svc0 10.50.50.100:80 -> 10.99.0.2:8080",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q:\n%s", want, joined)
		}
	}

	// leaf1 only carries the VIP route, not the service.
	leaf1, _, err := c.Plan(spec, "leaf1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(leaf1, "\n"), "xdp") {
		t.Errorf("leaf1 must not attach the service:\n%s", strings.Join(leaf1, "\n"))
	}
}

func TestServiceDefaultsToL3VNIAndWebPorts(t *testing.T) {
	spec := testSpec(t)
	spec.VPCs[0].Services = []Service{{
		Node:             "leaf2",
		VIP:              mustAddr(t, "10.50.50.100"),
		Backend:          mustAddr(t, "10.99.0.2"),
		BackendInterface: "svc0",
	}}
	spec.Normalize()
	svc := spec.VPCs[0].Services[0]
	if got := spec.VPCs[0].FrontInterfaceFor(svc); got != "vx20010" {
		t.Errorf("front interface = %q, want vx20010", got)
	}
	if len(svc.Ports) != 2 || svc.Ports[0].Port != 80 || svc.Ports[1].Port != 443 {
		t.Errorf("default ports = %+v, want 80/443", svc.Ports)
	}
}

func TestValidateServices(t *testing.T) {
	base := func() Service {
		return Service{
			Node:             "leaf2",
			VIP:              mustAddr(t, "10.50.50.100"),
			Backend:          mustAddr(t, "10.99.0.2"),
			BackendInterface: "svc0",
			Ports:            []ServicePort{{Port: 80, BackendPort: 8080}},
		}
	}
	tests := []struct {
		name   string
		mutate func(*Service)
		want   string
	}{
		{"unknown node", func(s *Service) { s.Node = "spine1" }, "unknown node"},
		{"bad vip", func(s *Service) { s.VIP = netip.Addr{} }, "vip must be an IPv4 address"},
		{"bad backend", func(s *Service) { s.Backend = netip.MustParseAddr("2001:db8::1") }, "backend must be an IPv4 address"},
		{"no backend interface", func(s *Service) { s.BackendInterface = "" }, "backend_interface must be set"},
		{"zero port", func(s *Service) { s.Ports = []ServicePort{{Port: 0, BackendPort: 8080}} }, "port must not be zero"},
		{"zero backend port", func(s *Service) { s.Ports = []ServicePort{{Port: 80, BackendPort: 0}} }, "backend_port must not be zero"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := testSpec(t)
			s.Normalize()
			svc := base()
			tc.mutate(&svc)
			s.VPCs[0].Services = []Service{svc}
			err := s.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}

	t.Run("duplicate port", func(t *testing.T) {
		s := testSpec(t)
		s.Normalize()
		svc := base()
		svc.Ports = append(svc.Ports, ServicePort{Port: 80, BackendPort: 8081})
		s.VPCs[0].Services = []Service{svc}
		err := s.Validate()
		if err == nil || !strings.Contains(err.Error(), "already served") {
			t.Fatalf("expected duplicate port error, got %v", err)
		}
	})
}
