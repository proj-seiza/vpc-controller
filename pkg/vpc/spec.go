// Package vpc models and reconciles a VPC: a tenant routed domain (one VRF,
// one L3VNI) that is stretched between FRR VTEPs with EVPN/VXLAN and contains
// one or more segments (one L2VNI each).
//
//	VPC red ── VRF vrf-red, L3VNI 20010
//	  ├── segment web ── L2VNI 10010, 10.10.10.0/24
//	  └── segment db  ── L2VNI 10011, 10.20.20.0/24
//
// The dataplane is programmed with netlink and the control plane with FRR
// through vtysh. The underlay is IS-IS: every node advertises its loopback into
// IS-IS and the iBGP EVPN sessions run between those loopbacks, so no static
// routes are needed.
//
// A defining property of the model is that the VLAN used for a segment is
// *locally significant*: every node picks its own VLAN ID for the same EVPN
// VNI, exactly like a real fabric where VLANs are node-local and the VNI is the
// fabric-wide identifier.
package vpc

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
)

const (
	// DefaultUDPPort is the IANA-assigned VXLAN destination port.
	DefaultUDPPort = 4789

	// MinVLAN and MaxVLAN bound a usable 802.1Q VLAN ID.
	MinVLAN = 1
	MaxVLAN = 4094

	// MaxVNI is the largest 24 bit VXLAN network identifier.
	MaxVNI = 1<<24 - 1

	// baseVRFTable is the first policy routing table handed out to a tenant
	// VRF. Linux keeps tables 0-999 for the kernel and system use.
	baseVRFTable = 1000

	// maxIfaceName is the kernel's IFNAMSIZ-1 limit for a netdev name.
	maxIfaceName = 15

	// DefaultISISArea is the IS-IS area used when the fabric does not set one.
	DefaultISISArea = "49.0001"

	// ISISInstance is the IS-IS process tag configured on every node.
	ISISInstance = "UNDERLAY"

	// DefaultFRRDefaults is the "frr defaults" profile written to frr.conf.
	DefaultFRRDefaults = "traditional"
)

// DefaultAnycastMAC is used as the distributed anycast gateway MAC when a VPC
// does not set one. It is a locally administered unicast address.
var DefaultAnycastMAC = MAC{0xaa, 0xbb, 0xcc, 0x00, 0x00, 0x01}

// MAC is a 48 bit MAC address that marshals to and from the canonical
// "aa:bb:cc:dd:ee:ff" text form in JSON.
type MAC net.HardwareAddr

// ParseMAC parses a textual MAC address.
func ParseMAC(s string) (MAC, error) {
	hw, err := net.ParseMAC(s)
	if err != nil {
		return nil, fmt.Errorf("parse mac %q: %w", s, err)
	}
	if len(hw) != 6 {
		return nil, fmt.Errorf("parse mac %q: want 48 bit address, got %d bits", s, len(hw)*8)
	}
	return MAC(hw), nil
}

// HardwareAddr returns the MAC as a net.HardwareAddr. The result is a copy.
func (m MAC) HardwareAddr() net.HardwareAddr {
	if len(m) == 0 {
		return nil
	}
	out := make(net.HardwareAddr, len(m))
	copy(out, m)
	return out
}

// IsZero reports whether the MAC is empty or all zeroes.
func (m MAC) IsZero() bool {
	for _, b := range m {
		if b != 0 {
			return false
		}
	}
	return true
}

func (m MAC) String() string { return net.HardwareAddr(m).String() }

