# トポロジー設計書

このファブリックの構成、アドレス計画、VNI/VLAN 割り当て、各ノードに入るオブジェクト、パケットの流れをまとめたものです。
値はすべて `vpcctl plan` の実出力と、containerlab / docker で実測した結果に基づいています。

- 論理設計は `test/spec/lab.json` と `test/spec/docker-lab.json` で定義
- トポロジは `test/lab/lab.clab.yml` (containerlab) と `test/e2e/lab_docker.go` (docker バックエンド) で定義

## 1. 全体構成

```
                         ┌──────────────────────────────┐
                         │  IS-IS 49.0001 (level-2 only) │
                         │  iBGP 65000 / EVPN on lo      │
                         └──────────────┬───────────────┘
                                        │
        lo 10.0.0.11/32                 │                 lo 10.0.0.12/32
   ┌────────────────────┐        eth1 (underlay)       ┌────────────────────┐
   │       leaf1        │◄────────────────────────────►│       leaf2        │
   │  VTEP / BGP / IS-IS│  10.0.0.0/31     10.0.0.1/31 │  VTEP / BGP / IS-IS│
   └─────────┬──────────┘                              └─────────┬──────────┘
             │ eth2 (trunk)                                      │ eth2 (trunk)
             │ VLAN 110 (red/web)                                │ VLAN 120 (red/web)
             │ VLAN 310 (blue/app)                               │ VLAN 220 (red/db)
             │                                                   │ VLAN 320 (blue/app)
   ┌─────────┴──────────┐                              ┌─────────┴──────────┐
   │      client1       │                              │      client2       │
   │ 10.10.10.10/24     │                              │ 10.10.10.11/24     │
   │ 10.30.30.10/24     │                              │ 10.20.20.11/24     │
   │ default via .1     │                              │ 10.30.30.11/24     │
   │                    │                              │ 203.0.113.11/24    │
   └────────────────────┘                              └────────────────────┘
            │ eth3
            │ 198.51.100.0/24
   ┌────────┴───────────┐
   │   edge (外部ルーター) │   AS 64500 / 198.51.100.2
   │   eBGP でセグメントを受信 │   ※ ライブラリの管理対象外
   └────────────────────┘
```

- **アンダーレイ** は IS-IS。loopback を広告し、iBGP EVPN セッションは loopback 間で張る
- **オーバーレイ** は EVPN/VXLAN。VTEP アドレスは loopback
- **VLAN はノードローカル**。同じセグメントでも leaf1 と leaf2 で VLAN ID が違う
- `red/db` は **leaf2 にしか存在しない**。client1 からの到達には L3VNI 経由のルーティングが必要

## 2. ノード一覧

| ノード | ロール | loopback (VTEP) | アンダーレイ | 備考 |
| --- | --- | --- | --- | --- |
| leaf1 | VTEP / EVPN PE | 10.0.0.11/32 | eth1 10.0.0.0/31 | ASN 65000 |
| leaf2 | VTEP / EVPN PE | 10.0.0.12/32 | eth1 10.0.0.1/31 | ASN 65000 |
| client1 | テナントホスト | — | eth1 (トランク) | VLAN 110, 310 |
| client2 | テナントホスト | — | eth1 (トランク) | VLAN 120, 220, 320, 530 |
| edge | 外部ルーター (AS 64500) | — | eth1 198.51.100.2/24 | 管理対象外。leaf1 と eBGP |

### IS-IS パラメータ

| 項目 | 値 |
| --- | --- |
| インスタンス名 | `UNDERLAY` |
| エリア | `49.0001` |
| レベル | level-2 only |
| メトリック | wide |
| leaf1 NET | `49.0001.0a00.000b.0000.00` (loopback 10.0.0.11 から導出) |
| leaf2 NET | `49.0001.0a00.000c.0000.00` (loopback 10.0.0.12 から導出) |

NET は `49.<area>.<loopback の4オクテット>.<0>` で自動生成します (`isis_net` で上書き可)。

## 3. VPC / セグメント

### VPC (IP-VRF)

| VPC | L3VNI | VRF | テーブル | anycast GW MAC | 備考 |
| --- | --- | --- | --- | --- | --- |
| red | 20010 | `vrf-red` | 1001 | aa:bb:cc:00:00:01 | テナント |
| blue | 20020 | `vrf-blue` | 1000 | aa:bb:cc:00:00:01 | テナント |
| shared | 20030 | `vrf-shared` | 1002 | aa:bb:cc:00:00:01 | 共有サービス (グローバル帯) |

