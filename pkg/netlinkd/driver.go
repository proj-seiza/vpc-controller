// Package netlinkd programs the VPC dataplane with netlink.
//
// The dataplane follows the traditional Linux EVPN model described in the FRR
// documentation: one VLAN aware capable bridge per MAC-VRF which doubles as the
// SVI, one traditional VXLAN device per L2VNI, and a separate bridge per
// L3VNI inside the tenant VRF.
package netlinkd

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strings"
	"syscall"

	"github.com/vishvananda/netlink"

	"github.com/proj-seiza/vpc-controller/pkg/vpc"
)

// LinkManager assertion: the netlink driver satisfies the controller's
// dataplane contract.
var _ vpc.LinkManager = (*Driver)(nil)

// Driver implements vpc.LinkManager on top of vishvananda/netlink.
//
// Every method converges the kernel towards the requested state, so the
// controller can replay a plan safely.
type Driver struct {
	// Log receives a record for each change. It may be nil.
	Log *slog.Logger
}

// New returns a Driver bound to the current network namespace.
func New() *Driver { return &Driver{} }

func (d *Driver) log() *slog.Logger {
	if d.Log == nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return d.Log
}

// EnsureVRF creates an L3 master device backed by the routing table.
func (d *Driver) EnsureVRF(name string, table uint32) error {
	existing, err := netlink.LinkByName(name)
	if err == nil {
		vrf, ok := existing.(*netlink.Vrf)
		if !ok {
			return fmt.Errorf("link %s exists but is %s, not a vrf", name, existing.Type())
		}
		if vrf.Table != table {
			return fmt.Errorf("vrf %s already exists with table %d, want %d", name, vrf.Table, table)
		}
		return netlink.LinkSetUp(existing)
	}
	if !isNotFound(err) {
		return fmt.Errorf("lookup vrf %s: %w", name, err)
	}

	attrs := netlink.NewLinkAttrs()
	attrs.Name = name
	if err := netlink.LinkAdd(&netlink.Vrf{LinkAttrs: attrs, Table: table}); err != nil {
		return fmt.Errorf("add vrf %s (table %d): %w", name, table, err)
	}
	d.log().Info("created vrf", "vrf", name, "table", table)
	return d.SetUp(name)
}

// EnsureBridge creates a bridge, optionally with a fixed hardware address.
func (d *Driver) EnsureBridge(name string, mac net.HardwareAddr) error {
	existing, err := netlink.LinkByName(name)
	switch {
	case err == nil:
		bridge, ok := existing.(*netlink.Bridge)
		if !ok {
			return fmt.Errorf("link %s exists but is %s, not a bridge", name, existing.Type())
		}
		if mac != nil && !equalMAC(bridge.HardwareAddr, mac) {
			if err := netlink.LinkSetHardwareAddr(bridge, mac); err != nil {
				return fmt.Errorf("set mac %s on %s: %w", mac, name, err)
			}
			d.log().Info("set bridge mac", "bridge", name, "mac", mac)
		}
		return netlink.LinkSetUp(bridge)
	case isNotFound(err):
		attrs := netlink.NewLinkAttrs()
		attrs.Name = name
		if mac != nil {
			attrs.HardwareAddr = mac
		}
		if err := netlink.LinkAdd(&netlink.Bridge{LinkAttrs: attrs}); err != nil {
			return fmt.Errorf("add bridge %s: %w", name, err)
		}
		if mac != nil {
			if l, err := netlink.LinkByName(name); err == nil {
				if err := netlink.LinkSetHardwareAddr(l, mac); err != nil {
					return fmt.Errorf("set mac %s on %s: %w", mac, name, err)
				}
			}
		}
		d.log().Info("created bridge", "bridge", name)
		return d.SetUp(name)
	default:
		return fmt.Errorf("lookup bridge %s: %w", name, err)
	}
}

