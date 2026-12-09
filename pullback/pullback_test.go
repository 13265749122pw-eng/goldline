package pullback

import (
	"math"
	"testing"
	"time"

	"goldline/data"
)

var t0 = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)

// path turns a list of closes into bars moving one step per bar between them:
// each bar opens at the previous close, with 0.2 of wick on both sides.
func path(start time.Time, iv time.Duration, points ...float64) []data.Kline {
	var out []data.Kline
	prev := points[0]
	t := start
	for _, p := range points[1:] {
		step := 1.0
		if p < prev {
			step = -1
		}
		for c := prev + step; ; c += step {
			o := c - step
			out = append(out, data.Kline{Time: t, Open: o, Close: c, High: math.Max(o, c) + 0.2, Low: math.Min(o, c) - 0.2})
			t = t.Add(iv)
			if c == p {
				break
			}
		}
		prev = p
	}
	return out
}

func testParams() Params {
	p := DefaultParams()
	p.ATRPeriod, p.RSIPeriod = 3, 3
	return p
}

// a staircase down: lower highs and lower lows, then a rally back
func downStairs(t *testing.T) *Engine {
	e, err := New(testParams())
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range path(t0, 5*time.Minute, 95, 100, 90, 96, 86, 92, 82, 88, 78, 84) {
		e.StructBar(k, 5*time.Minute)
	}
	return e
}

func prices(s []Swing) []float64 {
	var out []float64
	for _, x := range s {
		out = append(out, x.Price)
	}
	return out
}

func TestSwingsOfAStaircase(t *testing.T) {
	e := downStairs(t)
	// ATR = 1.4 (true range of a one-step bar), a swing needs 2.8 back
	if math.Abs(e.ATR-1.4) > 1e-9 {
		t.Fatalf("atr %g", e.ATR)
	}
	hs, ls := prices(e.Highs), prices(e.Lows)
	want := func(got []float64, w ...float64) bool {
		if len(got) != len(w) {
			return false
		}
		for i := range w {
			if math.Abs(got[i]-w[i]) > 1e-9 {
				return false
			}
		}
		return true
	}
	if !want(hs, 100.2, 96.2, 92.2, 88.2) || !want(ls, 89.8, 85.8, 81.8, 77.8) {
		t.Fatalf("highs %v lows %v", hs, ls)
	}
	// a swing is confirmed once the price is 2.8 back: the low of 77.8 by the
	// third bar up (high 81.2), not before
	l := e.Lows[3]
	if l.Confirmed.Sub(l.Time) != 4*5*time.Minute {
		t.Errorf("low %+v confirmed after %v", l, l.Confirmed.Sub(l.Time))
	}
}

func TestDownTrendSignalAndTarget(t *testing.T) {
	e := downStairs(t)
	m := t0.Add(24 * time.Hour)
	bar := func(o, h, l, c float64) data.Kline {
		k := data.Kline{Time: m, Open: o, High: h, Low: l, Close: c}
		m = m.Add(time.Minute)
		return k
	}
	// RSI warm-up on a rally below the zone: no signal
	for _, c := range []float64{79, 79.5, 80, 80.5, 81, 81.5, 82} {
		if u := e.EntryBar(bar(c-0.5, c+0.1, c-0.6, c), c, true); u.Signal != nil {
			t.Fatalf("signal below the zone %+v", u.Signal)
		}
	}
	if e.Trend != -1 || e.ZoneSide != -1 {
		t.Fatalf("trend %d %s", e.Trend, e.TrendDesc)
	}
	// zone: from 77.8 + 0.5 × (88.2 − 77.8) = 83 up to the swing high 88.2
	if math.Abs(e.ZoneLow-83) > 1e-9 || e.ZoneHigh != 88.2 {
		t.Fatalf("zone %g ~ %g", e.ZoneLow, e.ZoneHigh)
	}
	// into the zone, still rising: no signal (the momentum has not faded)
	if u := e.EntryBar(bar(82, 83.6, 81.9, 83.5), 83.5, true); u.Signal != nil {
		t.Fatalf("signal while rising %+v", u.Signal)
	}
	// in the zone, a down close and a lower RSI: short
	u := e.EntryBar(bar(83.5, 84, 82.9, 83), 83, true)
	s := u.Signal
	if s == nil {
		t.Fatalf("no signal: rsi %g, zone %g ~ %g", e.RSI, e.ZoneLow, e.ZoneHigh)
	}
	if s.Side != -1 || s.Entry != 83 || math.Abs(s.Stop-(88.2+0.3*1.4)) > 1e-9 || s.Target != 77.8 {
		t.Fatalf("signal %+v", s)
	}
	// one signal per leg
	if u := e.EntryBar(bar(83.4, 83.9, 82.5, 82.6), 82.6, true); u.Signal != nil {
		t.Fatalf("second signal in the leg %+v", u.Signal)
	}
	// the target is reached
	u = e.EntryBar(bar(82, 82.1, 77.5, 78), 78, true)
	if len(u.Outcomes) != 1 || !u.Outcomes[0].Target || e.Wins != 1 || e.Open() != 0 {
		t.Fatalf("outcomes %+v wins %d", u.Outcomes, e.Wins)
	}
	if r := u.Outcomes[0].R; math.Abs(r-(83-77.8)/(88.62-83)) > 1e-9 {
		t.Errorf("R %g", r)
	}
}

