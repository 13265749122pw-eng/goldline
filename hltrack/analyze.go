package hltrack

import (
	"math"
	"sort"
	"strings"
)

const eps = 1e-12

// flat reports whether a position is zero up to float rounding.
func flat(pos, ref float64) bool { return math.Abs(pos) <= 1e-9*math.Max(1, math.Abs(ref)) }

func sortFills(f []Fill) {
	sort.SliceStable(f, func(i, j int) bool {
		if f[i].Time != f[j].Time {
			return f[i].Time < f[j].Time
		}
		return f[i].Tid < f[j].Tid
	})
}

// Trip is one round trip on a coin: from a flat position until flat again
// (or until the position flips side).
type Trip struct {
	Coin        string
	Long        bool
	Open, Close int64 // ms; Close is 0 while still open
	Entries     int   // orders that opened or added
	Exits       int   // orders that reduced or closed
	MaxSize     float64
	MaxNotional float64
	Pnl, Fee    float64 // closed PnL and fees, USDC
	Liquidated  bool
	Partial     bool // already open when the fill history starts
}

func (t Trip) Net() float64 { return t.Pnl - t.Fee }

// Trips rebuilds round trips from fills sorted oldest first. The position
// before each fill is taken from the fill's startPosition, which the API
// reports, so a gap in the history does not corrupt later trips.
func Trips(fills []Fill, user string) []Trip {
	var done []Trip
	open := map[string]*Trip{}
	entryOids := map[string]map[int64]bool{}
	exitOids := map[string]map[int64]bool{}

	start := func(f Fill, pos float64, partial bool) {
		open[f.Coin] = &Trip{Coin: f.Coin, Long: pos > 0, Open: f.Time, Partial: partial}
		entryOids[f.Coin] = map[int64]bool{}
		exitOids[f.Coin] = map[int64]bool{}
	}
	finish := func(coin string, at int64) {
		t := open[coin]
		t.Close = at
		t.Entries, t.Exits = len(entryOids[coin]), len(exitOids[coin])
		done = append(done, *t)
		delete(open, coin)
	}

	for _, f := range fills {
		before := float64(f.StartPosition)
		d := f.SignedSz()
		after := before + d
		t := open[f.Coin]
		if t == nil && !flat(before, d) {
			// The trip started before our history: count it, but as partial.
			start(f, before, true)
			t = open[f.Coin]
		}
		liq := f.Liquidation != nil && strings.EqualFold(f.Liquidation.LiquidatedUser, user)

		if t == nil { // opening from flat
			start(f, d, false)
			t = open[f.Coin]
		}
		increasing := math.Abs(after) > math.Abs(before)+eps && (flat(before, d) || (before > 0) == (d > 0))
		flips := !flat(before, d) && !flat(after, d) && (before > 0) != (after > 0)

		if flips {
			// Close the old trip with this fill's PnL, open a new one with the rest.
			t.Pnl += float64(f.ClosedPnl)
			t.Fee += float64(f.Fee) * math.Abs(before) / math.Abs(d)
			t.Liquidated = t.Liquidated || liq
			exitOids[f.Coin][f.Oid] = true
			finish(f.Coin, f.Time)
			start(f, after, false)
			t = open[f.Coin]
			t.Fee += float64(f.Fee) * math.Abs(after) / math.Abs(d)
			entryOids[f.Coin][f.Oid] = true
			t.MaxSize = math.Abs(after)
			t.MaxNotional = math.Abs(after) * float64(f.Px)
			continue
		}

		t.Pnl += float64(f.ClosedPnl)
		t.Fee += float64(f.Fee)
		t.Liquidated = t.Liquidated || liq
		if increasing {
			entryOids[f.Coin][f.Oid] = true
		} else {
			exitOids[f.Coin][f.Oid] = true
		}
		if a := math.Abs(after); a > t.MaxSize {
			t.MaxSize = a
			t.MaxNotional = a * float64(f.Px)
		}
		if flat(after, before) {
			finish(f.Coin, f.Time)
		}
	}
	for coin := range open {
		t := open[coin]
		t.Entries, t.Exits = len(entryOids[coin]), len(exitOids[coin])
		done = append(done, *t)
	}
	sort.Slice(done, func(i, j int) bool { return done[i].Open < done[j].Open })
	return done
}

// OrderKind classifies an order by how it was placed.
func OrderKind(o Order) string {
	switch {
	case o.Tif == "LiquidationMarket":
		return "强平单"
	case o.IsTrigger || strings.Contains(o.OrderType, "Stop") || strings.Contains(o.OrderType, "Take Profit"):
		if o.IsPositionTpsl {
			return "仓位止盈止损(触发)"
		}
		if strings.Contains(o.OrderType, "Take Profit") {
			return "止盈触发单"
		}
		return "止损触发单"
	case o.Tif == "FrontendMarket":
		return "网页端市价单"
	case o.Tif == "Ioc":
		return "IOC 限价(立即成交否则取消，程序常用的'市价')"
	case o.Tif == "Alo":
		return "ALO 只挂单(maker)"
	case o.Tif == "Gtc":
		return "GTC 限价挂单"
	}
	return o.OrderType + "/" + o.Tif
}

var statusCN = map[string]string{
	"open":                "挂单中",
	"filled":              "已成交",
	"canceled":            "已撤单",
	"triggered":           "已触发",
	"rejected":            "被拒",
	"marginCanceled":      "保证金不足被撤",
	"perpMarginRejected":  "保证金不足被拒",
	"minTradeNtlRejected": "金额太小被拒",
	"oracleRejected":      "偏离预言机价格被拒",
	"reduceOnlyCanceled":  "只减仓单被撤",
	"reduceOnlyRejected":  "只减仓单被拒",
	"iocCancelRejected":   "IOC 未成交被撤",
	"badAloPxRejected":    "ALO 价格会吃单被拒",
	"selfTradeCanceled":   "自成交被撤",
	"liquidatedCanceled":  "强平时被撤",
	"scheduledCancel":     "定时撤单",
}

func StatusCN(s string) string {
	if v, ok := statusCN[s]; ok {
		return v
	}
	return s
}

// FinalOrders keeps the last known status of each order id.
func FinalOrders(h []HistOrder) []HistOrder {
	last := map[int64]HistOrder{}
	for _, o := range h {
		// An IOC order's "open" and final status share a timestamp: the
		// final one wins.
		p, ok := last[o.Order.Oid]
		if !ok || o.StatusTimestamp > p.StatusTimestamp || o.StatusTimestamp == p.StatusTimestamp && p.Status == "open" {
			last[o.Order.Oid] = o
		}
	}
	out := make([]HistOrder, 0, len(last))
	for _, o := range last {
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Order.Timestamp < out[j].Order.Timestamp })
	return out
}

// Median of xs (xs is sorted in place).
func Median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	sort.Float64s(xs)
	n := len(xs)
	if n%2 == 1 {
		return xs[n/2]
	}
	return (xs[n/2-1] + xs[n/2]) / 2
}