// EnsureVXLAN creates a traditional (single VNI) VXLAN device bound to local.
func (d *Driver) EnsureVXLAN(name string, vni uint32, local netip.Addr, udpPort uint16, learning bool) error {
	existing, err := netlink.LinkByName(name)
	if err == nil {
		vx, ok := existing.(*netlink.Vxlan)
		if !ok {
			return fmt.Errorf("link %s exists but is %s, not a vxlan device", name, existing.Type())
		}
		if vx.VxlanId == int(vni) && localMatches(vx.SrcAddr, local) && (udpPort == 0 || vx.Port == 0 || vx.Port == int(udpPort)) {
			return netlink.LinkSetUp(vx)
		}
		// The existing device has a different identity: recreate it so the
		// reconcile converges instead of silently keeping stale state.
		if err := netlink.LinkDel(vx); err != nil {
			return fmt.Errorf("delete stale vxlan %s: %w", name, err)
		}
		d.log().Info("recreating vxlan", "vxlan", name, "old_vni", vx.VxlanId, "vni", vni)
	} else if !isNotFound(err) {
		return fmt.Errorf("lookup vxlan %s: %w", name, err)
	}

	attrs := netlink.NewLinkAttrs()
	attrs.Name = name
	v := &netlink.Vxlan{
		LinkAttrs: attrs,
		VxlanId:   int(vni),
		Port:      int(udpPort),
		Learning:  learning,
	}
	if local.IsValid() {
		v.SrcAddr = net.IP(local.AsSlice())
	}
	if err := netlink.LinkAdd(v); err != nil {
		return fmt.Errorf("add vxlan %s (vni %d): %w", name, vni, err)
	}
	d.log().Info("created vxlan", "vxlan", name, "vni", vni, "local", local, "port", udpPort)
	return d.SetUp(name)
}

// EnsureVLAN creates a tagged sub-interface of parent.
func (d *Driver) EnsureVLAN(name, parent string, vlan uint16) error {
	existing, err := netlink.LinkByName(name)
	if err == nil {
		v, ok := existing.(*netlink.Vlan)
		if !ok {
			return fmt.Errorf("link %s exists but is %s, not a vlan device", name, existing.Type())
		}
		if v.VlanId != int(vlan) {
			if err := netlink.LinkDel(v); err != nil {
				return fmt.Errorf("delete stale vlan %s: %w", name, err)
			}
		} else {
			return netlink.LinkSetUp(v)
		}
	} else if !isNotFound(err) {
		return fmt.Errorf("lookup vlan %s: %w", name, err)
	}

	parentLink, err := netlink.LinkByName(parent)
	if err != nil {
		return fmt.Errorf("lookup parent %s: %w", parent, err)
	}
	attrs := netlink.NewLinkAttrs()
	attrs.Name = name
	attrs.ParentIndex = parentLink.Attrs().Index
	v := &netlink.Vlan{
		LinkAttrs:    attrs,
		VlanId:       int(vlan),
		VlanProtocol: netlink.VLAN_PROTOCOL_8021Q,
	}
	if err := netlink.LinkAdd(v); err != nil {
		return fmt.Errorf("add vlan %s (parent %s, vid %d): %w", name, parent, vlan, err)
	}
	d.log().Info("created vlan", "vlan", name, "parent", parent, "vid", vlan)
	return d.SetUp(name)
}

// SetMaster enslaves child to parent.
func (d *Driver) SetMaster(child, parent string) error {
	childLink, err := netlink.LinkByName(child)
	if err != nil {
		return fmt.Errorf("lookup %s: %w", child, err)
	}
	parentLink, err := netlink.LinkByName(parent)
	if err != nil {
		return fmt.Errorf("lookup %s: %w", parent, err)
	}
	if childLink.Attrs().MasterIndex == parentLink.Attrs().Index {
		return nil
	}
	if err := netlink.LinkSetMaster(childLink, parentLink); err != nil {
		return fmt.Errorf("set master of %s to %s: %w", child, parent, err)
	}
	return nil
}

// SetNeighSuppress turns ARP/ND suppression on or off for a bridge port.
func (d *Driver) SetNeighSuppress(name string, on bool) error {
	l, err := netlink.LinkByName(name)
	if err != nil {
		return fmt.Errorf("lookup %s: %w", name, err)
	}
	if err := netlink.LinkSetBrNeighSuppress(l, on); err != nil {
		return fmt.Errorf("set neigh_suppress %t on %s: %w", on, name, err)
	}
	return nil
}

