# goldline

黄金（币安 U 本位合约 XAUUSDT）的海龟交易策略回测，以及多品种摆动突破策略的实时交易，可做多也可做空。
第三方依赖: gorilla/websocket (行情)、cinar/indicator (ATR、EMA)、yaml (配置)。

## 快速开始

```bash
go run . backtest                         # 默认: 日线, 2026-01-01 起, 本金 10000, 1 倍杠杆
go run . backtest -interval 4h            # 换交易周期: 1m 5m 15m 30m 1h 2h 4h 6h 8h 12h 1d
go run . backtest -leverage 3 -short=false
go run . backtest -trades trades.csv      # 导出每笔成交
go run . backtest -h                      # 全部参数
go run . download                         # 从币安补齐到最新的 1 分钟 K 线（公开接口，不需要 API key）
go run . ticks                            # 下载逐笔成交 aggTrades（全年约 2.3 GB）
go test ./...
```

## 目录

```
main.go, live.go     命令行: backtest / download / ticks / live
logfile.go           日志同时输出到控制台和 var/log/goldline-<日期>.log (每天一个文件，追加写入)
swing.go             命令行: swing (实时交易)
trader/              摆动突破的实盘引擎: 配置、K 线合成、下单、持仓核对、状态保存
binance/             币安合约 REST: K 线、交易规则、市价单、限价单、条件单、持仓 (签名)
config/swing.yaml    swing 的配置 (摆动突破)
config/chan.yaml     swing 的配置 (缠论三买三卖，strategy: chan)
config/meanrev.yaml  swing 的配置 (区间均值回归，strategy: meanrev)
data/                K 线的读取、写入、周期合成 (1m → 任意周期)、下载; 逐笔成交的下载和读取 (ticks.go)
strategy/turtle.go   海龟策略本身: 只看 K 线和权益, 输出市价单
strategy/atr.go      ATR (Wilder 平滑)
strategy/swing.go    摆动突破策略 (思路来自 Swing_Breakout_30min.mq5)
strategy/chan.go     缠论结构 (包含处理、分型、笔、中枢) 和三买三卖 (思路来自 chan.py)
strategy/meanrev.go  区间均值回归: 布林带、ADX、效率比、VWAP、震荡过滤、入场和出场
trader/meanrev.go    均值回归的下单方式 (触价市价入场、maker 止盈) 和组合风控 (每边上限、BTC 过滤、每日熔断)
pullback/            结构回抽: 摆动点 (ZigZag)、结构趋势、回抽信号 (pullback.go 是命令入口)
scalp/               RSI 剥头皮 (mql5/grid1.mq5 的 Go 版): MT5 同算法的指标、信号和过滤、回测 (scalp.go / scalp_live.go 是命令入口和下单)
mql5/                MT5 EA (GoldlineSwingPullback.mq5 是结构回抽的 MT5 版本)
strategy/indicators.go  cinar/indicator 的 ATR、EMA 封装 (切片进、切片出)
stream/              币安实时逐笔 (WebSocket): 多品种一条连接、自动重连、按 ID 补齐缺口
data/series.go       由历史 K 线 + 实时逐笔流式合成任意周期的 K 线
backtest/            回测: 合约式账户 (一个带方向的持仓), 手续费, 资金曲线, 统计
testdata/XAUUSDT/1m/ 1 分钟 K 线, 每月一个 gzip CSV, 时间为 UTC
```

## 策略规则

| 规则 | 说明 | 参数 (默认) |
|---|---|---|
| 入场 | 收盘价突破前 N 根 K 线最高价开多, 跌破最低价开空 | `-entry 20` |
| N | 入场时的 ATR, 整笔交易期间固定 | `-atr 20` |
| 仓位 | 每份 = 权益 × risk / N, 价格走 1N 盈亏 risk 的权益 | `-risk 0.01` |
| 加仓 | 每朝有利方向走 add × N 加一份 | `-add 0.5` `-units 4` |
| 止损 | 所有份共用, 在最新一份后方 stop × N | `-stop 2` `-wick=false` |
| 离场 | 触及止损, 或反向突破前 N 根 K 线的低/高点 | `-exit 10` |
| 杠杆 | 总持仓价值不超过 权益 × leverage | `-leverage 1` |
| 方向 | | `-long=true` `-short=true` |
| 系统 1 过滤 | 上一笔盈利就跳过下一次突破 | `-skip-after-win=false` |

