# vpc-controller

`https://github.com/proj-seiza/vpc-controller`

FRR を制御して **EVPN/VXLAN + VLAN** の VPC を構築する Go ライブラリです。

VPC は **L3VNI (IP-VRF)** を頂点とし、その配下に **セグメント (L2VNI)** を持つ階層構造です。

```
VPC red   ── VRF vrf-red   / L3VNI 20010
  ├── segment web ── L2VNI 10010, 10.10.10.0/24
  └── segment db  ── L2VNI 10011, 10.20.20.0/24
VPC shared ── VRF vrf-shared / L3VNI 20030
  └── segment svc ── L2VNI 10040, 203.0.113.0/24   ← グローバル帯の共有セグメント
```

- **データプレーン** は [vishvananda/netlink](https://github.com/vishvananda/netlink) で Linux カーネルを直接プログラミング
- **コントロールプレーン** は FRR を **vtysh の pipe**(標準入力パイプ)経由で操作
- **アンダーレイは IS-IS**。各ノードの loopback を IS-IS で広告し、**loopback アドレス間で** iBGP EVPN セッションを張ります
- **VLAN はノードごとに異なる** — 同じセグメント (同じ VNI) が leaf1 では VLAN 110、leaf2 では VLAN 120
- テストは **containerlab** 上で実機同等に検証

## 目次

- [階層モデル](#階層モデル)
- [アンダーレイ: IS-IS と loopback](#アンダーレイ-isis-と-loopback)
- [VLAN はノードローカル](#vlan-はノードローカル)
- [Anycast Gateway (分散ゲートウェイ)](#anycast-gateway-分散ゲートウェイ)
- [共有セグメント (VPC 間の到達性)](#共有セグメント-vpc-間の到達性)
- [VPC 間の NAT (nftables)](#vpc-間の-nat-nftables)
- [eBPF/XDP のサービス VIP (nginx への DNAT)](#ebpfxdp-のサービス-vip-nginx-への-dnat)
- [外部 eBGP ピア (セグメントの広報)](#外部-ebgp-ピア-セグメントの広報)
- [データプレーンの作り方](#データプレーンの作り方)
- [設定は frr.conf を生成して反映](#設定は-frrconf-を生成して反映)
- [ディレクトリ構成](#ディレクトリ構成)
- [ライブラリとして使う](#ライブラリとして使う)
- [CLI として使う](#cli-として使う)
- [テスト](#テスト)
- [ラボ構成](#ラボ構成)
- [トポロジー設計書](docs/topology.md)
- [検証状況](#検証状況)
- [制約](#制約)

## 階層モデル

| 階層 | 実体 | カーネルオブジェクト | FRR |
| --- | --- | --- | --- |
| VPC | IP-VRF | `vrf-<name>` (table), `br<l3vni>` + `vx<l3vni>` | `vrf vrf-red` / `vni 20010`, `router bgp <asn> vrf vrf-red` |
| segment | MAC-VRF | `br<l2vni>` (SVI 兼 anycast GW) + `vx<l2vni>` + `<port>.<vlan>` | zebra が netlink から L2VNI を学習 (`advertise-all-vni`) |

ノード上の 1 セグメント分の構成:

```
br10010   MAC = anycast GW MAC (aa:bb:cc:00:00:01), VRF vrf-red に所属
  ├─ 10.10.10.1/24        … SVI 兼 分散 anycast ゲートウェイ
  ├─ vx10010              … VXLAN デバイス (vni 10010, local = loopback)
  └─ eth2.110             … アクセスポート (このノードの VLAN 110)
br20010   VRF vrf-red に所属, IP なし
  └─ vx20010              … L3VNI 用 VXLAN (vni 20010)
vrf-red   table 1001
```

スペック (JSON):

```json
{
  "fabric": { "asn": 65000, "isis_area": "49.0001", "nodes": [ ... ] },
  "vpcs": [{
    "name": "red",
    "l3vni": 20010,
    "gateway_mac": "aa:bb:cc:00:00:01",
    "segments": [
      {
        "name": "web",
        "l2vni": 10010,
        "subnet": "10.10.10.0/24",
        "gateway": "10.10.10.1",
        "vlans": { "leaf1": 110, "leaf2": 120 },
        "ports": { "leaf1": ["eth2"], "leaf2": ["eth2"] }
      }
    ]
  }]
}
```

## アンダーレイ: IS-IS と loopback

```go
type Node struct {
	Name        string
	Loopback    netip.Addr   // VTEP アドレス。IS-IS で広告
	LoopbackDev string       // 既定 "lo"
	ISISNET     string       // 省略時は area + loopback から自動生成
	Uplinks     []Uplink     // {Interface, Address, PeerNode}
}
```

生成される FRR 設定 (loopback 10.0.0.11 / area 49.0001 の例):

```
router isis UNDERLAY
 net 49.0001.0a00.000b.0000.00
 is-type level-2-only
 metric-style wide
 log-adjacency-changes
interface lo
 ip router isis UNDERLAY
 isis passive
interface eth1
 ip router isis UNDERLAY
 isis network point-to-point
```

NET は `49.<area>.<loopback の 4 オクテット>.<0>` で導出します (`10.0.0.11` → `0a00.000b`)。`isis_net` で明示的に上書きもできます。

IS-IS が loopback を到達可能にするので、**BGP は loopback 同士で張るだけ**です。

```
router bgp 65000
 bgp router-id 10.0.0.11
 no bgp default ipv4-unicast          ! アンダーレイは IS-IS。BGP は EVPN 専用
 neighbor 10.0.0.12 remote-as 65000   ! 相手の loopback
 neighbor 10.0.0.12 update-source lo
 address-family l2vpn evpn
  neighbor 10.0.0.12 activate
  advertise-all-vni
  advertise-svi-ip
 exit-address-family
```

`update-source lo` により EVPN の next-hop = VTEP アドレスが loopback に固定され、VXLAN デバイスの `local` と一致します。静的ルートも追加 IGP も不要です。

## VLAN はノードローカル

`vlans` マップがノードごとの VLAN を決めます。ライブラリはアクセスポートにタグ付きサブインターフェース (`eth2.110`) を作ります。

```
$ vpcctl plan --spec test/spec/lab.json --node leaf1 | grep -E "vlan|vx10010"
  vxlan vx10010 vni 10010 local 10.0.0.11 port 4789 learning false
  vlan eth2.110 parent eth2 vid 110

$ vpcctl plan --spec test/spec/lab.json --node leaf2 | grep -E "vlan|vx10010"
  vxlan vx10010 vni 10010 local 10.0.0.12 port 4789 learning false
  vlan eth2.120 parent eth2 vid 120
```

検証で強制する不変条件:

- 同じセグメント内で **全ノードの VLAN が異なる**
- 同じノード上で **別セグメントが同じ VLAN を使ってはならない**(ブロードキャストドメインの取り違え防止)
- VLAN は 1..4094、VNI は 1..16777215、VNIs はファブリック全体で一意(L3VNI と L2VNI の衝突も不可)
- ゲートウェイはサブネット内、サブネットはホストビットなし

## Anycast Gateway (分散ゲートウェイ)

各セグメントのブリッジは、**すべてのリーフで同じ MAC と IP を持つ anycast ゲートウェイ**として動きます。

| 要素 | 実装 |
| --- | --- |
| ゲートウェイ IP | 全リーフで同一 (`10.10.10.1/24` など) |
| ゲートウェイ MAC | 全リーフで同一 (`aa:bb:cc:00:00:01`、`gateway_mac` で変更可) |
| MAC/IP 広告 | `advertise-svi-ip` (EVPN Type-2) |
| ARP/ND 抑制 | セグメントの VXLAN ポートで `neigh_suppress on` |
| EVPN 経路 | `advertise-all-vni` (MAC-VRF ごとの Type-2/3) |

**ARP/ND 抑制**が実装の要です。ホストが同一セグメントの相手を ARP すると、リーフは EVPN で学習した対応表から直接応答し、フラッドさせません。

`anycast_gateway: false` にすると、FRR ドキュメントにある「VTEP ごとに固有 MAC」の方式に切り替わります。ノードとセグメントから MAC を決定的に導出し、近傍抑制は無効化します。

```json
{ "name": "red", "l3vni": 20010, "anycast_gateway": false }
```

```
leaf1: bridge br10010 mac 02:00:...   leaf2: bridge br10010 mac 02:00:...
```

## 共有セグメント (VPC 間の到達性)

グローバル帯のセグメントを複数 VPC から共有させたいときは、専用の VPC を作り、`import_vrfs` で
お互いを参照します。

```json
{ "name": "shared", "l3vni": 20030, "import_vrfs": ["red", "blue"],
  "segments": [{ "name": "svc", "l2vni": 10040, "subnet": "203.0.113.0/24",
                 "gateway": "203.0.113.1", "vlans": { "leaf2": 530 }, "ports": { "leaf2": ["eth2"] } }] }
```

テナント側は `"import_vrfs": ["shared"]` を書くだけです。実装は **BGP の `import vrf` ではなく、
インポート先の VRF デバイスを指す静的ルート** です。

```
# leaf1: テナント VRF から共有 VRF を参照
route table 1001 203.0.113.0/24 dev vrf-shared
# shared: テナント VRF を参照 (戻り経路)
route table 1002 10.10.10.0/24 dev vrf-red
```

なぜ BGP リークを使わないか: `import vrf` で取り込んだ経路は `advertise ipv4 unicast` で
**EVPN に再広告**され、対向 VTEP で元の VRF へ戻る経路と競合してループします
(実機で確認: leaf2 の vrf-red が 203.0.113.0/24 を leaf1 向けに学習して往復不能)。
`dev <vrf>` のクロス参照は BGP RIB に入らないため再広告されず、ループしません。

インポートされた VPC は、セグメントを持たないノードにも **VRF と L3VNI だけ** が作られます
(そうしないと取り込んだ経路をカプセル化できません)。この参加関係は `VPCsForNode` が
import をたどって自動的に決めます。

> グローバル帯はラボ内の閉じた空間でしか使えません。この環境では 1 つのグローバル IPv4
> (`43.229.16.169`) しか持っていないため、外から到達させるにはプロバイダからの prefix 割当か NAT が
> 必要です。ラボの例では TEST-NET-3 (203.0.113.0/24) を使っています。

## VPC 間の NAT (nftables)

ある VPC から別の VPC へ通信するとき、送信元を相手 VPC のアドレスに変換できます。

```json
"nat": [{ "node": "leaf1", "to": "shared", "snat": "203.0.113.100" }]
```

- `node`: 変換を行うノード
- `to`: 変換先の VPC
- `source` / `destination`: 対象のプレフィックス（省略時は自 VPC のセグメント / 相手 VPC のセグメント）
- `snat`: 書き換え後のアドレス（省略時は masquerade）

`google/nftables` でノードのネットワーク名前空間に次のようなテーブルを作ります。

```
table inet vpc_nat {
  chain postrouting {
    type nat hook postrouting priority srcnat; policy accept;
    ip saddr 10.10.10.0/24 ip daddr 203.0.113.0/24 snat to 203.0.113.100
    ip saddr 10.20.20.0/24 ip daddr 203.0.113.0/24 snat to 203.0.113.100
  }
}
```

変換後のアドレスは **変換先 VPC の VRF に /32 で持たせ**、EVPN で広告します。これで返りのパケットが変換ノードまで戻ります。さらに変換先 VPC の SVI で **proxy ARP** を有効にするので、変換ノードがそのセグメントにいなくてもホストは変換後アドレスを解決できます。

テーブルはライブラリが所有し、適用のたびに作り直すので、定義を変えれば古いルールは残りません。

## eBPF/XDP のサービス VIP (nginx への DNAT)

VPC 内の VIP を、**ノード上の nginx** で受けることができます。TCP の 80/443 を eBPF/XDP で DNAT し、応答は VPC のクライアントへ戻します。

```json
"services": [{
  "node": "leaf2",
  "vip": "10.50.50.100",
  "backend": "10.99.0.2",
  "backend_interface": "svc0",
  "ports": [{ "port": 80, "backend_port": 8080 }]
}]
```

| 要素 | 実装 |
| --- | --- |
| DNAT | `bpf/xdp_dnat.c` の `xdp_dnat` (フロント側インターフェース) |
| 逆 DNAT | 同 `xdp_rev_dnat` (バックエンド側 veth) |
| ロードとアタッチ | `pkg/xdp` (Go + `cilium/ebpf`、netlink でアタッチ) |
| VIP の引き込み | VRF デバイスに `/32` を付与し EVPN で広告 |
| ポート | 既定は 80 → 8080、443 → 8443 |

```
         VPC (10.10.10.0/24)
                |
        vx20010 | XDP: dst 10.50.50.100:80 -> 10.99.0.2:8080
                v
        vrf-red +-- svc0 --(veth)-- svc1 +-- nginx :8080
                ^                          |
                |  XDP: src 10.99.0.2:8080 -> 10.50.50.100:80
                +--------------------------+
```

XDP は **generic (SKB) モード**でアタッチします。vxlan や veth はネイティブ XDP を持たないためです。アタッチは netlink 経由なので、`vpcctl` のプロセスが終了してもプログラムは残ります。

C のプログラムはコンテナ内の clang でビルドし、`pkg/xdp` に埋め込みます。

```sh
./scripts/build-bpf.sh   # または make bpf
```

### 動かすための条件

- **バックエンドの veth はテナント VRF に入れる**（コントローラが行う）
- **逆 DNAT のため `accept_local=1`**（コントローラが行う）— 応答の送信元が VIP（ノードのローカルアドレス）になるため
- **バックエンド側の TX チェックサムオフロードを無効化**する — オフロードされたままの「部分チェックサム」を差分更新すると壊れるため

```sh
ip netns exec svc ethtool -K svc1 tx off
```

nginx はバックエンドのアドレスで待ち受けます（例: `listen 10.99.0.2:8080;`）。

## 外部 eBGP ピア (セグメントの広報)

VPC ごとに、ファブリックの外にあるルーターと **eBGP** を張り、その VPC のセグメントを広報できます。
外部ルーターは管理対象外で、設定するのはファブリック側だけです。

```json
"external_peers": [{
  "node": "leaf1",
  "interface": "eth3",
  "address": "198.51.100.3/24",
  "peer": "198.51.100.2",
  "remote_as": 64500
}]
```

生成される設定（VPC の BGP インスタンス内）:

```
router bgp 65000 vrf vrf-red
 no bgp ebgp-requires-policy          ← 従来設定では eBGP にポリシーが必須のため無効化
 neighbor 198.51.100.2 remote-as 64500
 address-family ipv4 unicast
  redistribute connected             ← セグメントを IPv4 ユニキャストへ載せる
  neighbor 198.51.100.2 activate     ← 外部ピアへ広報
 exit-address-family
```

| 項目 | 動作 |
| --- | --- |
| データプレーン | `<interface>` にアドレスを付け、その VPC の VRF に収容する（`vlan` 指定時は `<interface>.<vlan>` を作成） |
| 広報範囲 | その VPC の VRF にある経路のみ。他の VPC や共有セグメントの経路は出ない |
| 他リーフのセグメント | EVPN でリーフ間を渡ったあと、eBGP で外部へ広報される |
| AS | `remote_as` はノードの ASN と異なる必要がある（eBGP 専用。iBGP は対象外） |
| 認証・マルチホップ | `password` で TCP-MD5、`multihop` でマルチホップ（`update-source` は `address` のアドレス） |
| 注意 | ピアリングリンク自体の接続経路（例 `198.51.100.0/24`）も `redistribute connected` で広報される。外部側でフィルタする |

## データプレーンの作り方

FRR の EVPN ドキュメントにある **traditional bridge + traditional VXLAN device** モデルです。

- `external` (collect-metadata) の単一 VXLAN デバイス方式は `vnifilter` が必須ですが、`vishvananda/netlink` v1.3.1 は vnifilter を公開していません。`vnifilter` なしの `external` デバイスは UDP 4789 に 1 個しか作れず、複数 VPC / 複数セグメントを扱えません。
- そこで **VNI ごとに traditional VXLAN デバイスを 1 個** 作ります。traditional デバイスは VLAN を意識せず自分の VNI にカプセル化するため、ノードごとに VLAN が違っても問題ありません。
- セグメントの bridge は SVI を兼ね、anycast MAC を持ちます。VPC の L3VNI は VRF 内の別 bridge に隔離し、IP を持たせません(FRR ドキュメントの推奨構成)。
- L3VNI を使うため、`net.ipv4.conf.{all,default}.rp_filter=0` をリンク作成前に設定します(カプセル化解除パケットが出力インターフェース以外から来るため)。

## 設定は frr.conf を生成して反映

コントロールプレーンは **設定ファイルの生成** で行います。vtysh にコマンドを 1 行ずつ流し込む方式は廃止しました。

1. ノードの `frr.conf` 全体を仕様から生成する（`vpc.NodeConfig`）
2. ファイルを原子的に書き換える（一時ファイル → rename、所有者は `frr`、0644）
3. 実行中のデーモンに読み込ませる（既定は `vtysh -f <file>`）

```
frr defaults traditional
hostname leaf1
log syslog informational
!
router isis UNDERLAY
net 49.0001.0a00.000b.0000.00
...
```

**ファイルが正**です。FRR は起動時にこのファイルを読むので、再起動後も同じ状態になります。

反映方法は選べます（`--reload`）。

| 値 | 動作 | 用途 |
| --- | --- | --- |
| `vtysh`（既定） | `vtysh -f <file>` で読み込む | セッションを切らずに即時反映 |
| `command` | 任意のコマンドを実行（`--reload-command`） | `systemctl restart frr` など |
| `none` | 書き込みのみ | ノード再起動や構成管理に任せる |

`vtysh` は **ファイルを読み込む手段** としてだけ使い、設定内容はすべてファイルで表現します。`show` 系（`vpcctl status`）も従来どおり vtysh ですが、こちらは参照専用です。

```
$ vpcctl plan --spec test/spec/lab.json --node leaf1
## dataplane (netlink)
  addr eth3 198.51.100.3/24
  ...
## control plane (/etc/frr/frr.conf)
frr defaults traditional
hostname leaf1
...
```

## ディレクトリ構成

```
pkg/vpc/        Spec (VPC / Segment), 検証, 計画, リコンサイラ, FRR 設定生成, 状態パース
pkg/netlinkd/   netlink ドライバ (vishvananda/netlink) — vpc.LinkManager の実装
pkg/frr/        frr.conf の書き出しと再読み込み、状態取得用の vtysh クライアント
pkg/nat/        VPC 間の NAT (google/nftables)
pkg/xdp/        eBPF/XDP の DNAT (cilium/ebpf でロード・アタッチ)
cmd/vpcctl/     ノード上で動く CLI (apply / delete / plan / status / validate)
test/lab/       containerlab トポロジ (leaf1, leaf2, client1, client2, edge)
test/spec/      ラボ用スペック (VPC red x 2 セグメント + VPC blue x 1 セグメント)
test/e2e/       containerlab 統合テスト (//go:build containerlab)
```

## ライブラリとして使う

```go
import (
	"github.com/proj-seiza/vpc-controller/pkg/frr"
	"github.com/proj-seiza/vpc-controller/pkg/netlinkd"
	"github.com/proj-seiza/vpc-controller/pkg/vpc"
)

spec := &vpc.Spec{ /* fabric + vpcs */ }
spec.Normalize()
if err := spec.Validate(); err != nil { return err }

ctl := vpc.NewController(netlinkd.New(), &frr.FileConfig{
	Path:   "/etc/frr/frr.conf",
	Reload: frr.ReloadVtysh,      // 生成したファイルを vtysh -f で読み込ませる
})
ctl.Sysctl = netlinkd.New()      // rp_filter を落とす
ctl.Query = frr.New()            // status 用（参照のみ）
if err := ctl.Apply(ctx, spec, "leaf1"); err != nil { return err }

status, err := ctl.Status(ctx, spec, "leaf1")
for _, n := range status.ISIS { fmt.Println("isis", n.SystemID, n.State) }
for _, vni := range status.VNIs { fmt.Println(vni.VNI, vni.Type, vni.VRF) }
```

`Controller` は 1 ノード分のカーネル / FRR に結び付きます。複数ノードを制御する場合は、各ノードで実行する (コンテナ内・VM 内・netns 内) か、リモート実行する仕組みでそのノードに入ってから呼びます。ラボのテストは `docker cp` + `docker exec` でこれをやっています。

差し替え可能なインターフェース:

| インターフェース | 役割 | 実装 |
| --- | --- | --- |
| `vpc.LinkManager` | データプレーン | `netlinkd.Driver`, `vpc.RecordingLinkManager` |
| `vpc.ConfigApplier` | コントロールプレーン（frr.conf の設置） | `frr.FileConfig` |
| `vpc.QueryRunner` | 状態取得（参照のみ） | `frr.Client` |
| `vpc.NATApplier` | VPC 間 NAT | `cmd/vpcctl` のアダプタ経由で `nat.Apply` |
| `vpc.ServiceApplier` | サービス VIP の XDP DNAT | `cmd/vpcctl` のアダプタ経由で `xdp.Load` / `Attach` |
| `vpc.SysctlWriter` | カーネルチューナブル | `netlinkd.Driver` |

`vpc.RecordingLinkManager` を使うとカーネルに触らず計画だけを取得できます (`vpcctl plan` / `--dry-run` がこれ)。

## CLI として使う

```bash
go build -o bin/vpcctl ./cmd/vpcctl

bin/vpcctl validate --spec test/spec/lab.json
bin/vpcctl plan     --spec test/spec/lab.json --node leaf1
bin/vpcctl apply    --spec test/spec/lab.json --node leaf1   # frr.conf を生成して反映
bin/vpcctl apply    --spec test/spec/lab.json --node leaf1 --reload none --frr-conf /tmp/frr.conf
bin/vpcctl status   --spec test/spec/lab.json --node leaf1
bin/vpcctl delete   --spec test/spec/lab.json --node leaf1
```

`--node` を省略するとホスト名 (= containerlab ではノード名) を使います。

## テスト

3 層構成です。

```bash
# 1. 純粋なユニットテスト (権限不要): 検証・計画・設定生成・vtysh パイプ・状態パース
go test ./...

# 2. 実 netlink テスト: 専用 netns を作って VRF/ブリッジ/VXLAN/VLAN を実際に作る
VPC_NETLINK_TESTS=1 go test ./pkg/netlinkd/ -run TestDriverInNetns -v

# 3. ファブリック統合テスト
make e2e                   # containerlab 版 (containerlab + root が必要)
make e2e-docker            # docker ネットワーク版 (docker API だけで動く)
make e2e-clab-container    # containerlab 本体を privileged コンテナで実行 (sudo 不要)
```

`pkg/frr` のテストは **偽の vtysh スクリプト** を PATH に置いて、パイプに流れた内容・`-c` の引数・`%` エラー検出・タイムアウトを実プロセス相手に検証します。

統合テストは 2 つのバックエンドを持ち、**まったく同じ 9 個のテスト**を実行します。

| バックエンド | 起動方法 | 必要な権限 |
| --- | --- | --- |
| `containerlab` (既定) | `test/lab/lab.clab.yml` | containerlab + root (veth 作成のため CAP_NET_ADMIN) |
| `docker` | `VPC_LAB_BACKEND=docker` | docker API のみ |
| `containerlab` をコンテナで | `VPC_CLAB_CMD=$PWD/scripts/clab.sh` | docker API のみ |

`scripts/clab.sh` は containerlab 本体を `--privileged --network host --pid host` のコンテナで実行するラッパーです。veth はホスト名前空間に作られ、ノードはホストの docker デーモンが起動するため、sudo が使えない環境でも本物の containerlab をそのまま動かせます (`make clab-bin` で `bin/containerlab` を取得)。

docker バックエンドは `vpc-mgmt` / `vpc-underlay` / `vpc-c1` / `vpc-c2` の 4 つの bridge ネットワークでリンクを再現し、リーフを `--privileged` で起動します。mgmt ネットワークを最初に付けることで、コンテナ内のインターフェース名を containerlab 版と一致 (`eth1` = アンダーレイ、`eth2` = トランク) させています。

| テスト | 内容 |
| --- | --- |
| `TestISISUnderlay` | 両リーフで IS-IS 隣接が Up、loopback 同士が到達可能 |
| `TestApplyConverges` | leaf1 に `eth2.{110,310}`、leaf2 に `eth2.{120,220,320}`、相互混入なし。VNI ごとの VXLAN デバイスが loopback を `local` に持つ。leaf2 専用セグメントが leaf1 に漏れない |
| `TestEVPNControlPlane` | loopback 間の EVPN セッションが Established、zebra が全 VNI を認識、L3VNI が VRF に紐付く (ライブラリのパーサで検証) |
| `TestCrossLeafL2` | red/web と blue/app で、別リーフ・別 VLAN のホスト同士が同一サブネットで疎通 |
| `TestAnycastGatewayMAC` | 両ホストでゲートウェイ MAC が anycast MAC に解決される |
| `TestRoutedTraffic` | client1 は red/db のインターフェースを持たない。leaf2 専用サブネットが Type-5 で広告され、leaf1 が VRF にインストールし、L3VNI 経由で疎通する (往復) |
| `TestServiceVIP` | VIP への HTTP 要求が XDP で nginx に渡り、応答が VPC のクライアントに戻る |
| `TestNAT` | red から shared への通信で、共有側ホストが送信元を `203.0.113.100` と観測する（`/proc/net/tcp` で確認）。テナントのアドレスは漏れない |
| `TestSharedSegment` | グローバル帯の共有セグメント (leaf2 のみ) に client1 から到達。テナント VRF ↔ 共有 VRF のクロス参照が入り、L3VNI 経由で疎通 |
| `TestExternalBGP` | 外部ルーターと eBGP セッションが Established。ローカルのセグメントと、leaf2 にしか無いセグメント（EVPN 経由）が広報され、他 VPC と共有セグメントは広報されない |
| `TestDeleteRemovesDataplane` | delete でデータプレーンが消え、IS-IS と他ノードは無傷 |
| `TestPlanStable` | ホストとコンテナ内で計画が一致 |

## ラボ構成

```
leaf1 ---- eth1(IS-IS) ---- leaf2
  |                           |
 eth2 (trunk)                eth2 (trunk)
  |                           |
client1                     client2
```

| セグメント | leaf1 VLAN | leaf2 VLAN | client1 | client2 |
| --- | --- | --- | --- | --- |
| red / web | 110 | 120 | 10.10.10.10/24 | 10.10.10.11/24 |
| red / db | — | 220 | — | 10.20.20.11/24 |
| blue / app | 310 | 320 | 10.30.30.10/24 | 10.30.30.11/24 |
| shared / svc | — | 530 | — | 203.0.113.11/24 |

ファブリックの外には、leaf1 と eBGP を張る外部ルーター（AS 64500、`198.51.100.2`）を置いています。
leaf1 側は `198.51.100.3/24` で、この外部ルーターはライブラリの管理対象外です（ラボではテストが設定）。

アドレス計画・VNI/VLAN 割り当て・各ノードのオブジェクト一覧・生成される FRR 設定・パケットの流れは
[トポロジー設計書](docs/topology.md) にまとめてあります。

`red/db` は **leaf2 にしか存在しません**。client1 から 10.20.20.11 に届くには、leaf2 が Type-5 で広告した経路を leaf1 が VRF に取り込み、L3VNI で転送する必要があります。これが「疎通性」の本質的な検証になります。

### 前提条件

- docker (統合テスト用)
- `vrf` カーネルモジュール (`CONFIG_NET_VRF=m`)。Ubuntu では `linux-modules-extra` に含まれます:

  ```bash
  sudo apt-get install -y linux-modules-extra-$(uname -r)
  sudo modprobe vrf
  ```
- containerlab 版を使う場合は containerlab >= 0.73 と FRR >= 10.7.1 のイメージ、および root

手で動かす場合:

```bash
containerlab deploy -t test/lab/lab.clab.yml

go build -o /tmp/vpcctl ./cmd/vpcctl
for n in leaf1 leaf2; do
  docker cp /tmp/vpcctl clab-vpc-lab-$n:/usr/local/bin/vpcctl
  docker cp test/spec/lab.json clab-vpc-lab-$n:/tmp/spec.json
done

docker exec clab-vpc-lab-leaf1 vpcctl apply --spec /tmp/spec.json --node leaf1
docker exec clab-vpc-lab-leaf2 vpcctl apply --spec /tmp/spec.json --node leaf2

docker exec clab-vpc-lab-leaf1 vtysh -c "show isis neighbor"      # eth1 が Up
docker exec clab-vpc-lab-leaf1 vtysh -c "show bgp l2vpn evpn summary"
docker exec clab-vpc-lab-leaf1 vtysh -c "show evpn vni"
docker exec clab-vpc-lab-leaf1 vtysh -c "show ip route vrf vrf-red"
docker exec clab-vpc-lab-leaf1 ip -d link show eth2.110           # vlan id 110
docker exec clab-vpc-lab-leaf2 ip -d link show eth2.120           # vlan id 120

containerlab destroy -t test/lab/lab.clab.yml --cleanup
```

containerlab 版の YAML はネイティブ **`frr` kind** (`daemons: [zebra, bgpd, isisd]`) を使っています。古い containerlab では `kind: linux` + bind mount に置き換えてください。

```yaml
leaf1:
  kind: linux
  image: quay.io/frrouting/frr:10.0.1
  binds:
    - test/lab/frr/daemons:/etc/frr/daemons
    - test/lab/frr/vtysh.conf:/etc/frr/vtysh.conf
```

## 検証状況

docker 上に 2 リーフ + 2 ホストのファブリックを実際に構築し、統合テスト 8 件すべてが通っています (`VPC_LAB_BACKEND=docker make e2e-docker`)。

| 項目 | 結果 |
| --- | --- |
| `go build ./...` / `go vet ./...` (containerlab タグ含む) | OK |
| `go test ./...` / `go test -race ./...` | 105 件 パス |
| `go test -tags containerlab` (docker バックエンド) | 12 件 パス (約 120 秒) |
| IS-IS 隣接確立・loopback 到達性 | 実機で確認 |
| VLAN がノードごとに異なること (leaf1 110/310, leaf2 120/220/320) | 実機で確認 |
| EVPN セッション・VNI 認識・L3VNI の VRF 紐付け | 実機で確認 |
| 別リーフ・別 VLAN のホスト間 L2 疎通 (red/web, blue/app) | 実機で確認 |
| anycast ゲートウェイ MAC | 実機で確認 |
| Type-5 ルートの広告・インストールと L3VNI 経由のルーティング | 実機で確認 |
| グローバル帯の共有セグメントへの VPC 間到達 (クロス参照) | 実機で確認 |
| 外部ルーターとの eBGP とセグメントの広報 | 実機で確認 |
| Anycast Gateway の ARP/ND 抑制 | 実機で確認 |
| VPC 間 NAT (nftables) と送信元変換 | 実機で確認 |
| XDP DNAT で VIP を nginx に渡し、応答を VPC に戻す | 実機で確認 |
| delete によるデータプレーン撤去 | 実機で確認 |
| containerlab 本体での実行 | **実行済み**。`VPC_CLAB_CMD=scripts/clab.sh` 経由で containerlab 0.83.0 + FRR 10.7.1 の `frr` kind を使い、12 件すべてパス |

### FRR のバージョン差

docker バックエンドは FRR 10.0.1、containerlab は FRR 10.7.1 を使うため、両方で同じテストを流して差異を吸収しています。

| 項目 | FRR 10.0.1 | FRR 10.7.1 | 対応 |
| --- | --- | --- | --- |
| 変更なしの再適用 | 何も出力しない | `% Configuration applied with notes:` + `No changes found to be committed!` | 情報メッセージとして無視 (エラー扱いしない) |
| `show evpn vni` の列 | `... # Remote VTEPs Tenant VRF` | `... Tenant VRF VLAN BRIDGE` | 数値でない最初の列を VRF として読む |
| VRF 削除 | L3VNI を外せば消せる | VRF デバイスが消えるまで拒否 (`Only inactive VRFs can be deleted`) | VNI → VRF デバイス → `no vrf` の順に削除 |

### 実機検証で見つかって直した不具合

- `exit-address-family` の直後は `(config-router)#` なので、続く `vrf <name>` が BGP の VRF ポリシーノードとして解釈されていた → BGP ブロックの後に `exit` を出力
- VRF 削除順: zebra は L3VNI が紐付いた VRF を消せない (`Please unconfigure l3vni N`) ため、**VNI デバイス → VRF デバイス → `no vrf`** の順に変更 (VRF デバイスを消すと BGP インスタンスと VNI 紐付けも自動的に外れる)
- `router isis` 配下に `passive-interface` は無く、インターフェースモードの `isis passive` が正しい (ドキュメントで確認して修正)

## 制約

- アンダーレイは IS-IS level-2 のフルメッシュ、オーバーレイは iBGP フルメッシュ。ルートリフレクタ構成は未対応 (`neighbor ... route-reflector-client` を足す拡張点は `peers()` にあります)。
- 1 ノード内で VNI ごとに VXLAN デバイスを 1 個作るため、VNI 数だけデバイスが増える (`vnifilter` 非対応のため)。
- アクセスポートはトランク (タグ付きサブインターフェース) のみ。PVID (untagged) は未対応。
- EVPN multihoming (ESI) / MLAG は未対応。
- **VPC (VRF) 間のルーティングは未提供**。EVPN の Type-5 は各 VRF にインポートされるため、`red` から `blue` へ通信するにはルートリーク (RT の import/export 設計) を別途行う必要があります。テストも VPC 内のセグメント間ルーティングまでを対象にしています。
- `Controller` は 1 ノード単位。マルチノードのオーケストレーション (ロールバック・順序制御) は呼び出し側の責任。
- 削除はテナント設定のみ。IS-IS と EVPN オーバーレイは残す。