// MarshalText implements encoding.TextMarshaler.
func (m MAC) MarshalText() ([]byte, error) { return []byte(m.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (m *MAC) UnmarshalText(b []byte) error {
	if len(b) == 0 {
		*m = nil
		return nil
	}
	parsed, err := ParseMAC(string(b))
	if err != nil {
		return err
	}
	*m = parsed
	return nil
}

// Spec is the complete desired state of a fabric: the underlay nodes and the
// VPCs that run on top of them.
type Spec struct {
	Fabric Fabric `json:"fabric"`
	VPCs   []VPC  `json:"vpcs"`
}

// Fabric is the set of EVPN nodes (VTEPs) and their common settings.
type Fabric struct {
	// ASN is the default BGP ASN used by nodes that do not override it. The
	// EVPN overlay is an iBGP full mesh between the node loopbacks.
	ASN uint32 `json:"asn"`

	// ISISArea is the IS-IS area used for the underlay. It defaults to
	// 49.0001. All nodes must share it to form adjacencies.
	ISISArea string `json:"isis_area,omitempty"`

	// FRRDefaults is the "frr defaults" profile written at the top of the
	// generated frr.conf. It defaults to "traditional".
	FRRDefaults string `json:"frr_defaults,omitempty"`

	Nodes []Node `json:"nodes"`
}

// Node is a single VTEP: a routing "leaf" that terminates VXLAN tunnels.
type Node struct {
	Name string `json:"name"`

	// ASN overrides Fabric.ASN for this node.
	ASN uint32 `json:"asn,omitempty"`

	// Loopback is the VTEP address. IS-IS advertises it and the iBGP sessions
	// are established between loopbacks.
	Loopback netip.Addr `json:"loopback"`

	// RouterID defaults to Loopback.
	RouterID netip.Addr `json:"router_id,omitempty"`

	// LoopbackDev is the loopback netdev name. It defaults to "lo".
	LoopbackDev string `json:"loopback_dev,omitempty"`

	// ISISNET overrides the derived IS-IS NET. It defaults to the fabric area
	// plus the loopback address, for example 49.0001.0a00.0011.0000.00.
	ISISNET string `json:"isis_net,omitempty"`

	// Uplinks are the point to point links towards the other VTEPs.
	Uplinks []Uplink `json:"uplinks,omitempty"`
}

// Uplink is one point to point underlay link.
type Uplink struct {
	// Interface is the local netdev, for example "eth1".
	Interface string `json:"interface"`

	// Address is the local IP address of the link, for example 10.0.0.0/31.
	Address netip.Prefix `json:"address"`

	// PeerNode is the fabric node at the far end. Its loopback becomes the
	// BGP neighbour, which IS-IS makes reachable.
	PeerNode string `json:"peer_node"`
}

// VPC is one tenant network: an IP-VRF identified by an L3VNI that contains one
// or more segments.
type VPC struct {
	// Name is the tenant name. It also names the Linux VRF and therefore must
	// be unique and suitable for an interface name.
	Name string `json:"name"`

	// L3VNI identifies the IP-VRF in EVPN. Every VPC has one: it is what
	// carries routed traffic between VTEPs and between segments.
	L3VNI uint32 `json:"l3vni"`

	// GatewayMAC is the shared anycast gateway MAC. Every node programs the
	// same value so that a host may use either VTEP as its gateway. It
	// defaults to DefaultAnycastMAC and is shared by all segments of the VPC,
	// as required for symmetric IRB.
	GatewayMAC MAC `json:"gateway_mac,omitempty"`

	// AnycastGateway turns the distributed anycast gateway off when set to
	// false. In that mode every node derives its own MAC for each segment and
	// ARP/ND suppression is left disabled, which is the "unique MAC per VTEP"
	// variant from the FRR documentation. The gateway address itself is still
	// the same on every VTEP.
	AnycastGateway *bool `json:"anycast_gateway,omitempty"`

	// NAT translates traffic from this VPC into another VPC.
	NAT []NATRule `json:"nat,omitempty"`

	// Services are the VIPs inside this VPC that are served by nginx on a
	// node, through the XDP DNAT.
	Services []Service `json:"services,omitempty"`

	// UDPPort is the VXLAN destination port. It defaults to DefaultUDPPort.
	UDPPort uint16 `json:"udp_port,omitempty"`

	// VRFTable is the kernel routing table of the tenant VRF. It defaults to
	// 1000 plus the position of the VPC in name-sorted order.
	VRFTable uint32 `json:"vrf_table,omitempty"`

	// ImportVRFs names other VPCs whose routes are leaked into this VPC's
	// VRF (FRR "import vrf"). It is how a shared services VPC is reached from
	// the tenant VPCs, and vice versa. Cycles are allowed and are the normal
	// way to make the leak bidirectional.
	//
	// The imported VPC gets its VRF and L3VNI installed on every node that
	// uses it, even when that node carries none of its segments.
	ImportVRFs []string `json:"import_vrfs,omitempty"`

	// Segments are the L2 domains of the VPC, one L2VNI each.
	Segments []Segment `json:"segments"`

	// ExternalPeers are the BGP sessions towards routers outside the fabric.
	// The VPC's segment subnets are advertised to them.
	ExternalPeers []ExternalPeer `json:"external_peers,omitempty"`
}

// Segment is one L2 domain (MAC-VRF) inside a VPC.
type Segment struct {
	// Name identifies the segment inside its VPC, for example "web".
	Name string `json:"name"`

	// L2VNI identifies the segment in EVPN.
	L2VNI uint32 `json:"l2vni"`

	// Subnet is the tenant IPv4 prefix served by the anycast gateway.
	Subnet netip.Prefix `json:"subnet"`

	// Gateway is the distributed anycast gateway address. It must fall inside
	// Subnet.
	Gateway netip.Addr `json:"gateway"`

	// VLANs maps a node name to the local VLAN ID used on that node. Within a
	// segment every entry must have a distinct VLAN ID, so that the same
	// segment is VLAN 110 on one leaf and VLAN 120 on another.
	VLANs map[string]uint16 `json:"vlans"`

	// Ports maps a node name to the access ports that carry this segment. A
	// tagged sub-interface <port>.<vlan> is created and enslaved to the
	// segment bridge.
	Ports map[string][]string `json:"ports,omitempty"`
}

// ExternalPeer is an eBGP session from one node of the VPC towards a router
// outside the fabric. The remote AS must differ from the node's AS, because
// the session is meant to be an inter-AS one; iBGP towards an external route
// reflector is out of scope.
//
// The external router is not managed by this controller: only the fabric side
// of the session is configured here.
//
// The segment subnets of the VPC are advertised to the peer: they are already
// redistributed into the VPC's IPv4 unicast RIB, so activating the neighbour is
// enough. Because the peer lives in the tenant VRF, only that VPC's routes are
// exported, never another tenant's.
type ExternalPeer struct {
	// Node is the fabric node that holds the session.
	Node string `json:"node"`

	// Interface is the port towards the external router.
	Interface string `json:"interface"`

	// VLAN, when set, creates <interface>.<vlan> and peers over the
	// sub-interface. Zero means the port itself is used.
	VLAN uint16 `json:"vlan,omitempty"`

	// Address is the local address of the peering link and must be unique on
	// the node.
	Address netip.Prefix `json:"address"`

	// Peer is the address of the external router.
	Peer netip.Addr `json:"peer"`

	// RemoteAS is the AS of the external router.
	RemoteAS uint32 `json:"remote_as"`

	// Password enables TCP-MD5 on the session.
	Password string `json:"password,omitempty"`

	// Multihop allows the session to be established over more than one hop
	// (and switches on update-source with Address).
	Multihop uint8 `json:"multihop,omitempty"`
}

// NATRule source-NATs traffic from this VPC into another VPC.
//
// The translated source lives in the target VPC, so the remote side can route
// the replies back to the node that does the translation. The rule is
// programmed with nftables in the node's network namespace.
type NATRule struct {
	// Node is the fabric node that performs the translation.
	Node string `json:"node"`

	// To is the target VPC.
	To string `json:"to"`

	// Source lists the prefixes to translate. It defaults to the segments of
	// this VPC that exist on the node.
	Source []netip.Prefix `json:"source,omitempty"`

	// Destination lists the target prefixes. It defaults to the segments of
	// the target VPC.
	Destination []netip.Prefix `json:"destination,omitempty"`

	// SNAT is the address the source is rewritten to. It must be routable in
	// the target VPC: the controller adds it to the target VRF on this node so
	// that replies come back here. When it is unset the rule masquerades.
	SNAT netip.Addr `json:"snat,omitempty"`
}

// Service is a VIP inside the VPC that is served by nginx on the node.
//
// The XDP programs rewrite TCP traffic to the VIP on the service ports to the
// backend, and rewrite the replies back to the VIP. Ports 80 and 443 are the
// defaults: they are what a web front end usually needs.
type Service struct {
	// Node is the fabric node that runs nginx for this VIP.
	Node string `json:"node"`

	// VIP is the service address inside the VPC. It is made local on the node
	// so that EVPN attracts the traffic there.
	VIP netip.Addr `json:"vip"`

	// Ports maps the service ports to the backend ports. It defaults to
	// 80 -> 8080 and 443 -> 8443.
	Ports []ServicePort `json:"ports,omitempty"`

	// Backend is the address nginx listens on (a veth on the node).
	Backend netip.Addr `json:"backend"`

	// BackendInterface is the veth that carries the traffic to nginx. Its
	// peer is expected to live in the namespace where nginx runs.
	BackendInterface string `json:"backend_interface"`

	// FrontInterface is where the VPC's traffic arrives. It defaults to the
	// VPC's L3VNI device, which is where routed traffic from other VTEPs
	// enters the node.
	FrontInterface string `json:"front_interface,omitempty"`
}

// ServicePort is one port mapping.
type ServicePort struct {
	Port        uint16 `json:"port"`
	BackendPort uint16 `json:"backend_port"`
}

// DefaultServicePorts are the ports a web service is expected to answer on.
var DefaultServicePorts = []ServicePort{
	{Port: 80, BackendPort: 8080},
	{Port: 443, BackendPort: 8443},
}

// Normalize fills in every default value. It is idempotent.
func (s *Spec) Normalize() {
	if s.Fabric.ISISArea == "" {
		s.Fabric.ISISArea = DefaultISISArea
	}
	if s.Fabric.FRRDefaults == "" {
		s.Fabric.FRRDefaults = DefaultFRRDefaults
	}
	for i := range s.Fabric.Nodes {
		n := &s.Fabric.Nodes[i]
		if n.ASN == 0 {
			n.ASN = s.Fabric.ASN
		}
		if !n.RouterID.IsValid() {
			n.RouterID = n.Loopback
		}
		if n.LoopbackDev == "" {
			n.LoopbackDev = "lo"
		}
		if n.ISISNET == "" {
			n.ISISNET = IsisNET(s.Fabric.ISISArea, n.Loopback)
		}
	}

	order := make([]string, 0, len(s.VPCs))
	for _, v := range s.VPCs {
		order = append(order, v.Name)
	}
	sort.Strings(order)
	rank := make(map[string]int, len(order))
	for i, name := range order {
		rank[name] = i
	}

	for i := range s.VPCs {
		v := &s.VPCs[i]
		if v.UDPPort == 0 {
			v.UDPPort = DefaultUDPPort
		}
		if v.GatewayMAC.IsZero() {
			v.GatewayMAC = append(MAC{}, DefaultAnycastMAC...)
		}
		if v.VRFTable == 0 {
			v.VRFTable = uint32(baseVRFTable + rank[v.Name])
		}
		for j := range v.Services {
			if len(v.Services[j].Ports) == 0 {
				v.Services[j].Ports = append([]ServicePort(nil), DefaultServicePorts...)
			}
		}
	}
}

// Clone returns a deep copy of the spec.
func (s *Spec) Clone() *Spec {
	out := &Spec{Fabric: Fabric{
		ASN:      s.Fabric.ASN,
		ISISArea: s.Fabric.ISISArea,
		Nodes:    make([]Node, len(s.Fabric.Nodes)),
	}}
	copy(out.Fabric.Nodes, s.Fabric.Nodes)
	for i := range out.Fabric.Nodes {
		out.Fabric.Nodes[i].Uplinks = append([]Uplink(nil), s.Fabric.Nodes[i].Uplinks...)
	}

	out.VPCs = make([]VPC, len(s.VPCs))
	copy(out.VPCs, s.VPCs)
	for i := range out.VPCs {
		v := &out.VPCs[i]
		v.GatewayMAC = append(MAC(nil), s.VPCs[i].GatewayMAC...)
		v.ImportVRFs = append([]string(nil), s.VPCs[i].ImportVRFs...)
		if s.VPCs[i].AnycastGateway != nil {
			anycast := *s.VPCs[i].AnycastGateway
			v.AnycastGateway = &anycast
		}
		v.NAT = append([]NATRule(nil), s.VPCs[i].NAT...)
		v.Services = append([]Service(nil), s.VPCs[i].Services...)
		for j := range v.Services {
			v.Services[j].Ports = append([]ServicePort(nil), s.VPCs[i].Services[j].Ports...)
		}
		for j := range v.NAT {
			v.NAT[j].Source = append([]netip.Prefix(nil), s.VPCs[i].NAT[j].Source...)
			v.NAT[j].Destination = append([]netip.Prefix(nil), s.VPCs[i].NAT[j].Destination...)
		}
		v.ExternalPeers = append([]ExternalPeer(nil), s.VPCs[i].ExternalPeers...)
		v.Segments = make([]Segment, len(s.VPCs[i].Segments))
		copy(v.Segments, s.VPCs[i].Segments)
		for j := range v.Segments {
			sg := &v.Segments[j]
			src := s.VPCs[i].Segments[j]
			if src.VLANs != nil {
				sg.VLANs = make(map[string]uint16, len(src.VLANs))
				for k, vlan := range src.VLANs {
					sg.VLANs[k] = vlan
				}
			}
			if src.Ports != nil {
				sg.Ports = make(map[string][]string, len(src.Ports))
				for k, ports := range src.Ports {
					sg.Ports[k] = append([]string(nil), ports...)
				}
			}
		}
	}
	return out
}

// IsisNET derives the IS-IS NET from the fabric area and the node loopback, for
// example area 49.0001 and loopback 10.0.0.11 give 49.0001.0a00.0011.0000.00.
func IsisNET(area string, loopback netip.Addr) string {
	if area == "" {
		area = DefaultISISArea
	}
	if !loopback.Is4() {
		return area + ".0000.0000.0000.00"
	}
	b := loopback.As4()
	return fmt.Sprintf("%s.%02x%02x.%02x%02x.0000.00", area, b[0], b[1], b[2], b[3])
}

// Node returns the node with the given name.
func (s *Spec) Node(name string) (*Node, bool) {
	for i := range s.Fabric.Nodes {
		if s.Fabric.Nodes[i].Name == name {
			return &s.Fabric.Nodes[i], true
		}
	}
	return nil, false
}

// NodeNames returns the node names in stable order.
func (s *Spec) NodeNames() []string {
	names := make([]string, 0, len(s.Fabric.Nodes))
	for _, n := range s.Fabric.Nodes {
		names = append(names, n.Name)
	}
	return names
}

// VPCsForNode returns the VPCs that are configured on the given node: the ones
// that place at least one VLAN there, plus every VPC they import (transitively).
//
// An imported VPC needs its VRF and L3VNI on the node even when none of its
// segments are local, otherwise the leaked routes have no VXLAN device to
// resolve against.
func (s *Spec) VPCsForNode(node string) []VPC {
	needed := make(map[string]bool, len(s.VPCs))
	for _, v := range s.VPCs {
		if len(v.SegmentsForNode(node)) > 0 || len(v.ExternalPeersForNode(node)) > 0 || len(v.ServicesForNode(node)) > 0 {
			needed[v.Name] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for _, v := range s.VPCs {
			if !needed[v.Name] {
				continue
			}
			for _, dep := range v.ImportVRFs {
				if !needed[dep] {
					needed[dep] = true
					changed = true
				}
			}
		}
	}

	out := make([]VPC, 0, len(needed))
	for _, v := range s.VPCs {
		if needed[v.Name] {
			out = append(out, v)
		}
	}
	return out
}

// SegmentsForNode returns the segments of the VPC that are present on the node.
func (v VPC) SegmentsForNode(node string) []Segment {
	var out []Segment
	for _, sg := range v.Segments {
		if _, ok := sg.VLANs[node]; ok {
			out = append(out, sg)
		}
	}
	return out
}

// VPC returns the VPC with the given name.
func (s *Spec) VPC(name string) (*VPC, bool) {
	for i := range s.VPCs {
		if s.VPCs[i].Name == name {
			return &s.VPCs[i], true
		}
	}
	return nil, false
}

// AnycastEnabled reports whether the distributed anycast gateway is in use.
func (v VPC) AnycastEnabled() bool {
	return v.AnycastGateway == nil || *v.AnycastGateway
}

// GatewayMACFor returns the MAC of the segment's gateway on a node.
//
// With the anycast gateway every node uses the shared VPC MAC, which is what
// lets a host keep the same neighbour entry when it moves between VTEPs.
// Without it each segment gets its own locally administered MAC per node.
func (v VPC) GatewayMACFor(node, segment string) MAC {
	if v.AnycastEnabled() {
		return v.GatewayMAC
	}
	return derivedMAC(node + "/" + v.Name + "/" + segment)
}

// derivedMAC builds a stable locally administered MAC from a string.
func derivedMAC(seed string) MAC {
	const offset32, prime32 = 2166136261, 16777619
	h := uint32(offset32)
	for i := 0; i < len(seed); i++ {
		h ^= uint32(seed[i])
		h *= prime32
	}
	return MAC{
		0x02, 0x00,
		byte(h >> 24), byte(h >> 16), byte(h >> 8), byte(h),
	}
}

// IsNATTarget reports whether another VPC translates traffic into this one.
// Such a VPC has to answer ARP for the translated address on its segments, so
// that hosts on the segment can reach it even though the node doing the
// translation is elsewhere.
func (s *Spec) IsNATTarget(name string) bool {
	for _, v := range s.VPCs {
		if v.Name == name {
			continue
		}
		for _, r := range v.NAT {
			if r.To == name {
				return true
			}
		}
	}
	return false
}

// ServicesForNode returns the services that the node serves.
func (v VPC) ServicesForNode(node string) []Service {
	var out []Service
	for _, s := range v.Services {
		if s.Node == node {
			out = append(out, s)
		}
	}
	return out
}

// FrontInterfaceFor returns the interface where the VPC's traffic arrives.
func (v VPC) FrontInterfaceFor(s Service) string {
	if s.FrontInterface != "" {
		return s.FrontInterface
	}
	return VXLANName(v.L3VNI)
}

// NATForNode returns the NAT rules that the node applies.
func (v VPC) NATForNode(node string) []NATRule {
	var out []NATRule
	for _, r := range v.NAT {
		if r.Node == node {
			out = append(out, r)
		}
	}
	return out
}

// ExternalPeersForNode returns the external BGP peers that the node holds.
func (v VPC) ExternalPeersForNode(node string) []ExternalPeer {
	var out []ExternalPeer
	for _, ep := range v.ExternalPeers {
		if ep.Node == node {
			out = append(out, ep)
		}
	}
	return out
}

// Segment returns the named segment.
func (v VPC) Segment(name string) (*Segment, bool) {
	for i := range v.Segments {
		if v.Segments[i].Name == name {
			return &v.Segments[i], true
		}
	}
	return nil, false
}

// VRF returns the VRF device name of the VPC.
func (v VPC) VRF() string { return VRFName(v.Name) }

// VLANFor returns the local VLAN that the node uses for the segment.
func (sg Segment) VLANFor(node string) (uint16, bool) {
	vlan, ok := sg.VLANs[node]
	return vlan, ok
}

// Validate checks the spec for errors that would otherwise produce a broken
// or ambiguous dataplane. All problems are reported together.
func (s *Spec) Validate() error {
	var errs []error

	if s.Fabric.ASN == 0 && len(s.Fabric.Nodes) > 0 {
		errs = append(errs, errors.New("fabric.asn must be set"))
	}
	if len(s.Fabric.Nodes) == 0 {
		errs = append(errs, errors.New("fabric.nodes must not be empty"))
	}
	if len(s.VPCs) == 0 {
		errs = append(errs, errors.New("vpcs must not be empty"))
	}
	if s.Fabric.ISISArea == "" {
		errs = append(errs, errors.New("fabric.isis_area must not be empty"))
	}

	errs = append(errs, s.validateNodes()...)
	errs = append(errs, s.validateVPCs()...)

	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("invalid spec:\n%w", errors.Join(errs...))
}

func (s *Spec) validateNodes() []error {
	var errs []error

	byName := make(map[string]bool, len(s.Fabric.Nodes))
	loopbacks := make(map[netip.Addr]string, len(s.Fabric.Nodes))
	nets := make(map[string]string, len(s.Fabric.Nodes))
	vrfNames := make(map[string]string, len(s.VPCs))

	for i, n := range s.Fabric.Nodes {
		where := fmt.Sprintf("fabric.nodes[%d]", i)
		if n.Name == "" {
			errs = append(errs, fmt.Errorf("%s: name must not be empty", where))
			continue
		}
		if byName[n.Name] {
			errs = append(errs, fmt.Errorf("%s: duplicate node name %q", where, n.Name))
		}
		byName[n.Name] = true

		if !n.Loopback.IsValid() {
			errs = append(errs, fmt.Errorf("node %q: loopback must be set", n.Name))
		} else {
			if !n.Loopback.Is4() {
				errs = append(errs, fmt.Errorf("node %q: loopback %s must be IPv4", n.Name, n.Loopback))
			}
			if prev, dup := loopbacks[n.Loopback]; dup {
				errs = append(errs, fmt.Errorf("node %q: loopback %s already used by %q", n.Name, n.Loopback, prev))
			}
			loopbacks[n.Loopback] = n.Name
		}

		if n.ASN == 0 {
			errs = append(errs, fmt.Errorf("node %q: asn must be set", n.Name))
		}
		if n.LoopbackDev != "" && len(n.LoopbackDev) > maxIfaceName {
			errs = append(errs, fmt.Errorf("node %q: loopback_dev %q is longer than %d bytes", n.Name, n.LoopbackDev, maxIfaceName))
		}
		if n.ISISNET != "" {
			if prev, dup := nets[n.ISISNET]; dup {
				errs = append(errs, fmt.Errorf("node %q: isis_net %q already used by %q", n.Name, n.ISISNET, prev))
			}
			nets[n.ISISNET] = n.Name
		}

		interfaces := make(map[string]bool, len(n.Uplinks))
		for j, up := range n.Uplinks {
			uw := fmt.Sprintf("node %q uplinks[%d]", n.Name, j)
			if up.Interface == "" {
				errs = append(errs, fmt.Errorf("%s: interface must be set", uw))
			} else if len(up.Interface) > maxIfaceName {
				errs = append(errs, fmt.Errorf("%s: interface %q is longer than %d bytes", uw, up.Interface, maxIfaceName))
			} else if interfaces[up.Interface] {
				errs = append(errs, fmt.Errorf("%s: duplicate interface %q", uw, up.Interface))
			}
			interfaces[up.Interface] = true

			if !up.Address.IsValid() {
				errs = append(errs, fmt.Errorf("%s: address must be set", uw))
			} else if !up.Address.Addr().Is4() {
				errs = append(errs, fmt.Errorf("%s: address %s must be IPv4", uw, up.Address))
			}

			if up.PeerNode == "" {
				errs = append(errs, fmt.Errorf("%s: peer_node must be set", uw))
			} else if up.PeerNode == n.Name {
				errs = append(errs, fmt.Errorf("%s: peer_node must not be the node itself", uw))
			} else if !s.hasNodeName(up.PeerNode) {
				errs = append(errs, fmt.Errorf("%s: peer_node %q is not a fabric node", uw, up.PeerNode))
			}
		}
	}

	// VRF names must be unique after the sanitising performed by VRFName.
	for _, v := range s.VPCs {
		name := v.VRF()
		if name == "" {
			errs = append(errs, fmt.Errorf("vpc %q: name does not yield a usable VRF name", v.Name))
			continue
		}
		if prev, dup := vrfNames[name]; dup {
			errs = append(errs, fmt.Errorf("vpc %q: VRF name %q collides with vpc %q", v.Name, name, prev))
		}
		vrfNames[name] = v.Name
	}

	return errs
}

func (s *Spec) validateVPCs() []error {
	var errs []error

	names := make(map[string]bool, len(s.VPCs))
	vnis := make(map[uint32]string, 2*len(s.VPCs))
	// vlanByNode tracks the VLANs in use per node so that two segments cannot
	// silently share a broadcast domain on one node.
	vlanByNode := make(map[string]map[uint16]string)

	for i, v := range s.VPCs {
		where := fmt.Sprintf("vpcs[%d]", i)
		if v.Name == "" {
			errs = append(errs, fmt.Errorf("%s: name must not be empty", where))
			continue
		}
		where = fmt.Sprintf("vpc %q", v.Name)
		if names[v.Name] {
			errs = append(errs, fmt.Errorf("%s: duplicate name", where))
		}
		names[v.Name] = true

		if v.L3VNI == 0 || v.L3VNI > MaxVNI {
			errs = append(errs, fmt.Errorf("%s: l3vni %d out of range 1..%d (a VPC always has an IP-VRF)", where, v.L3VNI, MaxVNI))
		} else if prev, dup := vnis[v.L3VNI]; dup {
			errs = append(errs, fmt.Errorf("%s: l3vni %d already used by %q", where, v.L3VNI, prev))
		} else {
			vnis[v.L3VNI] = where
		}

		if !v.GatewayMAC.IsZero() && len(v.GatewayMAC) != 6 {
			errs = append(errs, fmt.Errorf("%s: gateway_mac must be a 48 bit address", where))
		}

		errs = append(errs, s.validateExternalPeers(v)...)
		errs = append(errs, s.validateNAT(v)...)
		errs = append(errs, s.validateServices(v)...)

		errs = append(errs, s.validateExternalPeers(v)...)
		errs = append(errs, s.validateNAT(v)...)
		errs = append(errs, s.validateServices(v)...)

		for _, dep := range v.ImportVRFs {
			if dep == v.Name {
				errs = append(errs, fmt.Errorf("%s: import_vrfs must not reference itself", where))
				continue
			}
			if !s.hasVPCName(dep) {
				errs = append(errs, fmt.Errorf("%s: import_vrfs references unknown VPC %q", where, dep))
			}
		}

		if len(v.Segments) == 0 {
			errs = append(errs, fmt.Errorf("%s: segments must not be empty", where))
		}
		segNames := make(map[string]bool, len(v.Segments))

		for j, sg := range v.Segments {
			sw := fmt.Sprintf("%s segments[%d]", where, j)
			if sg.Name == "" {
				errs = append(errs, fmt.Errorf("%s: name must not be empty", sw))
				continue
			}
			sw = fmt.Sprintf("vpc %q segment %q", v.Name, sg.Name)
			if segNames[sg.Name] {
				errs = append(errs, fmt.Errorf("%s: duplicate segment name", sw))
			}
			segNames[sg.Name] = true

			if sg.L2VNI == 0 || sg.L2VNI > MaxVNI {
				errs = append(errs, fmt.Errorf("%s: l2vni %d out of range 1..%d", sw, sg.L2VNI, MaxVNI))
			} else if prev, dup := vnis[sg.L2VNI]; dup {
				errs = append(errs, fmt.Errorf("%s: l2vni %d already used by %q", sw, sg.L2VNI, prev))
			} else {
				vnis[sg.L2VNI] = sw
			}

			if !sg.Subnet.IsValid() {
				errs = append(errs, fmt.Errorf("%s: subnet must be set", sw))
			} else if !sg.Subnet.Addr().Is4() {
				errs = append(errs, fmt.Errorf("%s: subnet %s must be IPv4", sw, sg.Subnet))
			} else if sg.Subnet != sg.Subnet.Masked() {
				errs = append(errs, fmt.Errorf("%s: subnet %s has host bits set", sw, sg.Subnet))
			}

			if !sg.Gateway.IsValid() {
				errs = append(errs, fmt.Errorf("%s: gateway must be set", sw))
			} else if sg.Subnet.IsValid() && !sg.Subnet.Contains(sg.Gateway) {
				errs = append(errs, fmt.Errorf("%s: gateway %s is outside subnet %s", sw, sg.Gateway, sg.Subnet))
			}

			if len(sg.VLANs) == 0 {
				errs = append(errs, fmt.Errorf("%s: vlans must not be empty", sw))
			}
			seen := make(map[uint16]string, len(sg.VLANs))
			for node, vlan := range sg.VLANs {
				if !s.hasNodeName(node) {
					errs = append(errs, fmt.Errorf("%s: vlans references unknown node %q", sw, node))
					continue
				}
				if vlan < MinVLAN || vlan > MaxVLAN {
					errs = append(errs, fmt.Errorf("%s: node %q vlan %d out of range %d..%d", sw, node, vlan, MinVLAN, MaxVLAN))
					continue
				}
				if prev, dup := seen[vlan]; dup {
					errs = append(errs, fmt.Errorf("%s: nodes %q and %q share vlan %d; every node must use a different VLAN", sw, prev, node, vlan))
				}
				seen[vlan] = node

				if vlanByNode[node] == nil {
					vlanByNode[node] = make(map[uint16]string)
				}
				if prev, dup := vlanByNode[node][vlan]; dup {
					errs = append(errs, fmt.Errorf("%s: node %q already uses vlan %d for %q", sw, node, vlan, prev))
				} else {
					vlanByNode[node][vlan] = sw
				}
			}

			for node, ports := range sg.Ports {
				if !s.hasNodeName(node) {
					errs = append(errs, fmt.Errorf("%s: ports references unknown node %q", sw, node))
				}
				if _, ok := sg.VLANs[node]; !ok {
					errs = append(errs, fmt.Errorf("%s: node %q has ports but no vlan", sw, node))
				}
				for _, p := range ports {
					if p == "" {
						errs = append(errs, fmt.Errorf("%s: node %q has an empty port name", sw, node))
						continue
					}
					if len(vlanIfaceName(p, MaxVLAN)) > maxIfaceName {
						errs = append(errs, fmt.Errorf("%s: node %q port %q yields an interface name longer than %d bytes", sw, node, p, maxIfaceName))
					}
				}
			}
		}
	}

	return errs
}

// validateServices checks the VIPs served by XDP on the nodes.
func (s *Spec) validateServices(v VPC) []error {
	var errs []error
	where := fmt.Sprintf("vpc %q", v.Name)
	seen := make(map[string]bool, len(v.Services))
	for i, svc := range v.Services {
		sw := fmt.Sprintf("%s services[%d]", where, i)
		if !s.hasNodeName(svc.Node) {
			errs = append(errs, fmt.Errorf("%s: unknown node %q", sw, svc.Node))
			continue
		}
		sw = fmt.Sprintf("%s services[%d] (node %q)", where, i, svc.Node)
		if !svc.VIP.IsValid() || !svc.VIP.Is4() {
			errs = append(errs, fmt.Errorf("%s: vip must be an IPv4 address", sw))
		}
		if !svc.Backend.IsValid() || !svc.Backend.Is4() {
			errs = append(errs, fmt.Errorf("%s: backend must be an IPv4 address", sw))
		}
		if svc.BackendInterface == "" {
			errs = append(errs, fmt.Errorf("%s: backend_interface must be set", sw))
		} else if len(svc.BackendInterface) > maxIfaceName {
			errs = append(errs, fmt.Errorf("%s: backend_interface %q is longer than %d bytes", sw, svc.BackendInterface, maxIfaceName))
		}
		if svc.FrontInterface != "" && len(svc.FrontInterface) > maxIfaceName {
			errs = append(errs, fmt.Errorf("%s: front_interface %q is longer than %d bytes", sw, svc.FrontInterface, maxIfaceName))
		}
		if len(svc.Ports) == 0 {
			errs = append(errs, fmt.Errorf("%s: ports must not be empty", sw))
		}
		for _, p := range svc.Ports {
			if p.Port == 0 {
				errs = append(errs, fmt.Errorf("%s: port must not be zero", sw))
			}
			if p.BackendPort == 0 {
				errs = append(errs, fmt.Errorf("%s: backend_port must not be zero", sw))
			}
			key := fmt.Sprintf("%s:%d", svc.VIP, p.Port)
			if seen[key] {
				errs = append(errs, fmt.Errorf("%s: vip %s port %d is already served", sw, svc.VIP, p.Port))
			}
			seen[key] = true
		}
	}
	return errs
}

// validateNAT checks the cross VPC NAT rules.
func (s *Spec) validateNAT(v VPC) []error {
	var errs []error
	where := fmt.Sprintf("vpc %q", v.Name)
	for i, r := range v.NAT {
		nw := fmt.Sprintf("%s nat[%d]", where, i)
		if !s.hasNodeName(r.Node) {
			errs = append(errs, fmt.Errorf("%s: unknown node %q", nw, r.Node))
			continue
		}
		nw = fmt.Sprintf("%s nat[%d] (node %q)", where, i, r.Node)
		if r.To == "" {
			errs = append(errs, fmt.Errorf("%s: to must be set", nw))
		} else if r.To == v.Name {
			errs = append(errs, fmt.Errorf("%s: a VPC cannot NAT into itself", nw))
		} else if !s.hasVPCName(r.To) {
			errs = append(errs, fmt.Errorf("%s: unknown target vpc %q", nw, r.To))
		}
		for _, p := range r.Source {
			if !p.IsValid() || !p.Addr().Is4() {
				errs = append(errs, fmt.Errorf("%s: source %s must be an IPv4 prefix", nw, p))
			}
		}
		for _, p := range r.Destination {
			if !p.IsValid() || !p.Addr().Is4() {
				errs = append(errs, fmt.Errorf("%s: destination %s must be an IPv4 prefix", nw, p))
			}
		}
		if r.SNAT.IsValid() && !r.SNAT.Is4() {
			errs = append(errs, fmt.Errorf("%s: snat %s must be IPv4", nw, r.SNAT))
		}
	}
	return errs
}

// validateExternalPeers checks the BGP sessions towards routers outside the
// fabric.
func (s *Spec) validateExternalPeers(v VPC) []error {
	var errs []error
	where := fmt.Sprintf("vpc %q", v.Name)

	seen := make(map[string]bool, len(v.ExternalPeers))
	for i, ep := range v.ExternalPeers {
		ew := fmt.Sprintf("%s external_peers[%d]", where, i)
		if !s.hasNodeName(ep.Node) {
			errs = append(errs, fmt.Errorf("%s: unknown node %q", ew, ep.Node))
			continue
		}
		ew = fmt.Sprintf("%s external_peers[%d] (node %q)", where, i, ep.Node)

		if ep.Interface == "" {
			errs = append(errs, fmt.Errorf("%s: interface must be set", ew))
		} else if len(ep.Interface) > maxIfaceName {
			errs = append(errs, fmt.Errorf("%s: interface %q is longer than %d bytes", ew, ep.Interface, maxIfaceName))
		}
		if ep.VLAN != 0 && (ep.VLAN < MinVLAN || ep.VLAN > MaxVLAN) {
			errs = append(errs, fmt.Errorf("%s: vlan %d out of range %d..%d", ew, ep.VLAN, MinVLAN, MaxVLAN))
		}
		if ep.VLAN != 0 && len(vlanIfaceName(ep.Interface, ep.VLAN)) > maxIfaceName {
			errs = append(errs, fmt.Errorf("%s: interface %q with vlan %d is longer than %d bytes", ew, ep.Interface, ep.VLAN, maxIfaceName))
		}

		if !ep.Address.IsValid() {
			errs = append(errs, fmt.Errorf("%s: address must be set", ew))
		} else if !ep.Address.Addr().Is4() {
			errs = append(errs, fmt.Errorf("%s: address %s must be IPv4", ew, ep.Address))
		}
		if !ep.Peer.IsValid() {
			errs = append(errs, fmt.Errorf("%s: peer must be set", ew))
		} else if ep.Address.IsValid() && !ep.Address.Contains(ep.Peer) {
			errs = append(errs, fmt.Errorf("%s: peer %s is outside the peering subnet %s", ew, ep.Peer, ep.Address))
		}
		if ep.RemoteAS == 0 {
			errs = append(errs, fmt.Errorf("%s: remote_as must be set", ew))
		} else if n, ok := s.Node(ep.Node); ok {
			asn := n.ASN
			if asn == 0 {
				asn = s.Fabric.ASN
			}
			if ep.RemoteAS == asn {
				errs = append(errs, fmt.Errorf("%s: remote_as %d equals the node ASN; this feature only configures eBGP peers", ew, ep.RemoteAS))
			}
		}
		if ep.Multihop > 255 {
			errs = append(errs, fmt.Errorf("%s: multihop must be at most 255", ew))
		}

		if ep.Peer.IsValid() {
			if seen[ep.Peer.String()] {
				errs = append(errs, fmt.Errorf("%s: peer %s is already configured on this node", ew, ep.Peer))
			}
			seen[ep.Peer.String()] = true
		}
	}
	return errs
}

func (s *Spec) hasVPCName(name string) bool {
	for _, v := range s.VPCs {
		if v.Name == name {
			return true
		}
	}
	return false
}

func (s *Spec) hasNodeName(name string) bool {
	_, ok := s.Node(name)
	return ok
}

// sortedVLANs returns the node/VLAN pairs in node-name order, for deterministic
// plans and rendered configuration.
func (sg Segment) sortedVLANs() []nodeVLAN {
	out := make([]nodeVLAN, 0, len(sg.VLANs))
	for node, vlan := range sg.VLANs {
		out = append(out, nodeVLAN{Node: node, VLAN: vlan})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Node < out[j].Node })
	return out
}

type nodeVLAN struct {
	Node string
	VLAN uint16
}

// String renders the segment as a one line summary.
func (sg Segment) String() string {
	parts := make([]string, 0, len(sg.VLANs))
	for _, nv := range sg.sortedVLANs() {
		parts = append(parts, fmt.Sprintf("%s=%d", nv.Node, nv.VLAN))
	}
	return fmt.Sprintf("%s l2vni=%d %s [%s]", sg.Name, sg.L2VNI, sg.Subnet, strings.Join(parts, " "))
}

// String renders the VPC as a one line summary.
func (v VPC) String() string {
	names := make([]string, 0, len(v.Segments))
	for _, sg := range v.Segments {
		names = append(names, sg.Name)
	}
	return fmt.Sprintf("%s l3vni=%d vrf=%s segments=[%s]", v.Name, v.L3VNI, v.VRF(), strings.Join(names, ","))
}