权益 = 本金 + 已实现盈亏 + 浮动盈亏，会复利。平仓的那根 K 线如果同时反向突破，会直接反手。

## 回测的假设

- 信号在 K 线收盘时判断，按收盘价成交（`-slippage` 可加滑点），手续费默认 0.05%（币安合约 taker）。
- `-from` 之前的数据只用来预热指标；数据从 2025-12-11（XAUUSDT 上线）开始，日线大约需要 3 周预热。
- 不计资金费率，不考虑强平。
- 日线按 UTC 00:00 切分，和币安的日 K 一致。

## 数据

### 逐笔成交 (tick)

```bash
go run . ticks                              # 下载 2026-01-01 至今的 XAUUSDT aggTrades
go run . ticks -since 2026-11-01 -until 2026-12-01
go run . ticks -stats                       # 统计本地文件的笔数和时间范围
```

来自币安数据归档 data.binance.vision（公开，不需要 API key），存放在 `testdata/XAUUSDT/aggTrades/`，
保持原始 zip 不解压：已结束的月份用月度文件，当月用日文件；每个文件都按官方 SHA-256 校验，已下载且校验通过的会跳过，
中断后重新运行即可续传。归档有一天延迟，当天和昨天的文件可能还没发布，会被跳过。全年约 2.3 GB，已加入 `.gitignore`。

每条记录（`data.Tick`）：成交 ID、时间（毫秒）、价格、数量、`BuyerMaker`（true 表示主动卖出）。
在代码里用 `data.TickFiles(dir)` 列出文件，`data.ReadTicks(path, fn)` 逐笔读取。

### 实时逐笔 (WebSocket)

```bash
go run . live                                   # 逐笔打印 XAUUSDT 实时成交
go run . live -quiet                            # 每分钟打印一行汇总 (OHLC、笔数、主动买卖量)
go run . live -record testdata/XAUUSDT/live     # 同时录制, 每天一个 CSV, 格式同官方归档
go run . live -for 10m                          # 运行 10 分钟后退出
```

连接 `wss://fstream.binance.com/market/ws/<symbol>@aggTrade`（公开行情，不需要 API key）。
注意旧地址 `wss://fstream.binance.com/ws/...` 仍能连上，但已经收不到 aggTrade 推送。

- **不丢、不重、有序**：aggTrade 的 ID 是连续的，断线重连、币安每 24 小时强制断开等造成的缺口，会先用 REST
  `/fapi/v1/aggTrades?fromId=` 补齐再继续推送；重复的会被丢掉。
- **自动重连**：指数退避 1 秒 → 最长 1 分钟；2 分钟收不到任何消息（包括心跳）视为断线。
- **录制续传**：带 `-record` 重启时，会从目录里最后一笔之后接着补，录下来的文件可直接用 `data.ReadTicks` 读取。

在代码里使用：

```go
s := &stream.AggTrades{Symbol: "XAUUSDT"}
err := s.Run(ctx, func(t data.Tick) error {
    // 每一笔成交按 ID 顺序到达; 返回 error 会结束 Run
    return nil
})
```

### 1 分钟 K 线

`testdata/XAUUSDT/1m/` 里是 2025-12-11 到 2026-12-05 的 1 分钟 K 线，来自币安合约公开接口。
`go run . download` 会接着本地最后一根 K 线往后下载，并合并进对应月份的文件；
换别的交易对：`go run . download -symbol PAXGUSDT -since 2026-01-01`，回测时用 `-data testdata/PAXGUSDT/1m`。

## 摆动突破策略 (实时交易)

```bash
go run . swing                          # 模拟: 实时行情跑策略，成交按逐笔价格模拟，不向币安下单
go run . swing -live                    # 真实下单 (需要 API key)
go run . swing -config my.yaml -for 1h
```

品种、每次下单的 USDT、周期和全部参数都在 `config/swing.yaml`。默认连接币安**demo 账户 (模拟交易)**:
REST `https://demo-fapi.binance.com`，WS `wss://fstream.binancefuture.com/market`；换主网要把 `binance.rest` / `binance.ws`
一起改成 `https://fapi.binance.com` / `wss://fstream.binance.com/market`，并换用主网的 API key。API key 从环境变量
`BINANCE_API_KEY` / `BINANCE_API_SECRET` 读取，也可以写在 `.env.local` 里 (已加入 `.gitignore`)。

