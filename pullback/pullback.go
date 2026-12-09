// Package pullback is the 结构回抽 (swing pullback) strategy, the Go version of
// mql5/GoldlineSwingPullback.mq5. It only produces signals; it never trades.
//
// Structure (on the structure interval, e.g. 5m, closed bars only): swing
// points by ZigZag — an extreme becomes a swing high (low) once the price has
// moved back from it by ZZATR × ATR. Highs and lows alternate and never change
// once confirmed. The trend is down when the last three highs and the last
// three lows each step down by at least TolATR × ATR, up when they step up; a
// price beyond the last swing high (low) breaks a down (up) structure.
//
// Entry (on the entry interval, e.g. 1m, at each close), a short:
//   - the structure is down and not broken;
//   - the bar's high reached the pullback zone: from the low of the current
//     down leg plus ZoneFrac × (last swing high − that low) up to the last
//     swing high;
//   - the upward momentum fades: within the last PeakLookback bars RSI went
//     above RSIPeak, this bar's RSI is below the previous one and (with
//     RequireCandle) the bar closed down.
//
// The reference stop is the swing high plus SLBufATR × ATR, the target the low
// of the leg. Longs mirror it. With OnePerLeg one signal per side and leg.
// Every signal is then followed on the entry bars until its stop or target is
// hit (the stop first when a bar touches both) for a rough hit rate, without
// spread or slippage.
package pullback

import (
	"fmt"
	"math"
	"time"

	"goldline/data"
)

type Params struct {
	ATRPeriod int     // ATR of the structure interval (simple average of true ranges, as MT5)
	ZZATR     float64 // reversal needed to confirm a swing, in ATR
	TolATR    float64 // "lower" / "higher" by at least this many ATR

	Short, Long   bool
	ZoneFrac      float64 // the zone starts this fraction of the leg back towards the swing
	RSIPeriod     int     // RSI of the entry interval (Wilder, as MT5)
	RSIPeak       float64 // short: RSI went above this within PeakLookback bars
	RSITrough     float64 // long: RSI went below this
	PeakLookback  int
	RequireCandle bool    // also a down (up) close for a short (long)
	SLBufATR      float64 // reference stop beyond the swing, in ATR
	OnePerLeg     bool
}

func DefaultParams() Params {
	return Params{
		ATRPeriod: 14, ZZATR: 2, TolATR: 0.2,
		Short: true, Long: true, ZoneFrac: 0.5, RSIPeriod: 14, RSIPeak: 60, RSITrough: 40,
		PeakLookback: 5, RequireCandle: true, SLBufATR: 0.3, OnePerLeg: true,
	}
}

func (p Params) Validate() error {
	switch {
	case p.ATRPeriod < 1 || p.RSIPeriod < 2:
		return fmt.Errorf("atr period must be at least 1 and rsi period at least 2")
	case p.ZZATR <= 0:
		return fmt.Errorf("zz (ATR multiple) must be positive")
	case p.ZoneFrac < 0 || p.ZoneFrac >= 1:
		return fmt.Errorf("zone must be within [0, 1)")
	case p.TolATR < 0 || p.SLBufATR < 0:
		return fmt.Errorf("tol and slbuf must not be negative")
	}
	return nil
}

// Swing is a confirmed swing point.
type Swing struct {
	Time      time.Time // open time of the bar that made it
	Price     float64
	High      bool
	Confirmed time.Time // close time of the bar that confirmed it
}

// Signal is a pullback entry.
type Signal struct {
	Side         int // -1 short, 1 long
	Time         time.Time
	Entry        float64
	Stop, Target float64
	ZoneLow      float64
	ZoneHigh     float64
	RSI          float64
	Structure    string
	open         bool
}

// RR is the reward to risk ratio of s.
func (s Signal) RR() float64 {
	return (s.Target - s.Entry) / (s.Entry - s.Stop)
}

