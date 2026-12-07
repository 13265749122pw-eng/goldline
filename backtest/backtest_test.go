package backtest

import (
	"math"
	"testing"
	"time"

	"goldline/data"
	"goldline/strategy"
)

func near(t *testing.T, got, want float64, msg string) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("%s: got %v, want %v", msg, got, want)
	}
}

func TestAccountLongAndShort(t *testing.T) {
	a := account{cash: 1000}
	a.fill(strategy.Buy, 2, 100, 0)
	a.fill(strategy.Buy, 2, 110, 0)
	near(t, a.avg, 105, "average cost")
	near(t, a.equity(120), 1000+4*15, "unrealized long")
	a.fill(strategy.Sell, 4, 120, 0)
	near(t, a.cash, 1060, "realized long")
	if a.qty != 0 {
		t.Fatal("flat")
	}

	a.fill(strategy.Sell, 1, 100, 0.001)
	near(t, a.cash, 1060-0.1, "fee")
	near(t, a.equity(90), 1060-0.1+10, "short profits as the price falls")
	a.fill(strategy.Buy, 1, 90, 0)
	near(t, a.cash, 1069.9, "realized short")
}

// scripted is a strategy that returns pre-set orders on given bars.
type scripted map[int][]strategy.Order

type runner struct {
	script scripted
	i      int
}

func (r *runner) Warmup(data.Kline) {}

func (r *runner) OnBar(data.Kline, float64) []strategy.Order {
	r.i++
	return r.script[r.i]
}

func TestRunRoundsAndDrawdown(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	closes := []float64{100, 110, 90, 95, 80}
	var bars []data.Kline
	for i, c := range closes {
		bars = append(bars, data.Kline{Time: t0.Add(time.Duration(i) * time.Hour), Open: c, High: c, Low: c, Close: c})
	}
	r := &runner{script: scripted{
		1: {{Side: strategy.Buy, Qty: 1}},
		2: {{Side: strategy.Sell, Qty: 1}}, // +10
		3: {{Side: strategy.Sell, Qty: 2}}, // short at 90, open at the end (80): +20
	}}
	res := Run(bars, r, Config{Capital: 1000, Start: t0})

	if len(res.Rounds) != 2 {
		t.Fatalf("want 2 rounds, got %d", len(res.Rounds))
	}
	near(t, res.Rounds[0].NetProfit, 10, "first round")
	near(t, res.Rounds[1].NetProfit, 20, "open short marked to market")
	near(t, res.NetProfit, 30, "net profit")
	near(t, res.OpenQty, -2, "open position")
	// equity 1000, 1010, 1010, 1000, 1030: drawdown 10/1010
	near(t, res.MaxDrawdown, 1000.0/1010-1, "max drawdown")
	near(t, res.BuyAndHold, -0.2, "buy and hold")
}
