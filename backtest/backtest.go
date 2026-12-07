// Package backtest replays bars through a strategy with a futures-style
// account: one signed position, long or short, fees on every fill, and no
// funding payments.
package backtest

import (
	"math"
	"time"

	"goldline/data"
	"goldline/strategy"
)

// Strategy is what the backtest drives.
type Strategy interface {
	Warmup(k data.Kline)
	OnBar(k data.Kline, equity float64) []strategy.Order
}

type Config struct {
	Capital  float64
	FeeRate  float64   // per fill, e.g. 0.0005 for the Binance futures taker fee
	Slippage float64   // fraction of the price, against the order
	Start    time.Time // bars before Start only warm the strategy up
}

type Fill struct {
	Time   time.Time
	Side   strategy.Side
	Qty    float64
	Price  float64
	Fee    float64
	Reason string
}

// Round is one trade from flat to flat.
type Round struct {
	Side      strategy.Side
	Open      time.Time
	Close     time.Time
	Fills     int
	NetProfit float64 // after fees
}

type Point struct {
	Time   time.Time
	Equity float64
}

type Result struct {
	Fills       []Fill
	Rounds      []Round
	Equity      []Point
	NetProfit   float64
	Fees        float64
	MaxDrawdown float64 // fraction of the peak equity, negative
	BuyAndHold  float64 // price change over the traded bars
	OpenQty     float64 // signed position left at the end
}

type account struct {
	cash float64 // capital + realized profit - fees
	qty  float64 // signed position
	avg  float64 // average entry price
}

func (a *account) equity(price float64) float64 {
	return a.cash + a.qty*(price-a.avg)
}

// fill applies a trade and returns the fee.
func (a *account) fill(side strategy.Side, qty, price, feeRate float64) float64 {
	signed := float64(side) * qty
	fee := qty * price * feeRate
	a.cash -= fee

	switch {
	case a.qty == 0 || sameSign(a.qty, signed): // open or add
		a.avg = (a.avg*math.Abs(a.qty) + price*qty) / (math.Abs(a.qty) + qty)
		a.qty += signed
	default: // reduce, close or flip
		closed := math.Min(qty, math.Abs(a.qty))
		dir := 1.0
		if a.qty < 0 {
			dir = -1
		}
		a.cash += (price - a.avg) * closed * dir
		a.qty += signed
		switch {
		case math.Abs(a.qty) < 1e-12:
			a.qty, a.avg = 0, 0
		case !sameSign(a.qty, dir): // flipped: the rest opened at price
			a.avg = price
		}
	}
	return fee
}

func sameSign(a, b float64) bool {
	return (a > 0) == (b > 0)
}

// Run replays bars through s.
func Run(bars []data.Kline, s Strategy, cfg Config) Result {
	acc := account{cash: cfg.Capital}
	var res Result
	var round *Round
	var roundStartEquity float64
	var first, last data.Kline
	started := false

	for _, k := range bars {
		if k.Time.Before(cfg.Start) {
			s.Warmup(k)
			continue
		}
		if !started {
			first, started = k, true
		}
		last = k

		for _, o := range s.OnBar(k, acc.equity(k.Close)) {
			if o.Qty <= 0 {
				continue
			}
			px := k.Close * (1 + float64(o.Side)*cfg.Slippage)
			before := acc.equity(px)
			wasFlat := acc.qty == 0
			if wasFlat {
				round = &Round{Side: o.Side, Open: k.Time}
				roundStartEquity = before
			}
			fee := acc.fill(o.Side, o.Qty, px, cfg.FeeRate)
			res.Fees += fee
			res.Fills = append(res.Fills, Fill{Time: k.Time, Side: o.Side, Qty: o.Qty, Price: px, Fee: fee, Reason: o.Reason})
			round.Fills++

			if acc.qty == 0 {
				round.Close = k.Time
				round.NetProfit = acc.equity(px) - roundStartEquity
				res.Rounds = append(res.Rounds, *round)
				round = nil
			}
		}

		res.Equity = append(res.Equity, Point{Time: k.Time, Equity: acc.equity(k.Close)})
	}

	if !started {
		return res
	}
	if round != nil { // the open trade, marked to the last close
		round.NetProfit = acc.equity(last.Close) - roundStartEquity
		res.Rounds = append(res.Rounds, *round)
	}
	res.OpenQty = acc.qty
	res.NetProfit = acc.equity(last.Close) - cfg.Capital
	res.BuyAndHold = last.Close/first.Open - 1

	peak := cfg.Capital
	for _, p := range res.Equity {
		peak = math.Max(peak, p.Equity)
		res.MaxDrawdown = math.Min(res.MaxDrawdown, p.Equity/peak-1)
	}
	return res
}