// Outcome is a signal whose stop or target was hit.
type Outcome struct {
	Signal Signal
	Target bool // else the stop
	At     time.Time
	R      float64
}

// Update is what an entry bar produced.
type Update struct {
	TrendChanged bool
	Signal       *Signal
	Outcomes     []Outcome
}

type Engine struct {
	P Params

	Highs, Lows []Swing // last ones, oldest first

	// ZigZag
	dir          int // 0 none yet, 1 rising (looking for a high), -1 falling
	ext          float64
	extT         time.Time
	hiExt, loExt float64
	hiT, loT     time.Time

	legID, shortLeg, longLeg int

	// ATR of the structure interval
	ATR       float64
	prevClose float64
	trs       []float64

	// RSI of the entry interval
	RSI           float64
	rsiPrev       float64
	gains, losses float64
	rsiN          int
	rsiHist       []float64

	Trend     int // -1 down, 1 up, 0 none
	TrendDesc string
	ZoneSide  int
	ZoneLow   float64
	ZoneHigh  float64

	signals               []*Signal
	Signals, Wins, Losses int
	SumR                  float64
}

func New(p Params) (*Engine, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &Engine{P: p, shortLeg: -1, longLeg: -1, TrendDesc: "摆动点不够"}, nil
}

// StructBar feeds a closed bar of the structure interval and returns the swing
// points it confirmed. interval is the bar's length.
func (e *Engine) StructBar(k data.Kline, interval time.Duration) []Swing {
	if e.prevClose > 0 {
		tr := math.Max(k.High, e.prevClose) - math.Min(k.Low, e.prevClose)
		e.trs = append(e.trs, tr)
		if len(e.trs) > e.P.ATRPeriod {
			e.trs = e.trs[1:]
		}
		if len(e.trs) == e.P.ATRPeriod {
			sum := 0.0
			for _, v := range e.trs {
				sum += v
			}
			e.ATR = sum / float64(e.P.ATRPeriod)
		}
	}
	e.prevClose = k.Close
	if e.ATR <= 0 {
		return nil
	}
	return e.zigzag(k, k.Time.Add(interval))
}

func (e *Engine) zigzag(k data.Kline, done time.Time) []Swing {
	thr := e.P.ZZATR * e.ATR
	var out []Swing
	add := func(high bool, t time.Time, p float64) {
		s := Swing{Time: t, Price: p, High: high, Confirmed: done}
		if high {
			e.Highs = keep(append(e.Highs, s))
		} else {
			e.Lows = keep(append(e.Lows, s))
		}
		e.legID++
		out = append(out, s)
	}
	switch e.dir {
	case 0:
		if e.hiT.IsZero() || k.High > e.hiExt {
			e.hiExt, e.hiT = k.High, k.Time
		}
		if e.loT.IsZero() || k.Low < e.loExt {
			e.loExt, e.loT = k.Low, k.Time
		}
		switch {
		case e.hiT.Before(k.Time) && e.hiExt-k.Low >= thr:
			add(true, e.hiT, e.hiExt)
			e.dir, e.ext, e.extT = -1, k.Low, k.Time
		case e.loT.Before(k.Time) && k.High-e.loExt >= thr:
			add(false, e.loT, e.loExt)
			e.dir, e.ext, e.extT = 1, k.High, k.Time
		}
	case -1:
		if k.Low < e.ext {
			e.ext, e.extT = k.Low, k.Time
		} else if k.High-e.ext >= thr {
			add(false, e.extT, e.ext)
			e.dir, e.ext, e.extT = 1, k.High, k.Time
		}
	default:
		if k.High > e.ext {
			e.ext, e.extT = k.High, k.Time
		} else if e.ext-k.Low >= thr {
			add(true, e.extT, e.ext)
			e.dir, e.ext, e.extT = -1, k.Low, k.Time
		}
	}
	return out
}

func keep(s []Swing) []Swing {
	if len(s) > 10 {
		return s[len(s)-10:]
	}
	return s
}

