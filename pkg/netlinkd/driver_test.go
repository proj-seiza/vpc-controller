package netlinkd

import (
	"net"
	"net/netip"
	"os"
	"runtime"
	"syscall"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

func TestToIPNet(t *testing.T) {
	p := netip.MustParsePrefix("10.10.10.1/24")
	ipnet := toIPNet(p)
	if ipnet.String() != "10.10.10.1/24" {
		t.Errorf("toIPNet(%s) = %s", p, ipnet)
	}
	if toIPNet(netip.Prefix{}) != nil {
		t.Errorf("invalid prefix should map to nil")
	}
}

func TestEqualMAC(t *testing.T) {
	a := net.HardwareAddr{0xaa, 0xbb, 0xcc, 0x00, 0x00, 0x01}
	b := net.HardwareAddr{0xaa, 0xbb, 0xcc, 0x00, 0x00, 0x01}
	c := net.HardwareAddr{0xaa, 0xbb, 0xcc, 0x00, 0x00, 0x02}
	if !equalMAC(a, b) {
		t.Error("identical MACs compared unequal")
	}
	if equalMAC(a, c) {
		t.Error("different MACs compared equal")
	}
	if equalMAC(a, nil) {
		t.Error("nil MAC compared equal")
	}
}

func TestLocalMatches(t *testing.T) {
	v4 := net.ParseIP("10.0.0.11")
	if !localMatches(v4, netip.MustParseAddr("10.0.0.11")) {
		t.Error("same address did not match")
	}
	if localMatches(v4, netip.MustParseAddr("10.0.0.12")) {
		t.Error("different address matched")
	}
	if !localMatches(nil, netip.Addr{}) {
		t.Error("an unset desired address should match anything")
	}
	if localMatches(nil, netip.MustParseAddr("10.0.0.11")) {
		t.Error("nil current address should not match a desired one")
	}
}

func TestIsNotFound(t *testing.T) {
	var missing netlink.LinkNotFoundError
	_ = missing
	if isNotFound(nil) {
		t.Error("nil is not a not-found error")
	}
	// ENOENT is what the kernel returns for a missing ifindex.
	if !isNotFound(syscall.ENOENT) {
		t.Error("ENOENT should count as not found")
	}
	if !isNotFound(netlink.LinkNotFoundError{}) {
		t.Error("LinkNotFoundError should count as not found")
	}
}

// TestDriverInNetns exercises the real netlink path inside a private network
// namespace so that nothing leaks onto the host.
//
// It is skipped unless VPC_NETLINK_TESTS=1 because it needs CAP_SYS_ADMIN and
// CAP_NET_ADMIN, which the containerlab runs provide but a normal `go test`
// does not.
func TestDriverInNetns(t *testing.T) {
	if os.Getenv("VPC_NETLINK_TESTS") == "" {
		t.Skip("set VPC_NETLINK_TESTS=1 to run the privileged netlink tests")
	}

	// Creating a netns switches the current OS thread into it, so the thread
	// must stay locked for the whole test.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	original, err := netns.Get()
	if err != nil {
		t.Skipf("cannot read the current network namespace: %v", err)
	}
	defer original.Close()

	created, err := netns.New()
	if err != nil {
		t.Skipf("cannot create a network namespace: %v", err)
	}
	defer func() {
		if err := netns.Set(original); err != nil {
			t.Fatalf("restore network namespace: %v", err)
		}
		created.Close()
	}()

	d := New()

	// A dummy device stands in for the access port.
	attrs := netlink.NewLinkAttrs()
	attrs.Name = "eth9"
	if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: attrs}); err != nil {
		t.Fatalf("add dummy: %v", err)
	}
	if err := netlink.LinkSetUp(mustLink(t, "eth9")); err != nil {
		t.Fatalf("up dummy: %v", err)
	}

	gwMAC, err := net.ParseMAC("aa:bb:cc:00:00:01")
	if err != nil {
		t.Fatal(err)
	}
	lo := netip.MustParseAddr("10.0.0.11")

	steps := []struct {
		name string
		run  func() error
	}{
		{"vrf", func() error { return d.EnsureVRF("vrf-red", 1000) }},
		{"bridge", func() error { return d.EnsureBridge("br10010", gwMAC) }},
		{"bridge in vrf", func() error { return d.SetMaster("br10010", "vrf-red") }},
		{"gateway address", func() error { return d.AddAddress("br10010", netip.MustParsePrefix("10.10.10.1/24")) }},
		{"vxlan", func() error { return d.EnsureVXLAN("vx10010", 10010, lo, 4789, false) }},
		{"vxlan in bridge", func() error { return d.SetMaster("vx10010", "br10010") }},
		{"access vlan", func() error { return d.EnsureVLAN("eth9.110", "eth9", 110) }},
		{"access in bridge", func() error { return d.SetMaster("eth9.110", "br10010") }},
		{"bridge up", func() error { return d.SetUp("br10010") }},
	}
	for _, step := range steps {
		if err := step.run(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
	}

	// Everything must be idempotent: replaying the plan must be a no-op.
	for _, step := range steps {
		if err := step.run(); err != nil {
			t.Fatalf("%s (replay): %v", step.name, err)
		}
	}

	vx, ok := mustLink(t, "vx10010").(*netlink.Vxlan)
	if !ok {
		t.Fatalf("vx10010 is not a vxlan device")
	}
	if vx.VxlanId != 10010 {
		t.Errorf("vxlan id = %d, want 10010", vx.VxlanId)
	}
	if vx.Port != 4789 {
		t.Errorf("vxlan port = %d, want 4789", vx.Port)
	}

	vlan, ok := mustLink(t, "eth9.110").(*netlink.Vlan)
	if !ok {
		t.Fatalf("eth9.110 is not a vlan device")
	}
	if vlan.VlanId != 110 {
		t.Errorf("vlan id = %d, want 110", vlan.VlanId)
	}
	if vlan.ParentIndex != mustLink(t, "eth9").Attrs().Index {
		t.Errorf("vlan parent = %d", vlan.ParentIndex)
	}

	bridge := mustLink(t, "br10010")
	if bridge.Attrs().MasterIndex != mustLink(t, "vrf-red").Attrs().Index {
		t.Errorf("bridge is not enslaved to the vrf")
	}

	addrs, err := netlink.AddrList(bridge, netlink.FAMILY_V4)
	if err != nil {
		t.Fatalf("list addrs: %v", err)
	}
	if len(addrs) != 1 || addrs[0].IP.String() != "10.10.10.1" {
		t.Errorf("bridge addresses = %v, want [10.10.10.1]", addrs)
	}

	// Tear down in the same order the controller uses.
	for _, name := range []string{"eth9.110", "vx10010", "br10010", "vrf-red"} {
		if err := d.DeleteLink(name); err != nil {
			t.Fatalf("delete %s: %v", name, err)
		}
	}
	for _, name := range []string{"eth9.110", "vx10010", "br10010", "vrf-red"} {
		if err := d.DeleteLink(name); err != nil {
			t.Fatalf("delete %s again should be a no-op: %v", name, err)
		}
	}
}

func mustLink(t *testing.T, name string) netlink.Link {
	t.Helper()
	l, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf("link %s: %v", name, err)
	}
	return l
}
