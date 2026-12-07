package hltrack

import (
	"context"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"time"
)

// Snapshot is everything the history report reads about an address.
type Snapshot struct {
	User      string
	Fills     []Fill
	Orders    []HistOrder // final status per order
	Open      []Order     // current open orders, all dexs
	Positions []Position  // current positions, all dexs
	Equity    float64     // perp account value summed over dexs
	Leverage  map[string]Leverage
	Ledger    []LedgerEntry
	AllPnl    float64
	AllVlm    float64
}

// Load fetches a Snapshot. Fills go back `days` days.
func Load(ctx context.Context, c *Client, user string, days int, logf func(string, ...any)) (*Snapshot, error) {
	s := &Snapshot{User: user, Leverage: map[string]Leverage{}}
	dexs, err := c.PerpDexs(ctx)
	if err != nil {
		return nil, err
	}
	for _, dex := range dexs {
		st, err := c.State(ctx, user, dex)
		if err != nil {
			return nil, err
		}
		s.Equity += float64(st.MarginSummary.AccountValue)
		for _, p := range st.AssetPositions {
			s.Positions = append(s.Positions, p.Position)
		}
		oo, err := c.OpenOrders(ctx, user, dex)
		if err != nil {
			return nil, err
		}
		s.Open = append(s.Open, oo...)
	}
	logf("持仓与挂单: 查询了 %d 个 perp dex (主站 + HIP-3)", len(dexs))

	start := time.Now().AddDate(0, 0, -days).UnixMilli()
	if s.Fills, err = c.Fills(ctx, user, start); err != nil {
		return nil, err
	}
	logf("成交: %d 笔 (最近 %d 天)", len(s.Fills), days)
	h, err := c.HistoricalOrders(ctx, user)
	if err != nil {
		return nil, err
	}
	s.Orders = FinalOrders(h)
	logf("订单历史: %d 条状态记录，%d 个订单", len(h), len(s.Orders))
	if s.Ledger, err = c.Ledger(ctx, user); err != nil {
		return nil, err
	}
	if s.AllPnl, s.AllVlm, _, err = c.Portfolio(ctx, user); err != nil {
		return nil, err
	}
	for _, cs := range topCoins(s.Fills, 8) {
		if lv, err := c.Leverage(ctx, user, cs.coin); err == nil {
			s.Leverage[cs.coin] = lv
		}
	}
	return s, nil
}

type coinStat struct {
	coin             string
	fills            int
	notional, pnl    float64
	longNtl, shortNt float64
}

func topCoins(fills []Fill, n int) []coinStat {
	m := map[string]*coinStat{}
	for _, f := range fills {
		cs := m[f.Coin]
		if cs == nil {
			cs = &coinStat{coin: f.Coin}
			m[f.Coin] = cs
		}
		ntl := float64(f.Px * f.Sz)
		cs.fills++
		cs.notional += ntl
		cs.pnl += float64(f.ClosedPnl - f.Fee)
		if strings.HasPrefix(f.Dir, "Open Long") {
			cs.longNtl += ntl
		} else if strings.HasPrefix(f.Dir, "Open Short") {
			cs.shortNt += ntl
		}
	}
	out := make([]coinStat, 0, len(m))
	for _, cs := range m {
		out = append(out, *cs)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].notional > out[j].notional })
	if n > 0 && len(out) > n {
		out = out[:n]
	}
	return out
}

func ms(t int64) time.Time { return time.UnixMilli(t) }

func fmtDur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%.0f 秒", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%.0f 分钟", d.Minutes())
	case d < 48*time.Hour:
		return fmt.Sprintf("%.1f 小时", d.Hours())
	}
	return fmt.Sprintf("%.1f 天", d.Hours()/24)
}

func pct(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return 100 * float64(a) / float64(b)
}