テーブル ID は VPC 名のソート順に 1000 から割り当てます (blue=1000, red=1001)。`vrf_table` で明示指定も可能です。

### セグメント (MAC-VRF)

| VPC / セグメント | L2VNI | サブネット | ゲートウェイ | leaf1 VLAN | leaf2 VLAN | 収容ホスト |
| --- | --- | --- | --- | --- | --- | --- |
| red / web | 10010 | 10.10.10.0/24 | 10.10.10.1 | **110** | **120** | client1, client2 |
| red / db | 10011 | 10.20.20.0/24 | 10.20.20.1 | — | **220** | client2 のみ |
| blue / app | 10030 | 10.30.30.0/24 | 10.30.30.1 | **310** | **320** | client1, client2 |
| shared / svc | 10040 | 203.0.113.0/24 | 203.0.113.1 | — | **530** | client2 のみ (グローバル帯) |

NAT: `red` → `shared` を leaf1 で変換する (`snat 203.0.113.100`)。

VLAN はノードごとに独立しており、同一セグメント内で必ず異なる値になります (ライブラリのバリデーションで強制)。
`red/db` は leaf2 にのみ VLAN 220 を持ちます。

## 4. ノード別データプレーン

`vpcctl plan` が実際に発行する netlink 操作の一覧です。

### leaf1

| オブジェクト | 内容 |
| --- | --- |
| `lo` | 10.0.0.11/32 |
| `eth1` | 10.0.0.0/31 (アンダーレイ, IS-IS) |
| `vrf-red` | table 1001 |
| `br20010` | VRF vrf-red 所属, IP なし (L3VNI 専用) |
| `vx20010` | vxlan id 20010, local 10.0.0.11, dstport 4789, nolearning |
| `br10010` | VRF vrf-red 所属, MAC aa:bb:cc:00:00:01, 10.10.10.1/24 |
| `vx10010` | vxlan id 10010, local 10.0.0.11 |
| `eth2.110` | vlan 110, 親 eth2, br10010 に収容 |
| `vrf-blue` | table 1000 |
| `br20020` | VRF vrf-blue 所属, IP なし |
| `vx20020` | vxlan id 20020, local 10.0.0.11 |
| `br10030` | VRF vrf-blue 所属, MAC aa:bb:cc:00:00:01, 10.30.30.1/24 |
| `vx10030` | vxlan id 10030, local 10.0.0.11 |
| `eth2.310` | vlan 310, 親 eth2, br10030 に収容 |

### leaf2

leaf1 と同じ構成で、以下が異なります。

| オブジェクト | 内容 |
| --- | --- |
| `eth1` | 10.0.0.1/31 |
| `eth2.120` | vlan 120, br10010 に収容 |
| `br10011` | VRF vrf-red 所属, MAC aa:bb:cc:00:00:01, 10.20.20.1/24 |
| `vx10011` | vxlan id 10011, local 10.0.0.12 |
| `eth2.220` | vlan 220, br10011 に収容 |
| `eth2.320` | vlan 320, br10030 に収容 |

`vx10011` / `br10011` は leaf1 には存在しません。

### ホスト側

| ホスト | インターフェース | アドレス | デフォルトルート |
| --- | --- | --- | --- |
| client1 | eth1.110 | 10.10.10.10/24 | via 10.10.10.1 dev eth1.110 |
| client1 | eth1.310 | 10.30.30.10/24 | — |
| client2 | eth1.120 | 10.10.10.11/24 | via 10.10.10.1 dev eth1.120 |
| client2 | eth1.220 | 10.20.20.11/24 | — |
| client2 | eth1.320 | 10.30.30.11/24 | — |

## 5. FRR 設定 (生成結果)

