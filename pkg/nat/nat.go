// Package nat programs cross-VPC source NAT with nftables.
//
// A controller that moves traffic between two VPCs needs to hide the source
// prefix of the first one behind an address of the second one, otherwise the
// remote side has no route back. The rules are installed with nftables in the
// node's network namespace:
//
//	table inet vpc_nat {
//	  chain postrouting {
//	    type nat hook postrouting priority srcnat; policy accept;
//	    ip saddr 10.10.10.0/24 ip daddr 203.0.113.0/24 snat to 203.0.113.100
//	  }
//	}
//
// The table is owned by this package: every Apply replaces it, so a change in
// the spec converges without leaving stale rules behind.
package nat

import (
	"context"
	"fmt"
	"net"
	"net/netip"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// TableName is the nftables table that holds every rule managed here.
const TableName = "vpc_nat"

const chainName = "postrouting"

// offsets of the IPv4 addresses in the network header.
const (
	offsetSrc = 12
	offsetDst = 16
)

// Rule is one source NAT rule: traffic from Source to Destination leaves with
// its source address rewritten to SNAT.
type Rule struct {
	// Source matches the IPv4 source prefix. Zero means any source.
	Source netip.Prefix
	// Destination matches the IPv4 destination prefix. Zero means any
	// destination.
	Destination netip.Prefix
	// SNAT is the address the source is rewritten to. Zero means masquerade.
	SNAT netip.Addr
}

// Apply installs exactly these rules. An empty list removes the table.
func Apply(ctx context.Context, rules []Rule) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open nftables: %w", err)
	}
	defer func() { _ = conn.CloseLasting() }()

	if err := deleteTable(conn); err != nil {
		return err
	}
	if len(rules) == 0 {
		return nil
	}

	table := conn.AddTable(&nftables.Table{
		Family: nftables.TableFamilyINet,
		Name:   TableName,
	})
	chain := conn.AddChain(&nftables.Chain{
		Name:     chainName,
		Table:    table,
		Type:     nftables.ChainTypeNAT,
		Hooknum:  nftables.ChainHookPostrouting,
		Priority: nftables.ChainPriorityNATSource,
	})
	for _, r := range rules {
		es, err := expressions(r)
		if err != nil {
			return err
		}
		conn.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: es})
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("install nftables rules: %w", err)
	}
	return nil
}

// Flush removes every rule managed by this package.
func Flush(ctx context.Context) error { return Apply(ctx, nil) }

func deleteTable(conn *nftables.Conn) error {
	tables, err := conn.ListTablesOfFamily(nftables.TableFamilyINet)
	if err != nil {
		return fmt.Errorf("list nftables tables: %w", err)
	}
	for _, t := range tables {
		if t.Name != TableName {
			continue
		}
		conn.DelTable(t)
		if err := conn.Flush(); err != nil {
			return fmt.Errorf("remove nftables table: %w", err)
		}
		return nil
	}
	return nil
}

func expressions(r Rule) ([]expr.Any, error) {
	var es []expr.Any

	if r.Source.IsValid() {
		es = append(es, matchPrefix(offsetSrc, r.Source)...)
	}
	if r.Destination.IsValid() {
		es = append(es, matchPrefix(offsetDst, r.Destination)...)
	}

	if r.SNAT.IsValid() {
		addr := r.SNAT.As4()
		es = append(es,
			&expr.Immediate{Register: 1, Data: addr[:]},
			&expr.NAT{
				Type:       expr.NATTypeSourceNAT,
				Family:     unix.NFPROTO_IPV4,
				RegAddrMin: 1,
				Specified:  true,
			},
		)
		return es, nil
	}

	es = append(es, &expr.Masq{})
	return es, nil
}

// matchPrefix builds the expressions that load the IPv4 address at offset and
// compare it with the masked prefix.
func matchPrefix(offset uint32, p netip.Prefix) []expr.Any {
	if !p.IsValid() || !p.Addr().Is4() {
		return nil
	}
	b := p.Masked().Addr().As4()
	es := []expr.Any{
		&expr.Payload{
			DestRegister: 1,
			Base:         expr.PayloadBaseNetworkHeader,
			Offset:       offset,
			Len:          4,
		},
	}
	if p.Bits() < 32 {
		es = append(es, &expr.Bitwise{
			SourceRegister: 1,
			DestRegister:   1,
			Len:            4,
			Mask:           net.CIDRMask(p.Bits(), 32),
			Xor:            []byte{0, 0, 0, 0},
		})
	}
	return append(es, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: b[:]})
}