// Report prints the history analysis in Chinese.
func Report(w io.Writer, s *Snapshot) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format+"\n", a...) }
	p("\n======== Hyperliquid 地址分析: %s ========", s.User)

	// --- funds
	var dep, wd float64
	for _, l := range s.Ledger {
		switch l.Delta.Type {
		case "deposit":
			dep += float64(l.Delta.Usdc)
		case "withdraw":
			wd += float64(l.Delta.Usdc)
		case "send", "spotTransfer", "internalTransfer":
			if strings.EqualFold(l.Delta.Destination, s.User) {
				dep += float64(l.Delta.Amount + l.Delta.Usdc)
			} else {
				wd += float64(l.Delta.Amount + l.Delta.Usdc)
			}
		}
	}
	p("\n【资金】 转入合计 %.2f USDC，转出合计 %.2f USDC；当前合约账户权益 %.2f USDC", dep, wd, s.Equity)
	p("        官方统计: 累计盈亏 %.2f USDC，累计成交额 %.0f USDC", s.AllPnl, s.AllVlm)

	// --- current state
	p("\n【当前持仓】 %d 个", len(s.Positions))
	for _, ps := range s.Positions {
		side := "多"
		if ps.Szi < 0 {
			side = "空"
		}
		p("  %-14s %s %g @ %g  名义 %.2f  杠杆 %dx(%s)  未实现 %.2f  强平价 %g",
			ps.Coin, side, math.Abs(float64(ps.Szi)), float64(ps.EntryPx), float64(ps.PositionValue),
			ps.Leverage.Value, ps.Leverage.Type, float64(ps.UnrealizedPnl), float64(ps.LiquidationPx))
	}
	p("【当前挂单】 %d 个", len(s.Open))
	for _, o := range s.Open {
		p("  %s", describeOrder(o))
	}

	if len(s.Fills) == 0 {
		p("\n没有成交记录。")
		return
	}
	f0, f1 := s.Fills[0].Time, s.Fills[len(s.Fills)-1].Time
	p("\n【成交概况】 %d 笔，%s ~ %s", len(s.Fills), ms(f0).Format("2006-01-02 15:04"), ms(f1).Format("2006-01-02 15:04"))

	var taker, liq, twap, withCloid int
	var ntls []float64
	var pnl, fee float64
	dirs := map[string]int{}
	hours := make([]int, 24)
	for _, f := range s.Fills {
		if f.Crossed {
			taker++
		}
		if f.Liquidation != nil && strings.EqualFold(f.Liquidation.LiquidatedUser, s.User) {
			liq++
		}
		if f.TwapID != nil {
			twap++
		}
		if f.Cloid != nil {
			withCloid++
		}
		ntls = append(ntls, float64(f.Px*f.Sz))
		pnl += float64(f.ClosedPnl)
		fee += float64(f.Fee)
		dirs[f.Dir]++
		hours[ms(f.Time).Hour()]++
	}
	n := len(s.Fills)
	p("  吃单(taker) %.0f%%，挂单(maker) %.0f%%；被强平的成交 %d 笔；TWAP 成交 %d 笔；带 cloid(API 下单) %d 笔",
		pct(taker, n), 100-pct(taker, n), liq, twap, withCloid)
	var sum, max float64
	for _, x := range ntls {
		sum += x
		max = math.Max(max, x)
	}
	p("  单笔成交名义: 中位 %.2f，平均 %.2f，最大 %.2f USDC", Median(ntls), sum/float64(n), max)
	p("  已实现盈亏 %.2f，手续费 %.2f，净 %.2f USDC", pnl, fee, pnl-fee)
	var dk []string
	for k := range dirs {
		dk = append(dk, k)
	}
	sort.Slice(dk, func(i, j int) bool { return dirs[dk[i]] > dirs[dk[j]] })
	var dl []string
	for _, k := range dk {
		dl = append(dl, fmt.Sprintf("%s %d", dirCN(k), dirs[k]))
	}
	p("  方向: %s", strings.Join(dl, "，"))

	// --- coins
	coins := topCoins(s.Fills, 0)
	var crypto, hip3 int
	for _, c := range coins {
		if strings.Contains(c.coin, ":") {
			hip3++
		} else {
			crypto++
		}
	}
	p("\n【品种】 共 %d 个 (主站加密货币 %d 个，HIP-3 股票/商品等 %d 个)，按成交额前 15:", len(coins), crypto, hip3)
	p("  %-16s %6s %12s %10s %10s %10s %s", "品种", "笔数", "成交额", "开多额", "开空额", "净盈亏", "当前杠杆设置")
	for i, c := range coins {
		if i >= 15 {
			break
		}
		lv := ""
		if l, ok := s.Leverage[c.coin]; ok {
			lv = fmt.Sprintf("%dx %s", l.Value, crossCN(l.Type))
		}
		p("  %-16s %6d %12.0f %10.0f %10.0f %10.2f %s", c.coin, c.fills, c.notional, c.longNtl, c.shortNt, c.pnl, lv)
	}

	// --- round trips
	trips := Trips(s.Fills, s.User)
	var closed []Trip
	for _, t := range trips {
		if t.Close != 0 && !t.Partial {
			closed = append(closed, t)
		}
	}
	p("\n【完整交易(开仓→平仓)】 %d 笔", len(closed))
	if len(closed) > 0 {
		var longs, wins, liqd, scaledIn, scaledOut int
		var holds, sizes, winP, lossP []float64
		var net float64
		for _, t := range closed {
			if t.Long {
				longs++
			}
			if t.Net() > 0 {
				wins++
				winP = append(winP, t.Net())
			} else {
				lossP = append(lossP, t.Net())
			}
			if t.Liquidated {
				liqd++
			}
			if t.Entries > 1 {
				scaledIn++
			}
			if t.Exits > 1 {
				scaledOut++
			}
			net += t.Net()
			holds = append(holds, float64(t.Close-t.Open))
			sizes = append(sizes, t.MaxNotional)
		}
		m := len(closed)
		p("  做多 %d (%.0f%%)，做空 %d (%.0f%%)", longs, pct(longs, m), m-longs, 100-pct(longs, m))
		p("  胜率 %.1f%% (扣手续费)，净盈亏 %.2f USDC", pct(wins, m), net)
		p("  平均盈利 %.2f，平均亏损 %.2f，盈亏比 %.2f", avg(winP), avg(lossP), math.Abs(avg(winP)/nz(avg(lossP))))
		p("  持仓时长: 中位 %s，最短 %s，最长 %s",
			fmtDur(time.Duration(Median(holds))*time.Millisecond),
			fmtDur(time.Duration(holds[0])*time.Millisecond),
			fmtDur(time.Duration(holds[len(holds)-1])*time.Millisecond))
		p("  最大仓位名义: 中位 %.2f，最大 %.2f USDC", Median(sizes), sizes[len(sizes)-1])
		p("  分批加仓(>1 个开仓单) %d 笔 (%.0f%%)，分批减仓(>1 个平仓单) %d 笔 (%.0f%%)，以强平结束 %d 笔",
			scaledIn, pct(scaledIn, m), scaledOut, pct(scaledOut, m), liqd)
		buckets := []struct {
			name string
			max  time.Duration
		}{{"<5 分钟", 5 * time.Minute}, {"5-60 分钟", time.Hour}, {"1-6 小时", 6 * time.Hour}, {"6-24 小时", 24 * time.Hour}, {"1-3 天", 72 * time.Hour}, {">3 天", math.MaxInt64}}
		cnt := make([]int, len(buckets))
		for _, h := range holds {
			for i, b := range buckets {
				if time.Duration(h)*time.Millisecond < b.max {
					cnt[i]++
					break
				}
			}
		}
		var hb []string
		for i, b := range buckets {
			hb = append(hb, fmt.Sprintf("%s %d", b.name, cnt[i]))
		}
		p("  持仓时长分布: %s", strings.Join(hb, "，"))
	}

	// --- orders
	p("\n【下单方式】 (订单历史最多保留最近 2000 条状态，共 %d 个订单)", len(s.Orders))
	kinds := map[string]int{}
	status := map[string]int{}
	var ro, cl, tpsl int
	for _, o := range s.Orders {
		kinds[OrderKind(o.Order)]++
		status[StatusCN(o.Status)]++
		if o.Order.ReduceOnly {
			ro++
		}
		if o.Order.Cloid != nil {
			cl++
		}
		if o.Order.IsTrigger || o.Order.IsPositionTpsl || len(o.Order.OrderType) > 0 && o.Order.OrderType != "Limit" && o.Order.OrderType != "Market" {
			tpsl++
		}
	}
	p("  类型: %s", joinCounts(kinds))
	p("  结果: %s", joinCounts(status))
	no := len(s.Orders)
	p("  只减仓(reduceOnly) %d 个 (%.0f%%)；带 cloid(API/机器人) %d 个 (%.0f%%)；止盈止损/触发单 %d 个",
		ro, pct(ro, no), cl, pct(cl, no), tpsl)

	var hl []string
	for h, c := range hours {
		if c > 0 {
			hl = append(hl, fmt.Sprintf("%02d时:%d", h, c))
		}
	}
	p("\n【活跃时段】 (本机时区 %s) %s", time.Now().Format("MST"), strings.Join(hl, " "))
}