leaf1 に生成される `frr.conf` の本体です。ライブラリはこれをファイルとして書き出し、
既定では `vtysh -f` で読み込ませます (プロセスは再起動しません)。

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
router bgp 65000
bgp router-id 10.0.0.11
no bgp default ipv4-unicast
neighbor 10.0.0.12 remote-as 65000
neighbor 10.0.0.12 update-source lo
address-family l2vpn evpn
neighbor 10.0.0.12 activate
advertise-all-vni
advertise-svi-ip
exit-address-family
exit
vrf vrf-red
vni 20010
exit-vrf
router bgp 65000 vrf vrf-red
no bgp ebgp-requires-policy
neighbor 198.51.100.2 remote-as 64500
address-family ipv4 unicast
redistribute connected
neighbor 198.51.100.2 activate
exit-address-family
address-family l2vpn evpn
advertise ipv4 unicast
exit-address-family
exit
vrf vrf-blue
vni 20020
exit-vrf
router bgp 65000 vrf vrf-blue
address-family ipv4 unicast
redistribute connected
exit-address-family
address-family l2vpn evpn
advertise ipv4 unicast
exit-address-family
exit
```

leaf2 は `net 49.0001.0a00.000c.0000.00` / `bgp router-id 10.0.0.12` / `neighbor 10.0.0.11` が異なり、他は同じです。

ポイント:

- `isis passive` は **インターフェースモード** のコマンド (`router isis` 配下の `passive-interface` は存在しない)
- `exit-address-family` の後は `(config-router)#` なので、`vrf <name>` の前に `exit` で設定レベルへ戻す (そうしないと BGP の VRF ポリシーノードに入ってしまう)
- セグメント (L2VNI) の設定は FRR には不要。zebra が netlink から VNI を学習し `advertise-all-vni` で広告する
- L3VNI と VRF の対応付けは `vrf <name>` / `vni <L3VNI>` の 2 行のみ

## 5.1 共有セグメントと VPC 間の到達性

`shared` VPC はグローバル帯 (203.0.113.0/24) のセグメントで、**leaf2 にだけ**存在します。
テナント VPC と相互に `import_vrfs` を設定し、VRF デバイスを指す静的ルートで参照します。

```
# leaf1 (shared セグメントを持たないが、VRF と L3VNI は持つ)
vrf vrf-shared table 1002
br20030 + vx20030 (local 10.0.0.11)
route table 1001 203.0.113.0/24 dev vrf-shared   ← vrf-red から共有 VRF を参照
route table 1000 203.0.113.0/24 dev vrf-shared   ← vrf-blue から
route table 1002 10.10.10.0/24 dev vrf-red       ← 戻り経路
route table 1002 10.30.30.0/24 dev vrf-blue

# leaf2
br10040 (203.0.113.1/24), vx10040, eth2.530      ← 共有セグメント本体
route table 1001 203.0.113.0/24 dev vrf-shared
```

| 経路 | 意味 |
| --- | --- |
| `route table <テナント> 203.0.113.0/24 dev vrf-shared` | テナント VRF のパケットを共有 VRF の表で引き直す |
| `route table <shared> 10.x.0.0/24 dev vrf-red` | 共有側からテナントへの戻り経路 |

BGP の `import vrf` を使わない理由: 取り込んだ経路が `advertise ipv4 unicast` で EVPN に
再広告され、対向 VTEP から元の VRF へ戻る経路と競合してループします。静的クロス参照は
BGP RIB に入らないため再広告されません。

## 5.2 外部 eBGP ピア

`red` VPC は leaf1 の `eth3` から外部ルーター（AS 64500）と eBGP を張り、セグメントを広報します。

```
# leaf1 の vrf-red
router bgp 65000 vrf vrf-red
 no bgp ebgp-requires-policy
 neighbor 198.51.100.2 remote-as 64500
 address-family ipv4 unicast
  redistribute connected
  neighbor 198.51.100.2 activate
 exit-address-family
```

| 経路 | 外部ルーターでの見え方 |
| --- | --- |
| `10.10.10.0/24` (leaf1 の web) | 直接広報される |
| `10.20.20.0/24` (leaf2 のみの db) | EVPN で leaf1 に渡り、eBGP で広報される |
| `10.30.30.0/24` (blue VPC) | 広報されない（VRF が違うため） |
| `203.0.113.0/24` (共有セグメント) | 広報されない（VRF 間の静的参照は BGP に載らないため） |

外部ルーター側の実際の受信結果:

```
edge# show ip route bgp
B>* 10.10.10.0/24 [20/0] via 198.51.100.3, eth1, weight 1
B>* 10.20.20.0/24 [20/0] via 198.51.100.3, eth1, weight 1
```

## 5.3 Anycast Gateway と NAT

**Anycast Gateway**: セグメントのブリッジは全リーフで同じ MAC (`aa:bb:cc:00:00:01`) と IP を持ち、
VXLAN ポートは `neigh_suppress on` で ARP/ND を EVPN の対応表から応答します。

**NAT**: leaf1 が `red` から `shared` への通信を `203.0.113.100` に変換します。

