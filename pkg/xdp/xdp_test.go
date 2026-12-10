package xdp

import (
	"encoding/binary"
	"net/netip"
	"testing"
)

func TestNtoh32(t *testing.T) {
	addr := netip.MustParseAddr("203.0.113.200")
	got := ntoh32(addr)
	// The map value must have the same byte layout as the packet field.
	var b [4]byte
	binary.NativeEndian.PutUint32(b[:], got)
	if b != addr.As4() {
		t.Errorf("ntoh32(%s) stored as %v, want %v", addr, b, addr.As4())
	}
}

func TestNtoh16(t *testing.T) {
	got := ntoh16(8080)
	var b [2]byte
	binary.NativeEndian.PutUint16(b[:], got)
	if b[0] != 0x1f || b[1] != 0x90 {
		t.Errorf("ntoh16(8080) stored as %v, want [0x1f 0x90]", b)
	}
}

func TestLoadRejectsIPv6(t *testing.T) {
	_, err := Load([]VIP{{
		Address: netip.MustParseAddr("2001:db8::1"),
		Port:    80,
		Backend: netip.MustParseAddr("10.99.0.2"),
	}})
	if err == nil {
		t.Fatal("expected an error for an IPv6 VIP")
	}
}
