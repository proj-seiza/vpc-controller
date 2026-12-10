// Package xdp loads and attaches the eBPF/XDP programs that implement DNAT for
// VPC service VIPs.
//
// The programs live in bpf/xdp_dnat.c and are compiled by scripts/build-bpf.sh
// into xdp_dnat_bpfel.o, which is embedded here. Two programs share one set of
// maps:
//
//	xdp_dnat      on the front interface (the VPC's VNI device): rewrites
//	              TCP 80/443 traffic addressed to a VIP to the backend.
//	xdp_rev_dnat  on the backend interface (the veth towards the service):
//	              rewrites the replies back to the VIP.
//
// Attachment goes through netlink rather than a bpf_link handle: the program
// then stays attached after this process exits, which matters because vpcctl is
// a one shot command.
package xdp

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"

	"github.com/cilium/ebpf"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
)

//go:embed xdp_dnat_bpfel.o
var object []byte

// VIP is one service address and the backend that answers for it.
type VIP struct {
	Address     netip.Addr
	Port        uint16
	Backend     netip.Addr
	BackendPort uint16
}

// Stats are the program counters.
type Stats struct {
	Seen        uint64
	Translated  uint64
	Reverse     uint64
	ParseErrors uint64
}

// Program is a loaded collection with its maps populated.
type Program struct {
	collection *ebpf.Collection
}

// Load parses the embedded object, loads it into the kernel and fills the VIP
// table. The maps are owned by the loaded programs, so they stay alive as long
// as the programs are attached.
func Load(vips []VIP) (*Program, error) {
	spec, err := ebpf.LoadCollectionSpecFromReader(bytes.NewReader(object))
	if err != nil {
		return nil, fmt.Errorf("parse xdp object: %w", err)
	}
	collection, err := ebpf.NewCollection(spec)
	if err != nil {
		return nil, fmt.Errorf("load xdp programs: %w", err)
	}

	vipMap, ok := collection.Maps["vip_map"]
	if !ok {
		collection.Close()
		return nil, errors.New("xdp object has no vip_map")
	}
	for _, v := range vips {
		if !v.Address.Is4() || !v.Backend.Is4() {
			collection.Close()
			return nil, fmt.Errorf("vip %s -> %s: only IPv4 is supported", v.Address, v.Backend)
		}
		key := vipKey{Address: ntoh32(v.Address), Port: ntoh16(v.Port)}
		val := vipVal{Backend: ntoh32(v.Backend), Port: ntoh16(v.BackendPort)}
		if err := vipMap.Put(key, val); err != nil {
			collection.Close()
			return nil, fmt.Errorf("populate vip map: %w", err)
		}
	}
	return &Program{collection: collection}, nil
}

// Attach installs the DNAT program on the front interface and the reverse
// program on the backend interface, replacing anything attached before.
func (p *Program) Attach(front, backend string) error {
	dnat, ok := p.collection.Programs["xdp_dnat"]
	if !ok {
		return errors.New("xdp object has no xdp_dnat program")
	}
	rev, ok := p.collection.Programs["xdp_rev_dnat"]
	if !ok {
		return errors.New("xdp object has no xdp_rev_dnat program")
	}

	if err := attach(front, dnat); err != nil {
		return fmt.Errorf("attach xdp to %s: %w", front, err)
	}
	if err := attach(backend, rev); err != nil {
		_ = Detach(front)
		return fmt.Errorf("attach xdp to %s: %w", backend, err)
	}
	return nil
}

// Detach removes the XDP program from an interface.
func Detach(iface string) error {
	link, err := netlink.LinkByName(iface)
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if errors.As(err, &notFound) {
			return nil
		}
		return fmt.Errorf("lookup %s: %w", iface, err)
	}
	if err := netlink.LinkSetXdpFd(link, -1); err != nil {
		return fmt.Errorf("detach xdp from %s: %w", iface, err)
	}
	return nil
}

// Stats reads the per CPU counters and sums them.
func (p *Program) Stats() (Stats, error) {
	statsMap, ok := p.collection.Maps["stats"]
	if !ok {
		return Stats{}, errors.New("xdp object has no stats map")
	}
	var out Stats
	for idx, dst := range []*uint64{&out.Seen, &out.Translated, &out.Reverse, &out.ParseErrors} {
		var values []uint64
		if err := statsMap.Lookup(uint32(idx), &values); err != nil {
			return out, fmt.Errorf("read counter %d: %w", idx, err)
		}
		for _, v := range values {
			*dst += v
		}
	}
	return out, nil
}

// Close releases the program handles. Attached programs keep running; call
// Detach first to remove them.
func (p *Program) Close() error {
	if p.collection == nil {
		return nil
	}
	p.collection.Close()
	p.collection = nil
	return nil
}

func attach(iface string, prog *ebpf.Program) error {
	link, err := netlink.LinkByName(iface)
	if err != nil {
		return fmt.Errorf("lookup %s: %w", iface, err)
	}
	// Generic (SKB) mode: vxlan and veth have no native XDP support, and the
	// generic path runs the program on any device.
	return netlink.LinkSetXdpFdWithFlags(link, prog.FD(), nl.XDP_FLAGS_SKB_MODE)
}

// ntoh32 returns the four bytes of an IPv4 address in network order as a host
// integer, so that the map value has the same byte layout as the packet field.
func ntoh32(addr netip.Addr) uint32 {
	b := addr.As4()
	return binary.NativeEndian.Uint32(b[:])
}

// ntoh16 does the same for a port.
func ntoh16(port uint16) uint16 {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], port)
	return binary.NativeEndian.Uint16(b[:])
}

// vipKey and vipVal mirror struct vip_key and struct vip_val in the C program.
type vipKey struct {
	Address uint32
	Port    uint16
	Pad     uint16
}

type vipVal struct {
	Backend uint32
	Port    uint16
	Pad     uint16
}