```
leaf1: nft table inet vpc_nat / chain postrouting / snat to 203.0.113.100
       vrf-shared に 203.0.113.100/32 (EVPN で広告)
leaf2: br10040 / vx10040 で proxy_arp=1 (変換後アドレスの ARP に応答)
```

`203.0.113.100` は leaf2 の共有セグメント上では「l3mdev 経由で別ノードにあるアドレス」なので、
proxy ARP が無いとホストの ARP が解決できず返りません。

## 5.4 サービス VIP (XDP DNAT)

leaf2 の nginx が `10.50.50.100:80` の VIP を受けます。

```
client1 (10.10.10.10) --> leaf1 (vrf-red) --> L3VNI 20010 --> leaf2 vx20010
  XDP (xdp_dnat): dst 10.50.50.100:80 -> 10.99.0.2:8080
  --> vrf-red --> svc0 (veth) --> [netns svc] svc1 --> nginx :8080
  <-- nginx 応答 (src 10.99.0.2:8080)
  XDP (xdp_rev_dnat on svc0): src -> 10.50.50.100:80
  --> vrf-red --> vx20010 --> leaf1 --> client1
```

VIP は leaf2 の `vrf-red` に `/32` で置き、EVPN の Type-5 で広告するので、どのリーフからでも leaf2 に届きます。
`accept_local` とバックエンド側の TX チェックサムオフロード無効化が前提です。

## 6. パケットの流れ

### 6.1 同一セグメント (L2 ストレッチ): client1 → client2

宛先 `10.10.10.11` は同一サブネットなので、client1 は client2 の MAC を直接 ARP します。

1. client1 が eth1 に **VLAN 110** タグ付きフレームを送出
2. leaf1 `eth2.110` → `br10010`
3. `vx10010` でカプセル化 (**VNI 10010**)、UDP/4789 で 10.0.0.12 へ
4. leaf2 `vx10010` でデカプセル → `br10010`
5. `eth2.120` から **VLAN 120** タグ付きで client2 へ

VLAN の付け替えはブリッジと VLAN サブインターフェースで行われ、VNI は両ノードで共通です。

### 6.2 VPC 内ルーティング (L3VNI): client1 → 10.20.20.11

`10.20.20.0/24` は client1 に接続されていないため、デフォルトルート経由でルーティングされます。

1. client1 はゲートウェイ 10.10.10.1 を ARP → **anycast MAC aa:bb:cc:00:00:01** を返す (どちらのリーフでも同じ)
2. フレームは VLAN 110 で leaf1 に到着 → `br10010` → 宛先 MAC が自分の anycast MAC なので **vrf-red でルーティング**
3. leaf1 の vrf-red には、leaf2 が Type-5 で広告した `10.20.20.0/24` が入っている

   ```
   10.20.20.0/24 nhid 38 via 10.0.0.12 dev br20010 proto bgp metric 20 onlink
   ```

4. **L3VNI 20010** でカプセル化して leaf2 へ (宛先 MAC は leaf2 の RMAC)
5. leaf2 `vx20010` → `br20010` (vrf-red) → RMAC 宛なのでルーティング → `br10011`
6. `eth2.220` から VLAN 220 で client2 へ

戻りは `10.10.10.10` が client2 に直接接続されているため、6.1 と同じ L2 パスを通ります。

### 6.3 共有セグメントへの到達: client1 → 203.0.113.11

1. client1 は 10.10.10.1 (anycast GW) に送り、leaf1 の vrf-red でルーティング
2. leaf1 の vrf-red には `203.0.113.0/24 dev vrf-shared` があるため、**vrf-shared の表で引き直す**
3. vrf-shared には leaf2 から Type-5 で届いた `203.0.113.0/24 via 10.0.0.12 dev br20030` がある
4. **共有 VPC の L3VNI 20030** でカプセル化して leaf2 へ
5. leaf2 の vrf-shared で `br10040` → `eth2.530` → client2 (203.0.113.11)

戻りは client2 から 10.10.10.10 が直接接続 (eth1.120) なので、red/web の L2 パスで戻ります。

### 6.4 使われる EVPN ルート

| タイプ | 用途 | 広告元 |
| --- | --- | --- |
| Type-2 (MAC/IP) | MAC 学習, anycast GW の MAC/IP | 各 VTEP (`advertise-all-vni` / `advertise-svi-ip`) |
| Type-3 (IMET) | BUM のヘッドエンドレプリケーション | 各 VTEP (`advertise-all-vni`) |
| Type-5 (Prefix) | セグメントサブネットの広告 | VRF の BGP インスタンス (`advertise ipv4 unicast` + `redistribute connected`) |

