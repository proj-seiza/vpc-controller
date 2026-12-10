package nat

import (
	"bytes"
	"context"
	"net/netip"
	"os"
	"runtime"
	"testing"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netns"
)

func mustPrefix(t *testing.T, s string) netip.Prefix {
	t.Helper()
	p, err := netip.ParsePrefix(s)
	if err != nil {
		t.Fatalf("parse prefix %q: %v", s, err)
	}
	return p
}

func mustAddr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatalf("parse addr %q: %v", s, err)
	}
	return a
}

func TestExpressionsSourceAndDestination(t *testing.T) {
	es, err := expressions(Rule{
		Source:      mustPrefix(t, "10.10.10.0/24"),
		Destination: mustPrefix(t, "203.0.113.0/24"),
		SNAT:        mustAddr(t, "203.0.113.100"),
	})
	if err != nil {
		t.Fatalf("expressions: %v", err)
	}

	var payloads, bitwise, cmps int
	var nat *expr.NAT
	var immediate *expr.Immediate
	for _, e := range es {
		switch v := e.(type) {
		case *expr.Payload:
			payloads++
			if v.Len != 4 || v.Base != expr.PayloadBaseNetworkHeader {
				t.Errorf("unexpected payload: %+v", v)
			}
		case *expr.Bitwise:
			bitwise++
			if len(v.Mask) != 4 {
				t.Errorf("unexpected mask length: %d", len(v.Mask))
			}
		case *expr.Cmp:
			cmps++
			if len(v.Data) != 4 {
				t.Errorf("unexpected compare length: %d", len(v.Data))
			}
		case *expr.NAT:
			nat = v
		case *expr.Immediate:
			immediate = v
		}
	}
	if payloads != 2 || bitwise != 2 || cmps != 2 {
		t.Errorf("payloads=%d bitwise=%d cmps=%d, want 2/2/2", payloads, bitwise, cmps)
	}
	if immediate == nil || !bytes.Equal(immediate.Data, []byte{203, 0, 113, 100}) {
		t.Errorf("the SNAT address is not loaded into a register: %+v", immediate)
	}
	if nat == nil || nat.Type != expr.NATTypeSourceNAT || !nat.Specified || nat.RegAddrMin != 1 {
		t.Errorf("unexpected NAT expression: %+v", nat)
	}
}

func TestExpressionsHostPrefixSkipsBitwise(t *testing.T) {
	es, err := expressions(Rule{Source: mustPrefix(t, "10.10.10.1/32"), SNAT: mustAddr(t, "203.0.113.100")})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if _, ok := e.(*expr.Bitwise); ok {
			t.Errorf("a /32 prefix does not need a mask")
		}
	}
}

func TestExpressionsMasquerade(t *testing.T) {
	es, err := expressions(Rule{Source: mustPrefix(t, "10.10.10.0/24")})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range es {
		if _, ok := e.(*expr.Masq); ok {
			found = true
		}
	}
	if !found {
		t.Errorf("an empty SNAT address must produce a masquerade rule")
	}
}

// TestApplyInNetns installs the rules in a private network namespace, so a
// normal `go test` never touches the host firewall.
func TestApplyInNetns(t *testing.T) {
	if os.Getenv("VPC_NETLINK_TESTS") == "" {
		t.Skip("set VPC_NETLINK_TESTS=1 to run the privileged nftables tests")
	}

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

	ctx := context.Background()
	rules := []Rule{
		{Source: mustPrefix(t, "10.10.10.0/24"), Destination: mustPrefix(t, "203.0.113.0/24"), SNAT: mustAddr(t, "203.0.113.100")},
		{Source: mustPrefix(t, "10.20.20.0/24"), Destination: mustPrefix(t, "203.0.113.0/24"), SNAT: mustAddr(t, "203.0.113.100")},
	}
	if err := Apply(ctx, rules); err != nil {
		t.Fatalf("apply: %v", err)
	}
	assertTable(t, true)

	// Re-applying converges instead of failing on the existing table.
	if err := Apply(ctx, rules); err != nil {
		t.Fatalf("re-apply: %v", err)
	}
	assertTable(t, true)

	if err := Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	assertTable(t, false)
}

func assertTable(t *testing.T, want bool) {
	t.Helper()
	conn, err := nftables.New()
	if err != nil {
		t.Fatalf("open nftables: %v", err)
	}
	defer func() { _ = conn.CloseLasting() }()

	tables, err := conn.ListTablesOfFamily(nftables.TableFamilyINet)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	found := false
	for _, table := range tables {
		if table.Name == TableName {
			found = true
		}
	}
	if found != want {
		t.Fatalf("table %q present = %t, want %t", TableName, found, want)
	}
}