// EnsureRoute makes dst reachable through the device dev inside a VRF table.
//
// Pointing the nexthop at a VRF device is what "ip route add X dev vrf-Y"
// does: the kernel re-resolves the packet in vrf-Y's table. That gives
// cross-VRF reachability without leaking routes through BGP, so nothing is
// re-advertised into EVPN and no forwarding loop can form.
func (d *Driver) EnsureRoute(table uint32, dst netip.Prefix, dev string) error {
	link, err := netlink.LinkByName(dev)
	if err != nil {
		return fmt.Errorf("lookup %s: %w", dev, err)
	}
	route := &netlink.Route{
		Table:     int(table),
		LinkIndex: link.Attrs().Index,
		Dst:       toIPNet(dst),
		Scope:     netlink.SCOPE_LINK,
	}
	if err := netlink.RouteReplace(route); err != nil {
		return fmt.Errorf("replace route %s dev %s table %d: %w", dst, dev, table, err)
	}
	return nil
}

// AddAddress adds addr to the link, replacing an identical address.
func (d *Driver) AddAddress(link string, addr netip.Prefix) error {
	l, err := netlink.LinkByName(link)
	if err != nil {
		return fmt.Errorf("lookup %s: %w", link, err)
	}
	if err := netlink.AddrReplace(l, &netlink.Addr{IPNet: toIPNet(addr)}); err != nil {
		return fmt.Errorf("add %s to %s: %w", addr, link, err)
	}
	return nil
}

// SetUp brings the link up.
func (d *Driver) SetUp(name string) error {
	l, err := netlink.LinkByName(name)
	if err != nil {
		return fmt.Errorf("lookup %s: %w", name, err)
	}
	if l.Attrs().Flags&net.FlagUp != 0 {
		return nil
	}
	if err := netlink.LinkSetUp(l); err != nil {
		return fmt.Errorf("up %s: %w", name, err)
	}
	return nil
}

// DeleteLink removes the link and is a no-op when it does not exist.
func (d *Driver) DeleteLink(name string) error {
	l, err := netlink.LinkByName(name)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("lookup %s: %w", name, err)
	}
	if err := netlink.LinkDel(l); err != nil {
		return fmt.Errorf("delete %s: %w", name, err)
	}
	d.log().Info("deleted link", "link", name)
	return nil
}

func isNotFound(err error) bool {
	var nf netlink.LinkNotFoundError
	if errors.As(err, &nf) {
		return true
	}
	return errors.Is(err, syscall.ENODEV) || errors.Is(err, syscall.ENOENT)
}

func equalMAC(a, b net.HardwareAddr) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func localMatches(have net.IP, want netip.Addr) bool {
	if !want.IsValid() {
		return true
	}
	if have == nil {
		return false
	}
	got, ok := netip.AddrFromSlice(have)
	if !ok {
		return false
	}
	return got.Unmap() == want.Unmap()
}

func toIPNet(p netip.Prefix) *net.IPNet {
	if !p.IsValid() {
		return nil
	}
	addr := p.Addr()
	bits := p.Bits()
	if addr.Is4() {
		return &net.IPNet{IP: net.IP(addr.AsSlice()), Mask: net.CIDRMask(bits, 32)}
	}
	return &net.IPNet{IP: net.IP(addr.AsSlice()), Mask: net.CIDRMask(bits, 128)}
}

// SetSysctl implements vpc.SysctlWriter by writing to /proc/sys.
func (d *Driver) SetSysctl(key, value string) error {
	if strings.Contains(key, "..") || strings.HasPrefix(key, "/") {
		return fmt.Errorf("invalid sysctl name %q", key)
	}
	path := "/proc/sys/" + strings.ReplaceAll(key, ".", "/")
	if err := os.WriteFile(path, []byte(value), 0o644); err != nil {
		return fmt.Errorf("sysctl %s=%s: %w", key, value, err)
	}
	d.log().Debug("set sysctl", "key", key, "value", value)
	return nil
}