## 7. ラボ実装との対応

論理設計は同じで、アンダーレイのアドレスだけが実行環境で異なります。

| 項目 | containerlab (`test/spec/lab.json`) | docker (`test/spec/docker-lab.json`) |
| --- | --- | --- |
| アンダーレイ | eth1 leaf1 10.0.0.0/31, leaf2 10.0.0.1/31 | `vpc-underlay` 10.255.0.0/24, leaf1 10.255.0.2, leaf2 10.255.0.3 |
| トランク | eth2 (veth) | `vpc-c1` / `vpc-c2` ネットワーク |
| 管理 | containerlab の mgmt | `vpc-mgmt` 10.255.255.0/24 (eth0 を占有) |
| MTU | 1500 (VXLAN で 1450) | アンダーレイを 1550 にして VXLAN 後 1500 を確保 |
| 必要権限 | root (CAP_NET_ADMIN) | docker API のみ |

docker バックエンドで `.1` を避けているのは、docker が各ネットワークの先頭アドレスを bridge インターフェースに予約するためです。

## 8. 動作確認 (実測出力)

docker バックエンド (FRR 10.0.1) で実際に採取した出力です。FRR 10.7.1 (containerlab) では `show evpn vni` の列が増えます (後述)。

```
leaf1# show isis neighbor
Area UNDERLAY:
  System Id           Interface   L  State        Holdtime SNPA
 98d68cacb496        eth1        2  Up            28       2020.2020.2020
```

```
leaf1# show evpn vni
VNI        Type VxLAN IF              # MACs   # ARPs   # Remote VTEPs  Tenant VRF
10010      L2   vx10010               3        3        1               vrf-red
10030      L2   vx10030               3        2        1               vrf-blue
20020      L3   vx20020               0        0        n/a             vrf-blue
20010      L3   vx20010               1        1        n/a             vrf-red
```

```
leaf1# ip route show vrf vrf-red
10.10.10.0/24 dev br10010 proto kernel scope link src 10.10.10.1
10.20.20.0/24 nhid 38 via 10.0.0.12 dev br20010 proto bgp metric 20 onlink
10.20.20.11   nhid 38 via 10.0.0.12 dev br20010 proto bgp metric 20 onlink
```

FRR 10.7.1 では `show evpn vni` の末尾に `VLAN` と `BRIDGE` の列が増えます。ライブラリはどちらの形式も解釈します。

```
VNI        Type VxLAN IF              # MACs   # ARPs   # Remote VTEPs  Tenant VRF      VLAN       BRIDGE
10010      L2   vx10010               1        1        0               vrf-red         1          br10010
10030      L2   vx10030               1        1        0               vrf-blue        1          br10030
20020      L3   vx20020               0        0        n/a             vrf-blue        1          br20020
20010      L3   vx20010               0        0        n/a             vrf-red         1          br20010
```

- `show isis neighbor` の System Id 列は、ホスト名が広告されている場合はホスト名になります (docker バックエンドではコンテナ ID、containerlab ではノード名)
- L2VNI の `# Remote VTEPs` が 1 なら、対向リーフの VTEP を学習済み = ヘッドエンドレプリケーション可能
- L3VNI の行の `Tenant VRF` が想定どおりであることが、`vrf <name>` / `vni <L3VNI>` が効いている証拠

## 9. 構成を変えたいとき

`test/spec/lab.json` (と docker 版) を編集して再適用するだけです。

- セグメント追加 → `vpcs[].segments[]` に `name` / `l2vni` / `subnet` / `gateway` / `vlans` / `ports` を追加
  - 新しい L2VNI はファブリック全体で一意にする
  - ノードごとの VLAN は、そのノードで既に使っている VLAN と重複させない
- ノード追加 → `fabric.nodes[]` に `name` / `loopback` / `uplinks[]` を追加し、既存ノード側の `uplinks` と `peer_node` を相互に設定
- 確認 → `vpcctl validate` と `vpcctl plan --node <name>` で差分を見てから `apply`

```
$ vpcctl validate --spec test/spec/lab.json
$ vpcctl plan     --spec test/spec/lab.json --node leaf1
$ vpcctl apply    --spec test/spec/lab.json --node leaf1
```
