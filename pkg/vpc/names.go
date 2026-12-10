package vpc

import (
	"strconv"
	"strings"
)

// The kernel limits a netdev name to IFNAMSIZ-1 = 15 bytes, so every name
// derived here is built from a short prefix plus digits. The names are
// deterministic, which makes the reconciler idempotent and the dry-run output
// stable.

// VRFName returns the VRF device name (also used as the FRR VRF name) for a
// VPC. For example "red" becomes "vrf-red".
func VRFName(vpcName string) string {
	slug := slugify(vpcName)
	if slug == "" {
		return ""
	}
	const prefix = "vrf-"
	if room := maxIfaceName - len(prefix); len(slug) > room {
		slug = strings.Trim(slug[:room], "-")
	}
	if slug == "" {
		return ""
	}
	return prefix + slug
}

// L2BridgeName returns the bridge that carries a segment's L2 domain. The same
// bridge also acts as the SVI and holds the segment's anycast gateway address.
func L2BridgeName(l2vni uint32) string { return "br" + strconv.FormatUint(uint64(l2vni), 10) }

// L3BridgeName returns the bridge that carries the VPC's L3VNI. It only ever has
// the VXLAN device as a member and belongs to the tenant VRF.
func L3BridgeName(l3vni uint32) string { return "br" + strconv.FormatUint(uint64(l3vni), 10) }

// VXLANName returns the VXLAN device name for a VNI.
func VXLANName(vni uint32) string { return "vx" + strconv.FormatUint(uint64(vni), 10) }

// AccessInterfaceName returns the tagged sub-interface that carries a segment
// VLAN on an access port, for example "eth1.110".
func AccessInterfaceName(port string, vlan uint16) string { return vlanIfaceName(port, vlan) }

func vlanIfaceName(port string, vlan uint16) string {
	return port + "." + strconv.FormatUint(uint64(vlan), 10)
}

// slugify lowercases s and keeps only [a-z0-9-], collapsing runs of other
// characters into a single dash.
func slugify(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == '_' || r == '.' || r == ' ':
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	// A netdev name may not be "." or ".." nor start with "-".
	if out == "" || out == "." || out == ".." {
		return ""
	}
	return out
}