**全部品种** (`all_symbols: true`): 启动时从交易规则里取出所有 TRADING 状态的 USDT 永续合约 (demo 约 558 个，含 TradFi)，
`exclude_symbols` 排除不想交易的。品种多时:
- 逐笔行情每 200 个品种一条 WebSocket 连接；断线重连时不再用 REST 补回断线期间的逐笔 (几百个品种同时补会超出频率限制)。
- 请求按币安公布的限额自动限速: 每分钟请求权重用到 80% 就等到下一分钟；下单/撤单均匀间隔 (约每秒 16 笔)；遇到 429/418 按 `Retry-After` 暂停。
  所以启动时第一批挂单 (几百张) 需要几十秒才能挂完。
- `bar_log: summary` 时每根 K 线只打印一行汇总，另外打印有持仓的品种。

**规则**
- 摆动高点: 最高价严格高于左右各 `frames` 根 K 线的那根 (摆动低点同理)，取最近的一个。
- 在摆动高点挂"突破做多"，在摆动低点挂"跌破做空"；之后的 K 线已经越过这个点 (已经突破过) 就不再挂；同一个摆动点只交易一次。
- 止损在入场价 `stop_loss` 之外；`take_profit` > 0 时浮盈达到该比例止盈 (原 EA 没有止盈)。`trailing_mult` > 0 时浮盈达到 `stop_loss × trailing_mult` 后止损跟随价格，只朝有利方向移动；为 0 则止损固定。
- 当前 config 与 EA 相同: 止损 0.2%、无止盈、浮盈 0.1% 起止损跟随价格 0.1% (`trailing_mult: 0.5`)。`order_usdt: 1000` 时初始止损约 -2 USDT (未计手续费和滑点)。
- 只在 ATR/价格 位于 `[atr.min_pct, atr.max_pct]` 时挂新单；`ema.interval` 上 EMA50 向上只做多、向下只做空、走平两边都做。

**挂单方式 (同 MT5 EA)**

| MT5 EA | 币安 (`-live`) |
|---|---|
| `BUY_STOP` / `SELL_STOP` 挂单 | 条件单 `STOP_MARKET` (`/fapi/v1/algoOrder`)，触发价 = 摆动高/低点 |
| 新摆动点出现: `TRADE_ACTION_MODIFY` | 撤单后按新价位重挂 |
| 摆动点已被越过: 撤单 | 撤单 |
| 挂单时附带的 `sl` | 入场单成交后立即挂只减仓 (`reduceOnly`) 的 `STOP_MARKET` 止损单 |
| 追踪止损: `TRADE_ACTION_SLTP` | 先挂新止损单再撤旧的 (按 `trail_step` / `trail_interval` 限频) |
| (EA 无止盈) | `take_profit` > 0 时与止损一起挂只减仓的 `TAKE_PROFIT_MARKET`，一张成交后撤掉另一张 |
| 休市时段撤掉挂单 | 同 |
| EA 退出 (`OnDeinit`) 撤掉挂单，保留止损 | 程序退出时撤掉入场挂单，止损单留在交易所 |

- 每根 K 线收盘时按最新的摆动点更新挂单，启动时也会立刻挂上；在币安的"当前委托 → 条件单"里能看到。
- 条件单名额: 币安限制账户同时最多 `max_algo_orders` (100) 张条件单。每个有挂单或持仓的品种占 2 张，名额不足时品种按配置顺序优先，其余等名额空出；保证成交后止损/止盈总能挂上。手动挂的条件单也计入。
- 成交靠账户推送 (用户数据流 `ACCOUNT_UPDATE`，`<ws 的 /market 换成 /private>/ws?listenKey=...`，demo 环境不认这种形式 (404)，自动改用 `/ws/<listenKey>`) 即时发现；每 2 秒查询一次持仓作为兜底 (价格穿过触发价、推送重连时也立即查)。推送后 3 秒内以推送为准，不被可能滞后的 REST 结果覆盖。发现成交后撤掉另一边的入场单，并挂止损单和止盈单。
- 止损单在交易所上，程序停掉后持仓仍然受保护 (只是不再追踪上移)。
- 程序自己的挂单用 `clientAlgoId` 前缀 `gle-` (入场) / `gls-` (止损) / `glt-` (止盈) 标识；重启时接管仍有效的止损单和止盈单 (止盈价与当前配置不符的撤掉重挂)，其余的撤掉按最新 K 线重挂。
  你手动下的单不会被动。
