package scalp

import (
	"math"

	"goldline/data"
)

// The indicators follow MetaTrader 5's built-in ones, so that the values match
// what the EA sees in MT5 (after the warm-up: the first values differ only by
// how each one is seeded).

// EMA is iMA(..., MODE_EMA, PRICE_CLOSE): seeded with the first price, then
// ema = price·k + ema·(1-k), k = 2/(n+1).
type EMA struct {
	Period int
	Value  float64
	count  int
}

func (e *EMA) Update(price float64) {
	e.count++
	if e.count == 1 {
		e.Value = price
		return
	}
	k := 2 / float64(e.Period+1)
	e.Value = price*k + e.Value*(1-k)
}

func (e *EMA) Ready() bool { return e.count >= e.Period }

// RSI is iRSI: the first value averages the first Period changes, then
// Wilder's smoothing.
type RSI struct {
	Period int
	Value  float64

	count      int
	prev       float64
	gain       float64
	loss       float64
	sumG, sumL float64
}

func (r *RSI) Update(price float64) {
	r.count++
	if r.count == 1 {
		r.prev = price
		return
	}
	d := price - r.prev
	r.prev = price
	g, l := math.Max(d, 0), math.Max(-d, 0)
	n := float64(r.Period)
	switch changes := r.count - 1; {
	case changes < r.Period:
		r.sumG += g
		r.sumL += l
		return
	case changes == r.Period:
		r.gain, r.loss = (r.sumG+g)/n, (r.sumL+l)/n
	default:
		r.gain = (r.gain*(n-1) + g) / n
		r.loss = (r.loss*(n-1) + l) / n
	}
	switch {
	case r.loss == 0 && r.gain == 0:
		r.Value = 50
	case r.loss == 0:
		r.Value = 100
	default:
		r.Value = 100 - 100/(1+r.gain/r.loss)
	}
}

func (r *RSI) Ready() bool { return r.count > r.Period }

// ATR is iATR: the simple average of the last Period true ranges (MT5 does not
// use Wilder's smoothing here). The first bar's true range is high - low.
type ATR struct {
	Period int
	Value  float64

	trs       []float64
	sum       float64
	prevClose float64
	started   bool
}

func (a *ATR) Update(k data.Kline) {
	tr := k.High - k.Low
	if a.started {
		tr = math.Max(k.High, a.prevClose) - math.Min(k.Low, a.prevClose)
	}
	a.started = true
	a.prevClose = k.Close
	a.trs = append(a.trs, tr)
	a.sum += tr
	if len(a.trs) > a.Period {
		a.sum -= a.trs[0]
		a.trs = a.trs[1:]
	}
	a.Value = a.sum / float64(len(a.trs))
}

func (a *ATR) Ready() bool { return len(a.trs) >= a.Period }

// ADX is iADXWilder (Wilder true) or iADX (Wilder false), with +DI and -DI.
//
//   - iADXWilder smooths the true range, +DM and -DM with Wilder's moving
//     average (seeded with their simple average), takes the DIs from them and
//     smooths DX the same way.
//   - iADX takes +DM/TR and -DM/TR bar by bar (×100) and smooths them, and DX,
//     with an exponential average of k = 2/(n+1).
type ADX struct {
	Period int
	Wilder bool

	Value, PDI, NDI float64

	count        int
	prev         data.Kline
	tr, pdm, ndm wilderMA
	adx          wilderMA
	ePDI, eNDI   float64
	eADX         float64
}

// wilderMA is MT5's SmoothedMA: the mean of the first n values, then
// (prev·(n-1) + v) / n.
type wilderMA struct {
	n     int
	count int
	sum   float64
	v     float64
}

func (w *wilderMA) add(v float64) {
	w.count++
	if w.count <= w.n {
		w.sum += v
		w.v = w.sum / float64(w.count)
		return
	}
	w.v = (w.v*float64(w.n-1) + v) / float64(w.n)
}

func (w *wilderMA) ready() bool { return w.count >= w.n }

func (a *ADX) Update(k data.Kline) {
	a.count++
	if a.count == 1 {
		a.prev = k
		a.tr.n, a.pdm.n, a.ndm.n, a.adx.n = a.Period, a.Period, a.Period, a.Period
		return
	}
	p := a.prev
	a.prev = k
	up, down := k.High-p.High, p.Low-k.Low
	up, down = math.Max(up, 0), math.Max(down, 0)
	switch {
	case up > down:
		down = 0
	case up < down:
		up = 0
	default:
		up, down = 0, 0
	}
	tr := math.Max(k.High, p.Close) - math.Min(k.Low, p.Close)

	if a.Wilder {
		a.tr.add(tr)
		a.pdm.add(up)
		a.ndm.add(down)
		if a.tr.v != 0 {
			a.PDI = 100 * a.pdm.v / a.tr.v
			a.NDI = 100 * a.ndm.v / a.tr.v
		} else {
			a.PDI, a.NDI = 0, 0
		}
		a.adx.add(dx(a.PDI, a.NDI))
		a.Value = a.adx.v
		return
	}

	var pd, nd float64
	if tr != 0 {
		pd, nd = 100*up/tr, 100*down/tr
	}
	kk := 2 / float64(a.Period+1)
	if a.count == 2 {
		a.ePDI, a.eNDI = pd, nd
		a.eADX = dx(pd, nd)
	} else {
		a.ePDI = pd*kk + a.ePDI*(1-kk)
		a.eNDI = nd*kk + a.eNDI*(1-kk)
		a.eADX = dx(a.ePDI, a.eNDI)*kk + a.eADX*(1-kk)
	}
	a.PDI, a.NDI, a.Value = a.ePDI, a.eNDI, a.eADX
}

func dx(pdi, ndi float64) float64 {
	if s := pdi + ndi; s != 0 {
		return 100 * math.Abs(pdi-ndi) / s
	}
	return 0
}

// Ready: two periods of bars, so that the ADX has been smoothed once.
func (a *ADX) Ready() bool { return a.count > 2*a.Period }