// updateTrend classifies the structure at price and sets the pullback zone.
func (e *Engine) updateTrend(price float64) bool {
	nh, nl := len(e.Highs), len(e.Lows)
	trend, desc := 0, "摆动点不够"
	if nh >= 3 && nl >= 3 {
		tol := e.P.TolATR * e.ATR
		h1, h2, h3 := e.Highs[nh-3].Price, e.Highs[nh-2].Price, e.Highs[nh-1].Price
		l1, l2, l3 := e.Lows[nl-3].Price, e.Lows[nl-2].Price, e.Lows[nl-1].Price
		hs := fmt.Sprintf("H %s → %s → %s", px(h1), px(h2), px(h3))
		ls := fmt.Sprintf("L %s → %s → %s", px(l1), px(l2), px(l3))
		down := h2 < h1-tol && h3 < h2-tol && l2 < l1-tol && l3 < l2-tol
		up := h2 > h1+tol && h3 > h2+tol && l2 > l1+tol && l3 > l2+tol
		switch {
		case down && price > h3:
			desc = fmt.Sprintf("下跌结构被破坏: 价格 %s 涨破最近高点 %s | %s | %s", px(price), px(h3), hs, ls)
		case up && price < l3:
			desc = fmt.Sprintf("上涨结构被破坏: 价格 %s 跌破最近低点 %s | %s | %s", px(price), px(l3), hs, ls)
		case down:
			trend, desc = -1, "下跌 | "+hs+" | "+ls
		case up:
			trend, desc = 1, "上涨 | "+hs+" | "+ls
		default:
			desc = "不明 | " + hs + " | " + ls
		}
	}
	changed := trend != e.Trend
	e.Trend, e.TrendDesc = trend, desc

	e.ZoneSide, e.ZoneLow, e.ZoneHigh = 0, 0, 0
	switch trend {
	case -1:
		h := e.Highs[nh-1].Price
		low := e.legLow()
		if h > low {
			e.ZoneSide, e.ZoneHigh, e.ZoneLow = -1, h, low+e.P.ZoneFrac*(h-low)
		}
	case 1:
		l := e.Lows[nl-1].Price
		high := e.legHigh()
		if high > l {
			e.ZoneSide, e.ZoneLow, e.ZoneHigh = 1, l, high-e.P.ZoneFrac*(high-l)
		}
	}
	return changed
}

// legLow is the low of the current down leg: the last swing low while rising
// back from it, the running extreme while still falling.
func (e *Engine) legLow() float64 {
	last := e.Lows[len(e.Lows)-1].Price
	if e.dir < 0 {
		return math.Min(e.ext, last)
	}
	return last
}

func (e *Engine) legHigh() float64 {
	last := e.Highs[len(e.Highs)-1].Price
	if e.dir > 0 {
		return math.Max(e.ext, last)
	}
	return last
}

func (e *Engine) updateRSI(close float64) {
	if e.rsiN == 0 {
		e.rsiPrev, e.rsiN = close, 1
		return
	}
	d := close - e.rsiPrev
	e.rsiPrev = close
	g, l := math.Max(d, 0), math.Max(-d, 0)
	n := float64(e.P.RSIPeriod)
	switch {
	case e.rsiN < e.P.RSIPeriod:
		e.gains += g
		e.losses += l
		e.rsiN++
		return
	case e.rsiN == e.P.RSIPeriod:
		e.gains, e.losses = (e.gains+g)/n, (e.losses+l)/n
		e.rsiN++
	default:
		e.gains, e.losses = (e.gains*(n-1)+g)/n, (e.losses*(n-1)+l)/n
	}
	if e.losses == 0 {
		e.RSI = 100
	} else {
		e.RSI = 100 - 100/(1+e.gains/e.losses)
	}
	look := max(2, e.P.PeakLookback)
	e.rsiHist = append(e.rsiHist, e.RSI)
	if len(e.rsiHist) > look {
		e.rsiHist = e.rsiHist[len(e.rsiHist)-look:]
	}
}

