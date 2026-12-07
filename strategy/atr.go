package strategy

import (
	"math"

	"goldline/data"
)

// ATR is the Average True Range with Wilder's smoothing: the first value is the
// mean of the first Window true ranges, then atr = (atr × (n-1) + tr) / n.
type ATR struct {
	Window int
	Value  float64

	count     int
	sum       float64
	prevClose float64
}

func (a *ATR) Update(k data.Kline) {
	tr := k.High - k.Low
	if a.count > 0 {
		tr = math.Max(tr, math.Max(math.Abs(k.High-a.prevClose), math.Abs(k.Low-a.prevClose)))
	}
	a.prevClose = k.Close
	a.count++

	n := float64(a.Window)
	switch {
	case a.count < a.Window:
		a.sum += tr
	case a.count == a.Window:
		a.sum += tr
		a.Value = a.sum / n
	default:
		a.Value = (a.Value*(n-1) + tr) / n
	}
}

func (a *ATR) Ready() bool {
	return a.count >= a.Window
}