func avg(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	var s float64
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

func nz(x float64) float64 {
	if x == 0 {
		return math.NaN()
	}
	return x
}

func joinCounts(m map[string]int) string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Slice(ks, func(i, j int) bool { return m[ks[i]] > m[ks[j]] })
	var out []string
	for _, k := range ks {
		out = append(out, fmt.Sprintf("%s %d", k, m[k]))
	}
	return strings.Join(out, "，")
}

func crossCN(t string) string {
	if t == "isolated" {
		return "逐仓"
	}
	return "全仓"
}

func dirCN(d string) string {
	r := strings.NewReplacer("Open Long", "开多", "Close Long", "平多", "Open Short", "开空", "Close Short", "平空",
		"Long > Short", "多翻空", "Short > Long", "空翻多", "Buy", "买入", "Sell", "卖出")
	return r.Replace(d)
}

func sideCN(s string) string {
	if s == "B" {
		return "买"
	}
	return "卖"
}

func describeOrder(o Order) string {
	s := fmt.Sprintf("%-14s %s %g @ %g [%s]", o.Coin, sideCN(o.Side), float64(o.OrigSz), float64(o.LimitPx), OrderKind(o))
	if o.IsTrigger {
		s += fmt.Sprintf(" 触发价 %g (%s)", float64(o.TriggerPx), o.TriggerCondition)
	}
	if o.ReduceOnly {
		s += " 只减仓"
	}
	return s
}