// EntryBar feeds a closed bar of the entry interval; price is the current
// price (the structure break check and the signal's entry). Signals are only
// produced when trade is true (false while warming up).
func (e *Engine) EntryBar(k data.Kline, price float64, trade bool) Update {
	var u Update
	e.updateRSI(k.Close)
	u.TrendChanged = e.updateTrend(price)
	u.Outcomes = e.track(k)
	look := max(2, e.P.PeakLookback)
	if !trade || e.ZoneSide == 0 || len(e.rsiHist) < look {
		return u
	}
	rsi, prev := e.rsiHist[len(e.rsiHist)-1], e.rsiHist[len(e.rsiHist)-2]
	peak, trough := e.rsiHist[0], e.rsiHist[0]
	for _, v := range e.rsiHist {
		peak, trough = math.Max(peak, v), math.Min(trough, v)
	}
	switch {
	case e.ZoneSide < 0 && e.P.Short && (!e.P.OnePerLeg || e.shortLeg != e.legID):
		inZone := k.High >= e.ZoneLow && k.High <= e.ZoneHigh
		weak := peak >= e.P.RSIPeak && rsi < prev && (!e.P.RequireCandle || k.Close < k.Open)
		if inZone && weak {
			u.Signal = e.signal(-1, k, price, rsi)
		}
	case e.ZoneSide > 0 && e.P.Long && (!e.P.OnePerLeg || e.longLeg != e.legID):
		inZone := k.Low <= e.ZoneHigh && k.Low >= e.ZoneLow
		weak := trough <= e.P.RSITrough && rsi > prev && (!e.P.RequireCandle || k.Close > k.Open)
		if inZone && weak {
			u.Signal = e.signal(1, k, price, rsi)
		}
	}
	return u
}

func (e *Engine) signal(side int, k data.Kline, price, rsi float64) *Signal {
	s := &Signal{Side: side, Time: k.Time, Entry: price, ZoneLow: e.ZoneLow, ZoneHigh: e.ZoneHigh, RSI: rsi,
		Structure: e.TrendDesc, open: true}
	if side < 0 {
		s.Stop, s.Target = e.ZoneHigh+e.P.SLBufATR*e.ATR, e.legLow()
	} else {
		s.Stop, s.Target = e.ZoneLow-e.P.SLBufATR*e.ATR, e.legHigh()
	}
	f := float64(side)
	if f*(price-s.Stop) <= 0 || f*(s.Target-price) <= 0 {
		return nil // already past the stop or the target
	}
	if side < 0 {
		e.shortLeg = e.legID
	} else {
		e.longLeg = e.legID
	}
	e.Signals++
	e.signals = append(e.signals, s)
	return s
}

// track follows the open signals on a closed entry bar after theirs.
func (e *Engine) track(k data.Kline) []Outcome {
	var out []Outcome
	kept := e.signals[:0]
	for _, s := range e.signals {
		if !k.Time.After(s.Time) {
			kept = append(kept, s)
			continue
		}
		stop := (s.Side < 0 && k.High >= s.Stop) || (s.Side > 0 && k.Low <= s.Stop)
		target := (s.Side < 0 && k.Low <= s.Target) || (s.Side > 0 && k.High >= s.Target)
		switch {
		case stop:
			e.Losses++
			e.SumR--
			out = append(out, Outcome{Signal: *s, At: k.Time, R: -1})
		case target:
			e.Wins++
			e.SumR += s.RR()
			out = append(out, Outcome{Signal: *s, Target: true, At: k.Time, R: s.RR()})
		default:
			kept = append(kept, s)
		}
	}
	e.signals = kept
	return out
}

// Open is the number of signals still followed.
func (e *Engine) Open() int { return len(e.signals) }

func px(v float64) string { return fmt.Sprintf("%.6g", v) }
