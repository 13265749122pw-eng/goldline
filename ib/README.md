# IB 反佣系统设计

黄金 CRM 平台的 IB (Introducing Broker，介绍经纪人) 端：从交易服务器拿到客户的成交，按 IB 关系和返佣方案算出每一层 IB 应得的佣金，经过风控、冷静期后入账到 IB 钱包，再由 IB 提现或转入自己的交易账户。

表结构的完整 DDL 在 [`schema.sql`](schema.sql) (PostgreSQL 15+)。

## 目录

1. [前提和术语](#1-前提和术语)
2. [设计原则](#2-设计原则)
3. [系统架构](#3-系统架构)
4. [用户订单获取](#4-用户订单获取)
5. [IB 关系模型](#5-ib-关系模型)
6. [返佣方案和计算](#6-返佣方案和计算)
7. [风控](#7-风控)
8. [账本、结算和出金](#8-账本结算和出金)
9. [数据表](#9-数据表)
10. [重算、冲正和对账](#10-重算冲正和对账)
11. [非功能要求](#11-非功能要求)
12. [监控告警](#12-监控告警)
13. [上线清单和边界情况](#13-上线清单和边界情况)

---

## 1. 前提和术语

**前提** (和实际不符时，改对应章节):

- 交易服务器是 **MetaTrader 5**，可能有多台 (正式、模拟、不同牌照)，通过 **Manager API** 接入。MT4 的接法相同，字段名不同。
- 返佣币种统一是 **USD**；客户账户可以是其他币种 (USC 美分账户、EUR 等)，按成交时的汇率换算。
- 账户以 **对冲模式 (hedging)** 为主；净额模式 (netting) 的特殊处理见 4.5。
- 推荐技术栈: Go 服务 + PostgreSQL (业务库和账本) + Kafka (事件) + Redis (缓存、锁) + ClickHouse (报表，可选)。

| 术语 | 含义 |
|---|---|
| IB | 介绍客户来开户交易、按客户交易量拿返佣的代理。可以有多层：总代 → 一级 → 二级 … |
| 直属客户 | 直接绑定在某个 IB 名下的交易账户 |
| 上级链 (chain) | 从直属 IB 一路往上到顶层 IB 的路径 |
| Login | MT5 交易账户号，和 `server_id` 一起才唯一 |
| Deal | MT5 的成交记录 (一笔订单可以有多笔成交)。返佣以 deal 为单位计算 |
| Position | MT5 持仓，`PositionID` 把开仓和平仓的 deal 关联起来 |
| 手 (lot) | MT5 的 `Volume` 单位是 1/10000 手 (`VolumeExt` 是 1/10^8 手) |
| 返佣 (rebate) | 平台从点差加价或手续费收入里分给 IB 的钱 |
| 级差 | 上级拿 "自己的返佣标准 − 下级的返佣标准" 的差额 |

## 2. 设计原则

这几条决定了后面所有的表和流程，也是生产事故最常出在的地方:

1. **金额只追加，不修改。** 返佣明细和账本分录一经写入不再 UPDATE 金额。成交被撤销、规则算错，都用 **冲正分录 + 新分录** 修正。任何时候都能回答 "这笔钱是怎么来的"。
2. **全链路幂等。** 同一笔成交无论被推送、重放、对账补回几次，返佣只算一次。靠数据库唯一约束保证，不靠 "先查后写"。
3. **按成交时刻的快照计算。** IB 关系、返佣方案、汇率都会变；计算用的是 **成交时刻生效** 的那个版本，并把用到的版本号和整条上级链写进返佣明细。事后调整关系不影响历史。
4. **钱包余额由账本推导。** 余额 = 分录的累加，`ledger_account.balance` 只是带版本号的缓存，可以随时从分录重建校验。
5. **先冷静期再可提现。** 返佣先进 "待确认"，过了风控和冷静期才转 "可提现"，给成交撤销、刷单审核留出时间。
6. **金额用定点小数。** 数据库 `NUMERIC(24,8)`，代码里用 decimal 库，禁止 float。

## 3. 系统架构

```mermaid
flowchart LR
    subgraph MT5["MT5 交易服务器 (多台)"]
        S1[(Server A)]
        S2[(Server B)]
    end

    subgraph Ingest["成交采集"]
        GW[MT5 Gateway<br/>Manager API 连接<br/>DealSink 实时推送]
        REC[Reconciler<br/>按时间窗口补拉/对账]
    end

    K1{{Kafka<br/>mt5.deal.raw}}
    NORM[Deal Normalizer<br/>标准化 / 去重 / 入库]
    K2{{Kafka<br/>deal.normalized}}

    ENGINE[Rebate Engine<br/>解析上级链 + 方案<br/>生成返佣明细]
    RISK[Risk Service<br/>持仓时间/点数/对冲/刷单]
    LEDGER[Ledger<br/>复式记账]
    SETTLE[Settlement<br/>冷静期 / 结算批次]
    PAY[Payout<br/>提现审核 / 入金 MT5]

    API[IB Portal API<br/>Admin API]
    RPT[(ClickHouse<br/>报表)]
    PG[(PostgreSQL)]

    S1 & S2 --> GW --> K1
    S1 & S2 --> REC --> K1
    K1 --> NORM --> PG
    NORM --> K2 --> ENGINE
    ENGINE <--> RISK
    ENGINE --> LEDGER --> PG
    SETTLE --> LEDGER
    PAY --> LEDGER
    PAY -- 余额入金 --> S1
    PG -- CDC/outbox --> RPT
    API --> PG
    API --> RPT
```

### 3.1 服务划分

| 服务 | 职责 | 状态 | 扩展方式 |
|---|---|---|---|
| **MT5 Gateway** | 每台 MT5 一个 Manager 连接，订阅 deal 的增删改事件，原样发到 Kafka | 有 (连接)，每台服务器一主一备，用 Redis 锁选主 | 按服务器 |
| **Reconciler** | 定时按时间窗口拉取成交，补上推送漏掉的，并对比条数和手数 | 无 | 单实例定时任务 |
| **Deal Normalizer** | 把原始 deal 转成统一结构、单位换算、算持仓时间、写 `trade_deal`，唯一约束去重 | 无 | 按 Kafka 分区 |
| **Rebate Engine** | 对每笔可返佣的成交：找账户绑定 → 上级链 → 方案规则 → 算出每层金额 → 写返佣明细 + 账本 (同一事务) | 无 | 按 Kafka 分区 (key = server_id:login) |
| **Risk Service** | 实时规则 (同步调用) + 离线规则 (定时扫描)，产生风控标记，冻结或作废返佣 | 无 | 水平扩展 |
| **Ledger** | 复式记账库，提供 "记一笔分录" 的唯一入口，保证借贷平衡 | 数据库 | 库内事务 |
| **Settlement** | 每天把过了冷静期的返佣从 "待确认" 转到 "可提现"，生成结算批次和 IB 对账单 | 无 | 单实例定时任务 |
| **Payout** | IB 提现、转入 MT5 账户；审核流；调用 MT5 入金；失败重试 | 有 (状态机) | 单实例 + 幂等 |
| **IB Portal / Admin API** | IB 看客户、交易量、返佣、报表、发展下级、设下级返佣；运营配置方案、审核 | 无 | 水平扩展 |

Rebate Engine 和 Ledger 在实现上可以是同一个进程的两个模块 (返佣明细和分录必须在同一个数据库事务里写)，逻辑上分开。

### 3.2 一笔成交的完整流程

```mermaid
sequenceDiagram
    participant MT5
    participant GW as Gateway
    participant N as Normalizer
    participant E as Rebate Engine
    participant R as Risk
    participant DB as PostgreSQL
    participant S as Settlement

    MT5->>GW: OnDealAdd(deal 8812345, OUT, 1.00 手 XAUUSD)
    GW->>N: Kafka mt5.deal.raw
    N->>DB: INSERT trade_deal_key ON CONFLICT DO NOTHING → INSERT trade_deal
    N->>E: Kafka deal.normalized
    E->>DB: 查绑定 (成交时刻) → IB-L2，上级链 L2→L1→Master
    E->>DB: 查各层方案版本和规则
    E->>R: 实时规则 (持仓 25 秒 < 60 秒?)
    R-->>E: 通过 / 冻结 / 不返
    E->>DB: 事务: INSERT rebate_entry × 3 (唯一约束防重)<br/>+ 账本分录 (平台返佣支出 → 各 IB 待确认)
    Note over S: T+N 冷静期后
    S->>DB: 待确认 → 可提现 (分录)，更新 rebate_entry 状态
```

### 3.3 为什么用 Kafka

- Gateway 只负责 "不丢"，不做任何业务判断，MT5 推送再快也不会被下游拖慢；
- 下游出 bug 时可以按 offset **重放**，配合幂等不会重复算钱；
- 按 `server_id:login` 分区，同一账户的成交有序 (开仓先于平仓)。

量不大时 (每天几十万笔以内) 可以用 PostgreSQL 的 outbox 表 + 轮询代替 Kafka，设计不变。

## 4. 用户订单获取

### 4.1 数据源对比

| 方式 | 实时性 | 可靠性 | 说明 |
|---|---|---|---|
| **Manager API DealSink** (`IMTDealSink::OnDealAdd/OnDealUpdate/OnDealDelete`) | 毫秒级 | 断线期间会漏 | **主通道** |
| **Manager API 按时间拉取** (`DealRequest(login/group, from, to)`) | 分钟级 | 高 | **对账和补漏** |
| MT5 Web API (`/api/deal/get_batch`) | 轮询 | 中 | 没有 Manager API 权限时的替代 |
| MT5 Server Plugin | 毫秒级 | 高 | 要装在交易服务器上，运维成本高，一般不用 |

**结论: 推送 + 定时对账双通道。** 推送保证实时，对账保证完整；两条路的数据都进同一个去重入口。

Manager API 是 C++/.NET 的 DLL，Gateway 通常用 C# 或 C++ 写一个薄桥，只做 "收到 deal → 序列化成 JSON → 发 Kafka"，业务逻辑全部放在 Go 服务里。

### 4.2 要采集的字段

| MT5 字段 | 存到 `trade_deal` | 说明 |
|---|---|---|
| `Deal` | `deal_ticket` | 和 `server_id` 组成唯一键 |
| `Login` | `login` | |
| `Order` | `order_ticket` | |
| `PositionID` | `position_id` | 关联开仓和平仓 |
| `Action` | `action` | 0 BUY, 1 SELL；≥2 是入金、信用、调整等，**不参与返佣** |
| `Entry` | `entry` | 0 IN 开仓, 1 OUT 平仓, 2 INOUT 反手, 3 OUT_BY 对锁平仓 |
| `Symbol` | `symbol` | 带后缀 (如 `XAUUSD.r`)，用品种映射表归一 |
| `Volume` / `VolumeExt` | `volume_lots` | 换算成手: `VolumeExt / 1e8` |
| `ContractSize` | `contract_size` | 黄金一般是 100 盎司/手 |
| `Price` | `price` | |
| `Profit` / `Commission` / `Fee` / `Storage` | 同名 | 账户币种 |
| `TimeMsc` | `deal_time_server` | MT5 服务器时间 (毫秒) |
| — | `deal_time_utc` | 按服务器时区换算 (注意夏令时) |
| `Reason` | `reason` | 0 客户端, 1 手机, 3 EA, 4 止损, 5 止盈, 6 强平 … |
| `Dealer` | `dealer` | 非 0 表示交易员手动操作，风控关注 |
| `Comment` / `ExternalID` | 同名 | |

外加账户层面的: `group` (决定账户类型和点差加价)、`currency`，在账户同步时更新到 `trading_account`。

### 4.3 什么成交算返佣

```
可返佣 = action ∈ {BUY, SELL}
      AND entry ∈ {OUT, OUT_BY, INOUT(的平仓部分)}
      AND 账户所在 group 已映射到账户类型，且该类型允许返佣
      AND 账户不是测试/内部/IB 自己被排除的账户
      AND 品种在某个返佣品种组里
```

**按平仓计算，不按开仓。** 理由:
- 平仓时才知道持仓时间、盈亏，风控 (最短持仓时间、最小价格变动) 才能判断；
- 开了不平的单子不产生完整的点差收益，不应提前给钱。

一个持仓分多次平仓，每笔平仓 deal 各自按自己的手数算，总和等于持仓手数，不会多算。

如果业务要求 "开仓和平仓各算一半" 或 "按开仓算"，只要改 4.3 的过滤条件和 `volume_lots` 的取法，表结构不变。

### 4.4 持仓时间的计算

平仓 deal 本身没有开仓时间。Normalizer 在写入平仓 deal 时:

1. 查同一 `(server_id, position_id)` 的 IN 成交，取最早一笔的时间作为开仓时间；
2. 查不到 (开仓发生在系统上线前，或开仓 deal 还没到): 调 Manager API 查该持仓的历史；还查不到就标记 `open_time_unknown`，返佣进 "人工复核"；
3. 写入 `trade_deal.position_open_time` 和 `hold_seconds`。

同一账户的成交按 `server_id:login` 分区保证有序，所以 "平仓先于开仓到达" 只在对账补漏时出现，由第 2 步兜底。

### 4.5 净额模式 (netting) 的 INOUT

净额账户里，持仓 1 手多单时下 1.5 手卖单，MT5 只产生一笔 `INOUT` 1.5 手：其中 1 手是平仓，0.5 手是新开仓。平仓部分的手数 = 成交前的持仓量，需要 Normalizer 维护该账户各品种的净持仓 (`position_state` 缓存，可从 deal 重建)。对冲模式没有这个问题。

### 4.6 成交被修改或删除

交易员可能在 MT5 里修改或删除成交 (纠错、取消异常价格的成交)。

- `OnDealUpdate`: 关键字段 (手数、品种、价格、entry) 变化时，按 "冲正旧明细 + 按新数据重算"；只改了备注等字段就只更新 `trade_deal`。
- `OnDealDelete`: 冲正该 deal 已产生的全部返佣，`trade_deal.status = DELETED`。
- 已经提现的返佣被冲正后，IB 钱包可能变负，见 8.4。

### 4.7 断线、补漏和对账

```
每台服务器一条 checkpoint: deal_ingest_checkpoint(server_id, last_deal_time, last_deal_ticket)

Reconciler 每 5 分钟:
  窗口 = [checkpoint - 30 分钟, now - 1 分钟]     # 往回重叠 30 分钟，覆盖延迟写入
  按 group 分批 DealRequest(窗口)
  逐条发到 mt5.deal.raw (Normalizer 唯一约束会去掉已有的)
  统计 MT5 侧 vs 库里的 条数 / 手数，差异写 reconcile_report 并告警

每天 T+1 凌晨:
  对前一天全量做一次 条数/手数/佣金 三方核对 (MT5 / trade_deal / rebate_entry)
```

Gateway 重连后先补拉断线期间的窗口，再恢复推送。

### 4.8 时区

- MT5 服务器时间通常是 UTC+2/UTC+3 (随美国夏令时切换)，**库里所有时间字段都存 UTC** (`timestamptz`)，另存一份原始的服务器毫秒时间便于和 MT5 对数。
- "每天/每周/每月" 的结算口径用配置的时区 (例如 UTC+8 或服务器时间)，在 `settlement_batch` 上记录用的是哪个时区。

## 5. IB 关系模型

### 5.1 两层关系

1. **IB 之间的树**: 每个 IB 有一个上级 (`parent_ib_id`)，顶层 IB 的上级为空。
2. **交易账户归属**: 每个 MT5 账户在任意时刻最多绑定一个直属 IB。

### 5.2 IB 树用闭包表

`ib_closure(ancestor_id, descendant_id, depth)` 存每一对 "祖先-后代" 关系：

- 查某个 IB 的整条上级链: `WHERE descendant_id = ? ORDER BY depth` —— 一次查询，不用递归；
- 查某个 IB 的全部下级 (报表、团队业绩): `WHERE ancestor_id = ?`；
- 插入新 IB: 复制上级的所有祖先行，depth + 1，再加一行自己到自己 (depth 0)。

### 5.3 关系必须带生效时间

IB 转移上级、客户换 IB 都会发生，而返佣要按 **成交时刻** 的关系计算:

- `account_ib_binding(login, ib_id, valid_from, valid_to)`: 账户归属的历史，任意时刻不重叠 (用 PostgreSQL 的 `EXCLUDE` 约束保证)；
- `ib_parent_history(ib_id, parent_ib_id, valid_from, valid_to)`: IB 上级变更历史；
- 闭包表只代表 **当前** 树，用于报表和权限；**计算返佣时** 用成交时刻在 `ib_parent_history` 上逐级往上走 (层数有上限，通常 ≤ 10 层，有缓存)，并把得到的整条链快照写进 `rebate_entry.chain_snapshot`。

转移上级一般只对 **之后** 的成交生效；如果运营要求追溯，走第 10 节的重算流程。

### 5.4 关系变更规则

- 禁止形成环 (新上级不能是自己的后代: 查闭包表)；
- 下级的返佣标准不能高于上级 (级差模式，见 6.3)；
- 变更走审批，写 `audit_log`；
- IB 被冻结: 名下的成交照常记录，但返佣状态直接为 `FROZEN`，解冻后统一处理。

## 6. 返佣方案和计算

### 6.1 三种返佣基数

| 类型 | 公式 (每笔平仓) | 适用 |
|---|---|---|
| **按手固定** `PER_LOT` | `手数 × 每手金额` | 最常见，例如黄金 8 USD/手 |
| **点差分成** `SPREAD_SHARE` | `手数 × 合约大小 × 加价点数 × 点值 × 分成比例` | 标准账户 (平台靠点差加价赚钱) |
| **手续费分成** `COMMISSION_SHARE` | `|成交手续费| × 分成比例` | ECN/RAW 账户 (平台收手续费) |

点差分成用的是 **平台在该账户组上配置的加价点数** (`symbol_markup`)，而不是成交时的市场点差。市场点差 MT5 成交记录里没有，而且平台真正赚到的只有加价部分。

### 6.2 方案的结构

```
rebate_plan            方案 (名字、模式: 级差 / 按层固定)
 └ rebate_plan_version 版本 (生效时间；改方案 = 发新版本，旧版本不改)
    └ rebate_rule      规则行: 账户类型 × 品种组 × 层级 → 类型 + 数值
ib_plan_assignment     IB 用哪个方案 (带生效时间)，以及该 IB 自己的标准
```

规则匹配按 **最具体优先**: (账户类型, 品种, 层级) > (账户类型, 品种组, 层级) > (全部账户类型, 品种组) > 默认。匹配不到规则 = 不返，并计数告警 (常见原因是新上线了品种但没配)。

### 6.3 多层计算: 两种模式

**级差模式 (`DIFF`)** —— 每个 IB 有自己的标准，上级拿差额:

```
链: 客户 → L2 (标准 7 USD/手) → L1 (10) → Master (12)
客户平仓 1 手:
  L2     = 7
  L1     = 10 - 7 = 3
  Master = 12 - 10 = 2
  合计   = 12 (= 最上层的标准)
```

约束: 下级标准 ≤ 上级标准 (设置时校验)；如果因历史原因出现倒挂，差额按 0 算，不扣上级的钱，并告警。

**按层固定模式 (`LEVEL`)** —— 方案直接规定第几层拿多少:

```
第 1 层 (直属) 6 USD/手，第 2 层 2，第 3 层 1，第 4 层起 0
```

### 6.4 总额上限

一笔成交给所有 IB 的返佣合计不能超过平台从这笔成交里赚的钱的某个比例 (`max_payout_ratio`，例如 90%):

```
收入 = 点差加价收入 + 平台收取的手续费
上限 = 收入 × max_payout_ratio
合计 > 上限 时: 从最上层开始削减，直到合计 = 上限，被削减的写 capped_amount
```

防止配置错误 (多打一个 0) 把公司的钱发出去。收入算不出来的账户类型 (例如零点差零手续费的推广账户) 必须显式配置 "不设上限" 或 "不返佣"。

### 6.5 币种和精度

- 先在账户币种下算，再按成交时刻的汇率 (`fx_rate`，取成交时间之前最近一条) 换成 USD；美分账户 (USC) 先除以 100；
- 每笔明细保留 8 位小数，不在明细上四舍五入；
- 结算时按 IB 汇总后再舍入到 2 位 (USD 分)，舍入差额记到平台的 "舍入差" 科目，保证账本平衡。

### 6.6 计算伪代码

```go
func (e *Engine) Process(ctx context.Context, d NormalizedDeal) error {
    if !d.Rebatable() { return e.markSkipped(d, reasonOf(d)) }

    return e.db.Tx(ctx, func(tx Tx) error {
        b, ok := tx.BindingAt(d.ServerID, d.Login, d.DealTimeUTC)
        if !ok { return tx.MarkSkipped(d, "NO_IB") }

        chain := tx.ChainAt(b.IBID, d.DealTimeUTC)          // [直属, 上级, ...]
        acct  := tx.AccountTypeAt(d.ServerID, d.Group)
        rate  := tx.FXRateAt(d.Currency, "USD", d.DealTimeUTC)
        income := e.income(d, acct, rate)                    // 点差加价 + 手续费

        lines := make([]Line, 0, len(chain))
        prevStd := decimal.Zero
        for level, ib := range chain {
            asg  := tx.PlanAt(ib.ID, d.DealTimeUTC)
            rule := asg.Version.Match(acct, d.Symbol, level+1)
            std  := rule.Amount(d, rate)                     // 该 IB 的标准，USD
            amt  := std
            if asg.Version.Mode == DIFF { amt = decimal.Max(std.Sub(prevStd), decimal.Zero); prevStd = decimal.Max(std, prevStd) }
            lines = append(lines, Line{IB: ib, Level: level + 1, Rule: rule, Amount: amt})
        }
        lines = applyCap(lines, income, acct.MaxPayoutRatio)

        verdict := e.risk.Check(ctx, d, chain)               // PASS / HOLD / REJECT
        for _, l := range lines {
            id, inserted := tx.InsertRebateEntry(d, l, chain, verdict) // 唯一约束 (deal, ib, kind)
            if !inserted { continue }                        // 重放: 已经算过
            if verdict != REJECT && l.Amount.IsPositive() {
                tx.Post(Journal{                             // 复式记账
                    Ref: id,
                    Lines: []Posting{
                        {Account: "PLATFORM:REBATE_EXPENSE", Debit: l.Amount},
                        {Account: ibAccount(l.IB, statusAccount(verdict)), Credit: l.Amount},
                    },
                })
            }
        }
        return tx.MarkProcessed(d)
    })
}
```

## 7. 风控

### 7.1 实时规则 (计算返佣时同步判断)

| 规则 | 默认 | 结果 |
|---|---|---|
| 持仓时间过短 | `hold_seconds < 60` | 不返 (`REJECT`) |
| 价格变动过小 | 开平仓价差 < N 点 (刷量特征) | 不返 |
| IB 本人账户 | 账户的实名用户 = IB 本人或其直系 IB 链上的人 | 按配置: 不返 / 只返上级 |
| 交易员操作 | `dealer != 0` 且非止损止盈 | 冻结人工复核 |
| 持仓开仓时间未知 | 见 4.4 | 冻结 |
| 单日手数突增 | 超过该账户 30 天日均的 K 倍 | 冻结 |

### 7.2 离线规则 (定时扫描，事后作废)

- **对敲**: 同一 IB 名下的不同账户，在相近时间对同一品种开出方向相反、手数相近的单 (一边亏一边赚，只为刷返佣)。按 (IB, 品种, 时间桶) 聚合找配对；
- **关联账户**: 同 IP、同设备指纹、同银行卡、同收款地址的多个账户分属不同 IB；
- **返佣超过客户亏损**: 某 IB 的客户整体长期盈利、但返佣很高 (可能和客户串通)；
- **剥头皮 EA 刷量**: 大量持仓时间在阈值附近的单子 (例如 61～70 秒)。

命中后产生 `risk_flag`；已在 "待确认" 的返佣转 "冻结"，复核确认后作废 (冲正) 或放行。已提现的走 8.4。

### 7.3 规则可配置

规则参数存在 `risk_rule` 表，带版本和生效时间，可按账户类型、IB 分组覆盖；`rebate_entry.risk_rule_version` 记录判断时用的版本。

## 8. 账本、结算和出金

### 8.1 账户科目

每个 IB 三个 (多币种时每个币种一套):

| 科目 | 含义 |
|---|---|
| `IB:{id}:PENDING` | 待确认: 已算出、在冷静期内 |
| `IB:{id}:AVAILABLE` | 可提现 |
| `IB:{id}:FROZEN` | 风控冻结 |

平台科目: `PLATFORM:REBATE_EXPENSE` (返佣支出)、`PLATFORM:PAYOUT_CLEARING` (出金在途)、`PLATFORM:ROUNDING` (舍入差)、`PLATFORM:RECEIVABLE_IB` (IB 欠款)。

每张凭证 (`ledger_journal`) 的分录 (`ledger_posting`) 借贷相等，由数据库触发器或 Ledger 模块在提交前校验。

### 8.2 返佣明细的状态

```mermaid
stateDiagram-v2
    [*] --> PENDING: 计算 (风控通过)
    [*] --> FROZEN: 计算 (风控待复核)
    [*] --> REJECTED: 计算 (风控不返)
    FROZEN --> PENDING: 复核放行
    FROZEN --> REVERSED: 复核作废
    PENDING --> CONFIRMED: 冷静期满 (结算批次)
    PENDING --> REVERSED: 成交删除/改单/重算
    CONFIRMED --> REVERSED: 事后风控/重算 (可能造成负余额)
    REJECTED --> [*]
    REVERSED --> [*]
    CONFIRMED --> [*]
```

状态变化都伴随账本分录，例如 `PENDING → CONFIRMED`: 借 `IB:PENDING`，贷 `IB:AVAILABLE`。

### 8.3 结算

- 冷静期按方案配置，例如 T+1 或 "每周一结算上周"；
- Settlement 每天按配置时区运行: 选出 `status = PENDING AND settle_after <= now` 的明细 → 按 IB 汇总 → 一个 `settlement_batch` + 每个 IB 一条 `settlement_item` → 一张凭证 → 明细批量改为 `CONFIRMED`。整个批次在一个事务里，或者按 IB 分片、每片一个事务，批次记录每片的完成状态以便断点续跑；
- 生成 IB 对账单 (该周期的手数、各层返佣、冲正、期初期末余额)。

### 8.4 出金和负余额

**提现方式:**
1. 转入 IB 自己的 MT5 账户: Payout 调 Manager API `DealerBalance` 入金。**幂等关键**: 入金备注带唯一单号 (`IB-PAYOUT-{payout_id}`)，调用前先查 MT5 是否已有该备注的 balance deal，有则直接视为成功；
2. 提现到银行卡/USDT: 走 CRM 现有的出金通道和审核流。

**状态机:** `REQUESTED → APPROVED → PROCESSING → SUCCEEDED / FAILED`。申请时就把金额从 `AVAILABLE` 转到 `PLATFORM:PAYOUT_CLEARING` (冻结)，失败退回，成功后从在途科目结转。

**负余额:** 已提现的返佣被冲正时，`AVAILABLE` 可能变负。处理方式 (配置):
- 默认: 允许负数，记为 IB 欠款，后续返佣先抵扣；负余额期间禁止提现；
- 严重违规: 冻结 IB 账户，转人工追款。

## 9. 数据表

完整 DDL 见 [`schema.sql`](schema.sql)，这里列每张表的用途和关键约束。

### 9.1 基础数据

| 表 | 用途 | 关键约束 / 索引 |
|---|---|---|
| `mt_server` | MT5 服务器: 名称、时区、环境 (live/demo) | |
| `crm_user` | CRM 用户 (实名主体)。CRM 已有用户表时直接引用 | |
| `trading_account` | MT5 账户: server + login、所属用户、group、币种、账户类型 | `UNIQUE (server_id, login)` |
| `account_type` | 账户类型 (标准/ECN/美分 …)，返佣上限比例，是否可返佣 | |
| `mt_group_mapping` | MT5 group → 账户类型 (支持通配符，按优先级匹配) | |
| `symbol` / `symbol_group` / `symbol_group_member` | 品种归一 (`XAUUSD.r` → `XAUUSD`)、合约大小、点值；品种组 (黄金、白银、外汇主要 …) | `UNIQUE (server_id, mt_symbol)` |
| `symbol_markup` | 各账户类型在各品种上的点差加价点数 (带生效时间)，点差分成用 | |
| `fx_rate` | 汇率 (币种对、时间、汇率) | `(base, quote, ts DESC)` |

### 9.2 IB 关系

| 表 | 用途 | 关键约束 |
|---|---|---|
| `ib` | IB 主体: 关联 `crm_user`、当前上级、推荐码、状态 | 推荐码唯一 |
| `ib_closure` | 当前树的闭包表 | `PK (ancestor_id, descendant_id)` |
| `ib_parent_history` | 上级变更历史 (生效时间) | `EXCLUDE` 同一 IB 时间段不重叠 |
| `account_ib_binding` | 账户 → 直属 IB 的历史 | `EXCLUDE` 同一账户时间段不重叠 |

### 9.3 返佣方案

| 表 | 用途 | 关键约束 |
|---|---|---|
| `rebate_plan` | 方案，模式 DIFF / LEVEL | |
| `rebate_plan_version` | 方案版本，发布后不可改 | `UNIQUE (plan_id, version)` |
| `rebate_rule` | 规则行: 账户类型 × 品种组/品种 × 层级 → 类型和数值 | 同一版本内匹配键唯一 |
| `ib_plan_assignment` | IB 用的方案版本 + 自己的标准 (级差用)，带生效时间 | `EXCLUDE` 时间段不重叠 |

### 9.4 成交

| 表 | 用途 | 关键约束 |
|---|---|---|
| `trade_deal` | 标准化后的成交，**按月分区**。`closed_lots` 是平仓手数 (INOUT 只算平仓部分) | `PK (server_id, deal_ticket, deal_time_utc)` |
| `trade_deal_key` | 跨分区去重的小表 | `PK (server_id, deal_ticket)` |
| `deal_ingest_checkpoint` | 每台服务器的采集位置 | `PK server_id` |
| `reconcile_report` | 对账结果 (窗口、MT5 侧和库里的条数/手数、差异) | |

`trade_deal` 是增长最快的表 (每天几十万到几百万行)，按 `deal_time_utc` 月分区。分区表的唯一约束必须包含分区键，单靠它挡不住 "同一 deal 换了时间又来一次"，所以 Normalizer 在同一事务里先 `INSERT INTO trade_deal_key ... ON CONFLICT DO NOTHING`，插入成功才写 `trade_deal`。

### 9.5 返佣和风控

| 表 | 用途 | 关键约束 |
|---|---|---|
| `rebate_entry` | 返佣明细: 一笔成交 × 一个受益 IB × 类型 (正常/冲正) 一行。存基数、规则、版本、上级链快照、汇率、金额、状态 | `UNIQUE (server_id, deal_ticket, ib_id, entry_kind, revision, deal_time_utc)`，**按月分区** (分区键是成交时间，同一成交的明细永远落在同一分区) |
| `ib_daily_stat` | 按 (IB, 日, 品种组, 层级) 预聚合的手数和返佣，IB 后台报表读它 | `PK (ib_id, stat_date, symbol_group_id, level)` |
| `risk_rule` | 风控规则参数 (带版本) | |
| `risk_flag` | 风控命中记录 (对象、规则、证据 JSON、处理结果) | |

### 9.6 账本、结算、出金

| 表 | 用途 | 关键约束 |
|---|---|---|
| `ledger_account` | 科目 (IB 三个 + 平台科目)，余额缓存 + 乐观锁版本号 | `UNIQUE (owner_type, owner_id, kind, currency)` |
| `ledger_journal` | 凭证头: 业务类型、业务引用、幂等键 | `UNIQUE (idempotency_key)` |
| `ledger_posting` | 分录行: 科目、借/贷金额 | 凭证内借贷平衡 (触发器校验) |
| `settlement_batch` / `settlement_item` | 结算批次、每个 IB 的汇总 | 同一周期同一 IB 唯一 |
| `payout` | 提现/转账单，状态机，外部引用 (MT5 balance deal ticket) | `UNIQUE (idempotency_key)` |

### 9.7 通用

| 表 | 用途 |
|---|---|
| `recalc_job` | 批量重算任务: 范围、原因、干跑结果、审批、进度 (见 10.2) |
| `outbox_event` | 事务性发件箱: 业务事务里写入，异步发 Kafka (通知、报表同步) |
| `audit_log` | 所有配置和人工操作: 谁、何时、改了什么 (前后值 JSON) |

### 9.8 ER 关系

```mermaid
erDiagram
    crm_user ||--o{ trading_account : owns
    crm_user ||--o| ib : "is"
    ib ||--o{ ib : parent
    ib ||--o{ ib_closure : ancestor
    ib ||--o{ account_ib_binding : has
    trading_account ||--o{ account_ib_binding : "bound by"
    trading_account ||--o{ trade_deal : trades
    rebate_plan ||--o{ rebate_plan_version : versions
    rebate_plan_version ||--o{ rebate_rule : rules
    ib ||--o{ ib_plan_assignment : uses
    rebate_plan_version ||--o{ ib_plan_assignment : assigned
    trade_deal ||--o{ rebate_entry : produces
    ib ||--o{ rebate_entry : receives
    rebate_entry ||--o| ledger_journal : posts
    ledger_journal ||--|{ ledger_posting : lines
    ledger_account ||--o{ ledger_posting : on
    ib ||--o{ ledger_account : owns
    settlement_batch ||--|{ settlement_item : items
    ib ||--o{ payout : requests
```

## 10. 重算、冲正和对账

### 10.1 冲正 + 新增，而不是修改

`rebate_entry` 有 `revision` 字段。重算一笔成交:

1. 对该成交当前有效 (`revision` 最大且未冲正) 的每一行，插入一行 `entry_kind = REVERSAL`、金额取反、`reverses_entry_id` 指向原行，并做反向分录；原行状态改为 `REVERSED` (状态可以改，金额不改)；
2. 按新的关系/方案/规则计算，`revision + 1` 插入新行和分录。

### 10.2 批量重算

运营改错了方案、或追溯调整 IB 关系时:

```
1. 建 recalc_job: 范围 (时间段、IB 子树、账户)、原因、审批人
2. 干跑 (dry-run): 计算新旧差额，按 IB 出报表，不写账
3. 审批通过后执行: 分批 (每批 1000 笔成交) 做 10.1，job 记录进度，可断点续跑
4. 已结算/已提现的差额进入下一个结算周期 (负数从余额扣)
```

### 10.3 对账

| 对账 | 频率 | 内容 |
|---|---|---|
| MT5 ↔ `trade_deal` | 5 分钟 (窗口) + 每天全量 | 条数、手数、手续费 |
| `trade_deal` ↔ `rebate_entry` | 每天 | 每笔可返佣成交都有明细 (或有跳过原因) |
| `rebate_entry` ↔ 账本 | 每天 | 各状态金额合计 = 对应科目的发生额 |
| 账本自身 | 每小时 | 全部分录借贷平衡；`ledger_account.balance` = 分录累加 |
| 出金 ↔ MT5 / 支付通道 | 每天 | `SUCCEEDED` 的单子在 MT5/通道都能找到 |

差异写 `reconcile_report` 并告警，不自动修。

## 11. 非功能要求

**幂等**

| 环节 | 幂等键 |
|---|---|
| 成交入库 | `trade_deal_key (server_id, deal_ticket)` |
| 返佣明细 | `(server_id, deal_ticket, ib_id, entry_kind, revision, deal_time_utc)` |
| 账本凭证 | `idempotency_key` (例如 `rebate:{entry_id}`、`settle:{batch_id}:{ib_id}`) |
| 出金 | `payout.idempotency_key` + MT5 入金备注 |

**一致性**: 返佣明细、账本分录、outbox 事件在同一个 PostgreSQL 事务里写；Kafka 消费用 "处理完再提交 offset" (at-least-once)，靠上面的幂等变成恰好一次的效果。

**性能估算** (按每天 100 万笔平仓、平均 3 层):
- `rebate_entry` 每天约 300 万行，每月约 1 亿行 → 按月分区，热数据保留 13 个月在 PG，更早的归档到对象存储/ClickHouse；
- 引擎单分区每秒处理数百笔 (瓶颈是数据库往返)；IB 链、方案、汇率加本地缓存 (按版本失效)，12 个分区即可应对 10 倍峰值；
- IB 后台报表不查明细表，读按 (IB, 日, 品种组) 预聚合的表或 ClickHouse。

**安全**
- Manager API 账号最小权限: 采集用只读账号；入金用单独账号，只开放 balance 操作，只给 Payout 服务；
- 凭据放密钥管理服务，不进配置文件和日志；
- IB 只能看到自己子树的数据: API 层按闭包表做行级过滤，所有查询带 `ancestor_id = 当前 IB`；
- 方案、关系、风控、出金审批的每次修改写 `audit_log`；出金和大额调账要求双人审批。

**可运维**
- 任一服务重启不丢数据、不重复算钱；
- 每个 MT5 服务器可以单独暂停采集或暂停返佣 (维护、事故)；
- 提供按成交号查 "这笔成交 → 哪些返佣 → 哪些分录 → 哪个结算批次 → 哪笔出金" 的追溯接口。

## 12. 监控告警

| 指标 | 告警条件 |
|---|---|
| Gateway 连接状态 | 断开 > 30 秒 |
| 采集延迟 (`now - 最近成交时间`)，按服务器 | 交易时段 > 2 分钟 |
| Kafka 消费 lag | > 1 万条或 > 5 分钟 |
| 对账差异 | 任何非零 |
| 无规则匹配的可返佣成交 | > 0 (新品种/新 group 未配置) |
| 触发总额上限的明细占比 | 突增 (可能配置错误) |
| 单 IB 单日返佣 | 超过其 30 天均值 K 倍 |
| 账本不平 | 任何 |
| 出金失败、卡在 `PROCESSING` | > 10 分钟 |
| 负余额 IB 数 | 增加 |

## 13. 上线清单和边界情况

**上线前**
- [ ] 每台 MT5 的 group → 账户类型映射完整 (列出所有 group，未映射的明确标为不返佣)
- [ ] 品种映射完整，含后缀品种；合约大小和点值核对
- [ ] 方案配置双人复核，跑历史一个月的 dry-run，和旧系统/手工表对比
- [ ] 历史成交回灌: 从系统上线时点开始算，之前的持仓在平仓时按 4.4 补开仓时间
- [ ] 对账、告警全部接好再开启自动结算；先只计算不结算跑一周

**边界情况**

| 情况 | 处理 |
|---|---|
| 部分平仓 | 每笔平仓 deal 各算各的 |
| 对锁平仓 `OUT_BY` | 两个持仓各产生一笔 OUT_BY，各算一次 (和两笔普通平仓等价) |
| 强平 (`reason = 6`) | 照常返佣 (可配置) |
| 周末/休市期间的成交 | 没有，但交易员补单会有，`dealer != 0` 走复核 |
| 账户在两次成交之间换了 IB | 每笔成交按自己时刻的绑定 |
| 持仓期间换了 IB | 按平仓时刻的绑定 (按平仓计算的自然结果)，在规则说明里写清楚 |
| IB 被删除/离职 | 不物理删除，状态改为关闭，名下返佣按配置归上级或停发 |
| 汇率缺失 | 明细状态 `FROZEN`，原因 `NO_FX`，补汇率后批量放行 |
| MT5 服务器时间回拨/夏令时切换 | 一律用 `TimeMsc` + 服务器时区表换算 UTC，时区表含夏令时规则 |
| 同一成交被推送和对账各送一次 | 唯一约束去重 |
| 美分账户 | 手数正常，金额先 /100 换成 USD |