func TestBrokenStructureAndStop(t *testing.T) {
	e := downStairs(t)
	m := t0.Add(24 * time.Hour)
	for i, c := range []float64{78, 79, 80, 81, 82, 83, 84} {
		e.EntryBar(data.Kline{Time: m.Add(time.Duration(i) * time.Minute), Open: c - 0.5, High: c + 0.1, Low: c - 0.6, Close: c}, c, true)
	}
	s := e.EntryBar(data.Kline{Time: m.Add(7 * time.Minute), Open: 84.5, High: 85, Low: 83.5, Close: 83.6}, 83.6, true).Signal
	if s == nil {
		t.Fatal("no signal")
	}
	// the price runs through the swing high: the structure breaks, the stop is hit
	u := e.EntryBar(data.Kline{Time: m.Add(8 * time.Minute), Open: 84, High: 89, Low: 83.9, Close: 88.9}, 88.9, true)
	if e.Trend != 0 || e.ZoneSide != 0 {
		t.Errorf("trend %d %s", e.Trend, e.TrendDesc)
	}
	if !u.TrendChanged || len(u.Outcomes) != 1 || u.Outcomes[0].Target || e.Losses != 1 || e.SumR != -1 {
		t.Fatalf("update %+v losses %d", u, e.Losses)
	}
}

// an up staircase mirrors it: a long at the pullback
func TestUpTrendLong(t *testing.T) {
	e, _ := New(testParams())
	for _, k := range path(t0, 5*time.Minute, 105, 100, 110, 104, 114, 108, 118, 112, 122, 116) {
		e.StructBar(k, 5*time.Minute)
	}
	m := t0.Add(24 * time.Hour)
	var sig *Signal
	for i, c := range []float64{121, 120.5, 120, 119.5, 119, 118.5, 118, 117.5} {
		k := data.Kline{Time: m.Add(time.Duration(i) * time.Minute), Open: c + 0.5, High: c + 0.6, Low: c - 0.1, Close: c}
		if u := e.EntryBar(k, c, true); u.Signal != nil {
			t.Fatalf("signal while falling %+v", u.Signal)
		}
	}
	if e.Trend != 1 || e.ZoneSide != 1 {
		t.Fatalf("trend %d %s", e.Trend, e.TrendDesc)
	}
	k := data.Kline{Time: m.Add(10 * time.Minute), Open: 117.5, High: 118.2, Low: 116.9, Close: 118}
	if sig = e.EntryBar(k, 118, true).Signal; sig == nil || sig.Side != 1 || sig.Target != 122.2 {
		t.Fatalf("signal %+v zone %g ~ %g rsi %g", sig, e.ZoneLow, e.ZoneHigh, e.RSI)
	}
}

func TestRSIWilder(t *testing.T) {
	e, _ := New(testParams())
	for _, c := range []float64{10, 11, 12, 11} { // gains 1, 1, losses 1 over 3: 2/3 vs 1/3
		e.updateRSI(c)
	}
	if math.Abs(e.RSI-100*(2.0/3)/(2.0/3+1.0/3)) > 1e-9 {
		t.Fatalf("rsi %g", e.RSI)
	}
	e.updateRSI(12) // Wilder: gains (2/3·2 + 1)/3, losses (1/3·2)/3
	g, l := (2.0/3*2+1)/3, (1.0/3*2)/3
	if math.Abs(e.RSI-(100-100/(1+g/l))) > 1e-9 {
		t.Fatalf("rsi %g", e.RSI)
	}
}