- 账户须为**单向持仓**模式，每个品种同时最多一笔持仓。交易所上有不是本程序开的持仓时不会动它，并暂停该品种 (撤掉它的挂单) 直到它被平掉。
- 模拟模式 (不加 `-live`) 用逐笔价格模拟这些挂单的触发，不向币安发送任何请求 (行情除外)。

**和原 MT5 EA 的差别**
- 下单量按固定 USDT 价值，不再按账户 1% 风险计算。
- 原 EA 在 ATR、点差、休市过滤不满足时连追踪止损也不更新，这里只影响挂新单 (ATR 不满足时已有的挂单原样保留，同 EA)。
- 方向过滤翻转时撤掉反方向的挂单 (原 EA 不撤)。
- 单向持仓: 有持仓时不保留反方向的入场挂单 (原 EA 在对冲账户上可以多空同时持有)。
- 没有点差过滤，没有 `Shift`。

**注意手续费**: 默认止损 0.2%、追踪距离 0.1%，币安 taker 一进一出约 0.1%，和追踪距离相当。
先用模拟模式观察一段时间，再决定参数。

## 缠论三买三卖策略 (`strategy: chan`)

和摆动突破共用同一个实盘引擎 (条件单入场、交易所止损单、账户推送、状态文件)，只是入场价位和止损的来源不同:

```bash
go run . swing -config config/chan.yaml          # 模拟
go run . swing -config config/chan.yaml -live    # 真实下单
```

规则 (代码在 `strategy/chan.go`，参数在 `config/chan.yaml` 的 `chan` 段):

1. **结构**: K 线包含处理 → 顶底分型 → 笔 (两个分型之间至少隔 `min_gap` 根合并 K 线，4 = 严格笔) → 三笔重叠的区间是中枢 `[ZD, ZG]`，后面仍重叠的笔并入中枢。最后一笔还没走完 (同方向更极端的分型会延长它)，所以中枢只用走完的笔算。
2. **三买**: 最后一个中枢的最后一笔向上离开中枢 (高点 > ZG，且不是组成中枢的前三笔)，接着的回调笔低点仍在 ZG 之上，回调末端是已确认的底分型。在底分型之后的最高点挂 `STOP_MARKET` 买单。三卖反过来。
3. **方向** (`trend: true`): 在 `ema.interval` (1h) 上同样算中枢，价格在最近中枢上方只做多，下方只做空，在中枢里不开仓。EMA 本身不用。
4. **止损**: 回调低点再往外 `stop_buffer`；离入场价不足 `min_stop` 时放宽到 `min_stop`，超过 `max_stop` 的机会不做。
5. **持仓后**: 入场之后每出现一个新的笔端点 (多单看底，空单看顶)，止损移到它外侧 `stop_buffer` 处，只往有利方向移；交易所上的止损单随之改单。没有止盈 (`take_profit: 0`)。
6. 每个中枢每个方向只做一次 (`once_per_pivot`)。
7. **仓位**: `risk_usdt` > 0 时每单止损约亏 `risk_usdt`，开仓价值 = `risk_usdt` / 止损距离，最多 `order_usdt`。这个设置对摆动策略也有效 (那里止损距离是 `stop_loss`)。

和 swing.yaml 同时跑在一个账户上时: `order_prefix` 不同 (`gc` / `gl`)，两边互不接管、不撤对方的单，对方的条件单计入条件单名额。但单向持仓下同一个品种两边都开仓会互相抵消，所以同时跑时两边的 `symbols` 不要重叠。状态文件也是分开的 (`var/chan-state.json`)。

没有做的: 大级别出现一类卖点时提前平仓、二类买卖点、区间套。结构判断都等分型确认，信号比 chan.py 事后看到的买卖点晚一两根 K 线，这是实时交易必须付出的代价。

## 区间均值回归策略 (`strategy: meanrev`)

在震荡里低买高卖。入场用 `TAKE_PROFIT_MARKET` 条件单: 价格一碰到价位就市价 (taker) 整笔成交；止盈用只做 maker 的限价单 (GTX)；止损仍用 `STOP_MARKET`:

```bash
go run . swing -config config/meanrev.yaml          # 模拟
go run . swing -config config/meanrev.yaml -live    # 真实下单
```

规则 (代码在 `strategy/meanrev.go` 和 `trader/meanrev.go`，参数在 `config/meanrev.yaml` 的 `meanrev` 段，每个参数都有注释):

1. **震荡判断**，全部满足才挂单: 5m ADX < `adx_max` 且没在上升；效率比 < `er_max`；大周期 (`ema.interval`) ADX < `htf_adx_max`；布林带宽不在最近 `bw_lookback` 根里最窄的 `bw_min_pct`，也没在快速扩张；成交量没有异常放大 (`vol_z_max`)；最后一根振幅不超过 `knife_atr` 倍 ATR；不在资金费率结算 (UTC 0/8/16 点) 前后 `funding_avoid`；这个品种平仓后已过 `cooldown_bars` 根。
2. **入场**: 买价 = 布林下轨和当日 VWAP 下方 `vwap_mult` σ 中更低的，且至少比收盘价低 `entry_offset`；卖价反过来。到中轨不足 `min_edge` (默认 0.4%) 时不挂，赚的不够手续费。每根 K 线收盘按新价位撤单重挂；只有成交后用的止损止盈变了时不改单。
3. **出场**: 止盈 = 中轨 (至少离开仓价 `min_tp`)，只减仓的 maker 限价单，每根 K 线跟着中轨移动；止损 = 入场价外 `stop_atr` 倍 ATR；**时间止损**: 持有 `max_hold_bars` 根还没回到中轨，收盘市价平仓；**震荡结束**: ADX 升破 `exit_adx` 或收盘越过 `exit_sigma` 倍标准差 (不利方向)，收盘市价平仓。
4. **组合风控**: 多单 (持仓 + 挂着的买单) 合计最多 `max_per_side` 个，空单同样，因为山寨币会一起跌，一次急跌会同时打穿很多买单；`btc_symbol` 在 `btc_bars` 根 K 线内 (或本根 K 线内) 跌超 `btc_move` 时，所有品种撤掉并暂停买单 (急涨时暂停卖单)；当天 (UTC) 亏损平仓 `daily_max_losses` 次后停止开新仓；价格跳动超过价格 `max_tick_pct` 的品种启动时就排除。
5. **仓位**: `risk_usdt` 按 ATR 止损距离算开仓价值，最多 `order_usdt`。

模拟模式: 入场价格**碰到**价位就算成交，成交价按价位算 (实盘市价单会有一点滑点)；止盈是限价单，价格**穿过**止盈价才算成交。

和其他配置同时跑在一个账户上时 `order_prefix` 不同 (`mr`)，但 `symbols` 不要和它们重叠。限价单不占条件单名额，只有止损单占。

没有做的: 分两档挂单、盘口买卖量过滤、美国数据公布时间表 (可以用 `rest` 时段手动避开)。每日亏损次数只记在内存里，重启后从 0 开始。

## 结构回抽 (`pullback`，只出信号，不下单)

5 分钟定结构趋势，1 分钟等价格回抽到前方摆动点的高位 (低位)、动能变弱时出信号。和
`mql5/GoldlineSwingPullback.mq5` 的规则一样，只打印，不向币安发送任何订单，不需要 API key:

```bash
go run . pullback                                   # 实时 XAUUSDT (Ctrl+C 退出时打印统计)
go run . pullback -symbol BTCUSDT -for 2h           # 其他品种，运行 2 小时
go run . pullback -replay -from 2026-12-01          # 用本地 1 分钟 K 线回放 (testdata/<symbol>/1m，先 download)
go run . pullback -replay -from 2026-12-01 -quiet   # 只看信号和结果
```

1. **摆动点** (结构周期，已收盘 K 线): ZigZag，价格从极值反向走 `-zz` (2) 倍 ATR(14) 才确认为摆动高点 / 低点，确认后不再变。
2. **结构**: 最近 3 个高点和 3 个低点都依次降低 (每个至少低 `-tol` 倍 ATR) 为下跌，都升高为上涨；价格涨破最近的高点 (跌破最近的低点) 时结构被破坏。
3. **逢高做空** (入场周期每根收盘): 结构下跌；这根最高价进入回抽区间 [这段下跌的最低点 + `-zone` × (最近高点 − 最低点), 最近高点]；最近 `-lookback` 根里 RSI(14) 到过 `-peak` (60) 以上、这根 RSI 比上一根低、这根收阴。逢低做多对称。每段走势同一方向只出一次 (`-one`)。
4. 参考止损 = 摆动点外 `-slbuf` 倍 ATR，目标 = 这段走势的最低点 (最高点)。之后跟踪每个信号先到止损还是目标，退出时打印胜率和平均 R (没算点差和手续费，只用来判断结构准不准)。

