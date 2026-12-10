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

	// SetNeighSuppress turns ARP/ND suppression on or off for a bridge port.
	// It is what makes the distributed anycast gateway scale: the VXLAN port
	// answers from the EVPN table instead of flooding the request.
	SetNeighSuppress(link string, on bool) error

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

// ConfigApplier installs the FRR configuration of a node.
//
// The controller renders the complete frr.conf for the node from the spec and
// hands it over; the implementation is responsible for writing it where FRR
// reads it and for making the running daemons pick it up. Implementations that
// only write the file (no reload) are valid: the next daemon restart applies it.
type ConfigApplier interface {
	Apply(ctx context.Context, node string, config []byte) error
}

// NATApplier installs the source NAT rules of a node. Implementations are
// expected to replace the previous rule set, so that a reconcile converges.
type NATApplier interface {
	// ApplyNAT installs exactly these rules; an empty list clears them.
	ApplyNAT(ctx context.Context, rules []NATRuleSpec) error
}

// NATRuleSpec is one resolved source NAT rule.
type NATRuleSpec struct {
	Source      netip.Prefix
	Destination netip.Prefix
	SNAT        netip.Addr
}

// ServiceApplier installs the XDP DNAT that serves VPC VIPs from nginx.
type ServiceApplier interface {
	// ApplyServices installs the bindings. A binding with no VIPs detaches
	// whatever was attached to its interfaces.
	ApplyServices(ctx context.Context, bindings []ServiceBinding) error
}

// ServiceBinding is one front/backend interface pair with the VIPs served
// through it.
type ServiceBinding struct {
	// Front is where the VPC's traffic arrives (the VNI device).
	Front string
	// Backend is the veth towards nginx.
	Backend string
	// VIPs are the service addresses and their port mappings.
	VIPs []ServiceVIP
}

// ServiceVIP is one VIP/port pair and the backend that answers for it.
type ServiceVIP struct {
	Address     netip.Addr
	Port        uint16
	Backend     netip.Addr
	BackendPort uint16
}

// QueryRunner runs operational ("show") commands. The controller only uses it
// to report status; configuration never goes through it.
type QueryRunner interface {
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

// EnsureRoute implements LinkManager.
func (r *RecordingLinkManager) EnsureRoute(table uint32, dst netip.Prefix, dev string) error {
	return r.record("route table %d %s dev %s", table, dst, dev)
}

// SetMaster implements LinkManager.
func (r *RecordingLinkManager) SetMaster(child, parent string) error {
	return r.record("master %s -> %s", child, parent)
}

// SetNeighSuppress implements LinkManager.
func (r *RecordingLinkManager) SetNeighSuppress(link string, on bool) error {
	return r.record("neigh_suppress %s %t", link, on)
}

// ApplyServices implements ServiceApplier.
func (r *RecordingLinkManager) ApplyServices(_ context.Context, bindings []ServiceBinding) error {
	for _, b := range bindings {
		if len(b.VIPs) == 0 {
			r.record("xdp detach %s %s", b.Front, b.Backend)
			continue
		}
		for _, v := range b.VIPs {
			r.record("xdp dnat %s -> %s %s:%d -> %s:%d", b.Front, b.Backend, v.Address, v.Port, v.Backend, v.BackendPort)
		}
	}
	return nil
}

// ApplyNAT implements NATApplier.
func (r *RecordingLinkManager) ApplyNAT(_ context.Context, rules []NATRuleSpec) error {
	if len(rules) == 0 {
		return r.record("nat flush")
	}
	for _, rule := range rules {
		from := rule.Source.String()
		if !rule.Source.IsValid() {
			from = "any"
		}
		to := rule.Destination.String()
		if !rule.Destination.IsValid() {
			to = "any"
		}
		snat := rule.SNAT.String()
		if !rule.SNAT.IsValid() {
			snat = "masquerade"
		}
		r.record("nat %s -> %s snat %s", from, to, snat)
	}
	return nil
}

// AddAddress implements LinkManager.
func (r *RecordingLinkManager) AddAddress(link string, addr netip.Prefix) error {
	return r.record("addr %s %s", link, addr)
}

// SetUp implements LinkManager.
func (r *RecordingLinkManager) SetUp(name string) error { return r.record("up %s", name) }

// DeleteLink implements LinkManager.
func (r *RecordingLinkManager) DeleteLink(name string) error { return r.record("delete %s", name) }

// SetSysctl implements SysctlWriter.
func (r *RecordingLinkManager) SetSysctl(key, value string) error {
	return r.record("sysctl %s=%s", key, value)
}

// recordingConfig records the rendered configuration instead of writing it.
type recordingConfig struct {
	node   string
	config []byte
}

func (r *recordingConfig) Apply(_ context.Context, node string, config []byte) error {
	r.node = node
	r.config = append([]byte(nil), config...)
	return nil
}

// recordingQuery answers status queries with empty output.
type recordingQuery struct{}

func (recordingQuery) Query(context.Context, string) (string, error) { return "", nil }
