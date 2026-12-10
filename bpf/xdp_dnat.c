// SPDX-License-Identifier: GPL-2.0
//
// XDP DNAT for VPC service VIPs.
//
// Two programs share one set of maps:
//
//   xdp_dnat     attached to the front interface (the VPC's VNI device). For
//                TCP traffic to a VIP on port 80/443 it rewrites the
//                destination to the backend that serves it and records the
//                translation.
//
//   xdp_rev_dnat attached to the backend interface (the veth towards the
//                service). It sees the replies leaving the backend and
//                rewrites the source back to the VIP, so the client's
//                connection stays consistent.
//
// Both run in generic (SKB) mode, which is what makes them work on virtual
// devices such as vxlan and veth.

#include <linux/bpf.h>
#include <linux/if_ether.h>
#include <linux/in.h>
#include <linux/ip.h>
#include <linux/tcp.h>
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_endian.h>

// Translation table: VIP/port -> backend/port.
struct vip_key {
	__u32 vip;   // network byte order
	__u16 port;  // network byte order
	__u16 pad;
};

struct vip_val {
	__u32 backend;
	__u16 port;
	__u16 pad;
};

// Connection table. The same key serves both directions: the forward path
// stores (client, backend) and the reverse path looks the same tuple up with
// the packet's addresses swapped.
struct ct_key {
	__u32 client;
	__u16 client_port;
	__u16 pad0;
	__u32 backend;
	__u16 backend_port;
	__u16 pad1;
};

struct ct_val {
	__u32 vip;
	__u16 vip_port;
	__u16 pad0;
	__u32 pad1;
};

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 4096);
	__type(key, struct vip_key);
	__type(value, struct vip_val);
} vip_map SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 65536);
	__type(key, struct ct_key);
	__type(value, struct ct_val);
} ct_map SEC(".maps");

// Counters: 0 = seen, 1 = translated, 2 = reverse translated, 3 = parse error.
struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, 4);
	__type(key, __u32);
	__type(value, __u64);
} stats SEC(".maps");

static __always_inline void count(__u32 idx)
{
	__u64 *value = bpf_map_lookup_elem(&stats, &idx);
	if (value)
		__sync_fetch_and_add(value, 1);
}

// 16 bit one's complement arithmetic, exactly as the kernel does it: the
// end-around carry has to be folded at every step, otherwise the result is off
// by one whenever a carry happens.
static __always_inline __u32 csum_add(__u32 a, __u32 b)
{
	__u32 r = a + b;
	return r + (r < b);
}

static __always_inline __u32 csum_sub(__u32 a, __u32 b)
{
	return csum_add(a, ~b);
}

static __always_inline __u16 csum_fold32(__u32 csum)
{
	csum = (csum & 0xffff) + (csum >> 16);
	csum = (csum & 0xffff) + (csum >> 16);
	return (__u16)~csum;
}

static __always_inline void csum_replace4(__u16 *sum, __u32 from, __u32 to)
{
	__u32 tmp = csum_sub(~(__u32)(*sum), from);
	*sum = csum_fold32(csum_add(tmp, to));
}

static __always_inline void csum_replace2(__u16 *sum, __u16 from, __u16 to)
{
	__u32 tmp = csum_sub(~(__u32)(*sum), (__u32)from);
	*sum = csum_fold32(csum_add(tmp, (__u32)to));
}

// NOTE: the reverse path adjusts the checksum incrementally, so the reply must
// arrive with a complete TCP checksum. A veth that offloads TX checksums hands
// the packet over with a "partial" checksum, which would be adjusted into a
// wrong value; the backend interface has to have TX checksum offload disabled
// (ethtool -K <backend peer> tx off).

struct headers {
	struct ethhdr *eth;
	struct iphdr *ip;
	struct tcphdr *tcp;
};

// parse returns 0 when the packet is a plain IPv4/TCP frame without options
// and VLAN tags, and -1 otherwise.
static __always_inline int parse(struct xdp_md *ctx, struct headers *h)
{
	void *data = (void *)(long)ctx->data;
	void *data_end = (void *)(long)ctx->data_end;

	h->eth = data;
	if ((void *)(h->eth + 1) > data_end)
		return -1;
	if (h->eth->h_proto != bpf_htons(ETH_P_IP))
		return -1;

	h->ip = (void *)(h->eth + 1);
	if ((void *)(h->ip + 1) > data_end)
		return -1;
	if (h->ip->version != 4 || h->ip->ihl != 5 || h->ip->protocol != IPPROTO_TCP)
		return -1;

	h->tcp = (void *)(h->ip + 1);
	if ((void *)(h->tcp + 1) > data_end)
		return -1;
	return 0;
}

SEC("xdp")
int xdp_dnat(struct xdp_md *ctx)
{
	struct headers h;
	if (parse(ctx, &h))
		return XDP_PASS;

	count(0);

	struct vip_key key = {
		.vip = h.ip->daddr,
		.port = h.tcp->dest,
	};
	struct vip_val *val = bpf_map_lookup_elem(&vip_map, &key);
	if (!val)
		return XDP_PASS;

	struct ct_key ct = {0};
	ct.client = h.ip->saddr;
	ct.client_port = h.tcp->source;
	ct.backend = val->backend;
	ct.backend_port = val->port;

	struct ct_val entry = {0};
	entry.vip = h.ip->daddr;
	entry.vip_port = h.tcp->dest;
	bpf_map_update_elem(&ct_map, &ct, &entry, BPF_ANY);

	// Rewrite the destination and keep both checksums valid.
	csum_replace4(&h.tcp->check, h.ip->daddr, val->backend);
	csum_replace2(&h.tcp->check, h.tcp->dest, val->port);
	csum_replace4((__u16 *)&h.ip->check, h.ip->daddr, val->backend);
	h.ip->daddr = val->backend;
	h.tcp->dest = val->port;

	count(1);
	return XDP_PASS;
}

SEC("xdp")
int xdp_rev_dnat(struct xdp_md *ctx)
{
	struct headers h;
	if (parse(ctx, &h))
		return XDP_PASS;

	count(0);

	struct ct_key key = {0};
	key.client = h.ip->daddr;
	key.client_port = h.tcp->dest;
	key.backend = h.ip->saddr;
	key.backend_port = h.tcp->source;
	struct ct_val *val = bpf_map_lookup_elem(&ct_map, &key);
	if (!val)
		return XDP_PASS;

	csum_replace4(&h.tcp->check, h.ip->saddr, val->vip);
	csum_replace2(&h.tcp->check, h.tcp->source, val->vip_port);
	csum_replace4((__u16 *)&h.ip->check, h.ip->saddr, val->vip);
	h.ip->saddr = val->vip;
	h.tcp->source = val->vip_port;

	count(2);
	return XDP_PASS;
}

char _license[] SEC("license") = "GPL";