日志里: `摆动高点确认` / `结构变化` / `[状态]` (每根结构 K 线收盘) / `[信号]` / `[结果]`，时间都是 UTC。

## RSI 剥头皮 (`scalp`，mql5/grid1.mq5 的 Go 版)

参数在 `config/scalp.yaml`，默认值取自 `mql5/xauusdm1.set`。可以同时跑多个品种 (`symbols`)，每个品种各自出信号、
各自持仓、各自计当天的止损次数，`max_positions` 限制所有品种合计的持仓数。每单是固定 USDT (`order_usdt`)。止损止盈是成交价的固定比例
(`sl_frac: 0.01`、`tp_price_frac: 0.007`)，每单 10000 USDT 时就是止损亏 100、止盈赚 70 (不含手续费)。

```bash
go run . scalp                          # 模拟: 接实时行情，只打印，不下单
go run . scalp -live                    # 真实下单 (默认 Demo 环境，见配置的 binance 段)
go run . scalp -replay -data ../../goldline/testdata/XAUUSDT/1m           # 用本地 1 分钟 K 线回测 (含手续费)
go run . scalp -replay -from 2026-06-01 -quiet -trades var/scalp.csv      # 只看统计，逐笔写 CSV
go run . scalp -replay -symbol BTCUSDT  # 回测一次一个品种 (先 go run . download -symbol BTCUSDT 下载数据)
```

1. **信号** (信号周期 `interval` 收盘时): RSI(14) 到过 70 以上、再回到 70 以下，且收盘高于 EMA50: 做空；到过 30 以下、再回到 30 以上，且收盘低于 EMA50: 做多。
2. **过滤**: 15 分钟 EMA50 的斜率 (不逆势)；ADX(14, Wilder) ≥ 45 或任一 DI ≥ 42 时两边都不开 (同 EA；`adx_directional: true` 只挡逆势一边)；ATR/价格 在 0.05%~0.15%；一天连续止损 6 次停到第二天 (止盈清零，"每天"按 `server_utc_offset` 划分)；止损/超时平仓后 60 秒内不开；同一时间只有一单。
3. **下单** (`-live`): 市价开仓；按成交均价挂只减仓的 STOP_MARKET 止损 (成交价的 `sl_frac`) 和止盈 (成交价的 `tp_price_frac`，`tp_order: limit` 为限价挂单、`market` 为 TAKE_PROFIT_MARKET)；每 2 秒查持仓，平掉后根据哪张单成交判断止损还是止盈、撤掉另一张，盈亏和手续费从币安成交记录读；持仓满 120 分钟市价平掉。
4. **重启**: 每个品种的持仓、当天止损次数写在 `var/scalp-state.json`。退出时止损止盈单留在币安上，下次启动接着管；停机期间已平仓的会补结算。账户里有不是本程序开的同品种仓位时不开新仓。

和 EA 的不同: 按收盘 K 线判断 (EA 每个 tick 看未收盘的 K 线)；去掉了点差过滤、休息时段和新闻过滤，任何时间都可以开仓；仓位是固定 USDT。
**注意**: 单向持仓模式下同一品种只有一个仓位，不要和 `meanrev` 等其他程序在同一账户同时交易 XAUUSDT，否则仓位会互相抵消。

## 日志文件

`swing`、`live`、`hltrack`、`pullback`、`scalp` 的日志在控制台输出的同时，追加写入 `var/log/goldline-YYYY-MM-DD.log`
(按本地日期每天一个文件，每次启动先写一行 `===== 时间 启动 goldline 参数`)。程序崩溃 (panic) 的信息也会写进启动当天的文件。
`GOLDLINE_LOG_DIR=其他目录` 改目录，`GOLDLINE_LOG_DIR=off` 不写文件。`backtest` 等命令的结果仍只输出到控制台。
