package vpc

import (
	"context"
	"fmt"
	"net"
	"net/netip"
)

// LinkManager is the dataplane driver. Every method is expected to be
// idempotent and to converge the kernel towards the requested state, so that a
// reconcile can be repeated safely.
//
// The interface deliberately speaks in plain strings, integers and addresses so
// that it can be implemented by netlink, by a recorder for dry runs, or by a
// test double, without any of them depending on each other.
type LinkManager interface {
	// EnsureVRF creates an L3 master device backed by the routing table.
	EnsureVRF(name string, table uint32) error

	// EnsureBridge creates a bridge. When mac is non-nil the bridge is given
	// that hardware address, which is how the anycast gateway MAC is shared.
	EnsureBridge(name string, mac net.HardwareAddr) error

	// EnsureVXLAN creates a VXLAN device whose source address is local.
	EnsureVXLAN(name string, vni uint32, local netip.Addr, udpPort uint16, learning bool) error

	// EnsureVLAN creates a tagged sub-interface of parent.
	EnsureVLAN(name, parent string, vlan uint16) error

	// EnsureRoute makes dst reachable through the device dev inside the
	// routing table of a VRF. It is used for cross-VRF references: a route
	// pointing at another VRF device re-resolves in that VRF's table.
	EnsureRoute(table uint32, dst netip.Prefix, dev string) error

	// SetMaster enslaves child to parent.
	SetMaster(child, parent string) error

	// AddAddress adds addr to the link.
	AddAddress(link string, addr netip.Prefix) error

	// SetUp brings the link up.
	SetUp(name string) error

	// DeleteLink removes the link, and is a no-op when it does not exist.
	DeleteLink(name string) error
}

// SysctlWriter applies kernel tunables. The EVPN L3 dataplane needs reverse
// path filtering to be off on the interfaces that carry the VNIs; when a
// Controller has a SysctlWriter it sets them before creating the interfaces so
// that new links inherit the value.
type SysctlWriter interface {
	// SetSysctl sets a kernel tunable by its dotted name, for example
	// "net.ipv4.conf.default.rp_filter".
	SetSysctl(key, value string) error
}

// FRRManager is the control plane driver: it applies configuration and runs
// show commands. *frr.Client implements it.
type FRRManager interface {
	// Apply enters configuration mode, runs commands in order and leaves it.
	Apply(ctx context.Context, commands []string) error

	// Query runs a single operational command and returns its output.
	Query(ctx context.Context, command string) (string, error)
}

// RecordingLinkManager records every call instead of touching the kernel. It
// backs --dry-run and the golden tests: the recorded call list is the plan.
type RecordingLinkManager struct {
	calls []string
}

// NewRecordingLinkManager returns an empty recorder.
func NewRecordingLinkManager() *RecordingLinkManager { return &RecordingLinkManager{} }

// Calls returns the recorded calls in execution order.
func (r *RecordingLinkManager) Calls() []string {
	out := make([]string, len(r.calls))
	copy(out, r.calls)
	return out
}

// Reset drops all recorded calls.
func (r *RecordingLinkManager) Reset() { r.calls = nil }

func (r *RecordingLinkManager) record(format string, args ...any) error {
	r.calls = append(r.calls, fmt.Sprintf(format, args...))
	return nil
}

// EnsureVRF implements LinkManager.
func (r *RecordingLinkManager) EnsureVRF(name string, table uint32) error {
	return r.record("vrf %s table %d", name, table)
}

// EnsureBridge implements LinkManager.
func (r *RecordingLinkManager) EnsureBridge(name string, mac net.HardwareAddr) error {
	if mac == nil {
		return r.record("bridge %s", name)
	}
	return r.record("bridge %s mac %s", name, mac)
}

// EnsureVXLAN implements LinkManager.
func (r *RecordingLinkManager) EnsureVXLAN(name string, vni uint32, local netip.Addr, udpPort uint16, learning bool) error {
	return r.record("vxlan %s vni %d local %s port %d learning %t", name, vni, local, udpPort, learning)
}

// EnsureVLAN implements LinkManager.
func (r *RecordingLinkManager) EnsureVLAN(name, parent string, vlan uint16) error {
	return r.record("vlan %s parent %s vid %d", name, parent, vlan)
}

// SetMaster implements LinkManager.
func (r *RecordingLinkManager) SetMaster(child, parent string) error {
	return r.record("master %s -> %s", child, parent)
}

// AddAddress implements LinkManager.
func (r *RecordingLinkManager) AddAddress(link string, addr netip.Prefix) error {
	return r.record("addr %s %s", link, addr)
}

// SetUp implements LinkManager.
func (r *RecordingLinkManager) SetUp(name string) error { return r.record("up %s", name) }

// EnsureRoute implements LinkManager.
func (r *RecordingLinkManager) EnsureRoute(table uint32, dst netip.Prefix, dev string) error {
	return r.record("route table %d %s dev %s", table, dst, dev)
}

// DeleteLink implements LinkManager.
func (r *RecordingLinkManager) DeleteLink(name string) error { return r.record("delete %s", name) }

// SetSysctl implements SysctlWriter.
func (r *RecordingLinkManager) SetSysctl(key, value string) error {
	return r.record("sysctl %s=%s", key, value)
}

// recordingFRR records control plane commands instead of applying them.
type recordingFRR struct {
	commands []string
}

func (r *recordingFRR) Apply(_ context.Context, commands []string) error {
	r.commands = append(r.commands, commands...)
	return nil
}

func (r *recordingFRR) Query(_ context.Context, _ string) (string, error) { return "", nil }
