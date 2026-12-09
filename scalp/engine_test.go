package scalp

import (
	"math"
	"testing"
	"time"

	"goldline/data"
)

var t0 = time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC) // 10:00 server time (UTC+2)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestRSIAndATR(t *testing.T) {
	r := RSI{Period: 3}
	for _, c := range []float64{10, 11, 12, 11} { // gains 1, 1, loss 1
		r.Update(c)
	}
	if !r.Ready() || !near(r.Value, 100*(2.0/3)/(2.0/3+1.0/3)) {
		t.Fatalf("rsi %v", r.Value)
	}
	r.Update(12) // Wilder: gain (2/3·2 + 1)/3, loss (1/3·2)/3
	g, l := (2.0/3*2+1)/3, (1.0/3*2)/3
	if !near(r.Value, 100-100/(1+g/l)) {
		t.Fatalf("rsi %v", r.Value)
	}

	a := ATR{Period: 2}
	a.Update(data.Kline{High: 11, Low: 9, Close: 10})    // tr 2
	a.Update(data.Kline{High: 13, Low: 12, Close: 12})   // tr max(13,10)-min(12,10) = 3
	a.Update(data.Kline{High: 12.5, Low: 12, Close: 12}) // tr 0.5
	if !near(a.Value, (3+0.5)/2) {
		t.Fatalf("atr %v: a simple mean of the last 2", a.Value)
	}

	e := EMA{Period: 3}
	for _, c := range []float64{10, 12} {
		e.Update(c)
	}
	if !near(e.Value, 12*0.5+10*0.5) {
		t.Fatalf("ema %v", e.Value)
	}
}

func TestADXFollowsTheTrend(t *testing.T) {
	for _, wilder := range []bool{true, false} {
		a := ADX{Period: 5, Wilder: wilder}
		p := 100.0
		for i := 0; i < 40; i++ { // steady rise
			a.Update(data.Kline{High: p + 1, Low: p - 0.5, Close: p + 0.8})
			p++
		}
		if !a.Ready() || a.PDI <= a.NDI || a.Value < 50 {
			t.Fatalf("wilder %v: adx %.1f +di %.1f -di %.1f", wilder, a.Value, a.PDI, a.NDI)
		}
	}
}

// loose are the parameters with the filters off, to test the signal alone.
func loose() Params {
	p := DefaultParams()
	p.EMAPeriod, p.RSIPeriod, p.ATRPeriod, p.ADXPeriod = 5, 3, 3, 3
	p.TrendFilter = false
	p.ADXMax = 0
	p.ATRMinFrac, p.ATRMaxFrac = 0, 0
	return p
}

// feed sends closes as one-minute bars from t, returning the last signal.
func feed(e *Engine, t time.Time, closes ...float64) (*Signal, time.Time) {
	var s *Signal
	prev := closes[0]
	for _, c := range closes {
		k := data.Kline{Time: t, Open: prev, High: math.Max(prev, c) + 0.1, Low: math.Min(prev, c) - 0.1, Close: c}
		t = t.Add(time.Minute)
		s = e.Bar(k, t, true)
		prev = c
	}
	return s, t
}

func TestShortOnTheCrossBackBelow70(t *testing.T) {
	e, err := New(loose())
	if err != nil {
		t.Fatal(err)
	}
	// flat, then a rally: RSI over 70 and the close above the EMA
	s, at := feed(e, t0, 100, 100, 100, 100, 100, 100, 100, 100, 101, 102, 103, 104)
	if s != nil {
		t.Fatalf("signal while rising: %+v", s)
	}
	if e.Last.RSI < 70 || e.Last.Close <= e.Last.EMA {
		t.Fatalf("setup: rsi %.1f close %.2f ema %.2f", e.Last.RSI, e.Last.Close, e.Last.EMA)
	}
	// a dip: RSI back under 70, still above the EMA: short
	s, _ = feed(e, at, 103)
	if s == nil || s.Side != -1 {
		t.Fatalf("no short: rsi %.1f → %.1f, ema %.2f", e.Last.PrevRSI, e.Last.RSI, e.Last.EMA)
	}
	if !near(s.Stop, 103*1.002) || !near(s.Target, 103-103*0.002*0.55) {
		t.Fatalf("levels %+v", s)
	}
}

func TestNoShortBelowTheEMA(t *testing.T) {
	p := loose()
	p.EMAPeriod = 2 // hugs the price: after the dip the close is below it
	e, _ := New(p)
	s, at := feed(e, t0, 100, 100, 100, 100, 100, 100, 101, 102, 103, 104)
	if s != nil {
		t.Fatal(s)
	}
	s, _ = feed(e, at, 101)
	if s != nil || e.Last.Close >= e.Last.EMA {
		t.Fatalf("short below the EMA: %+v (close %.2f ema %.2f)", s, e.Last.Close, e.Last.EMA)
	}
}

func TestTrendFilterBlocksShortsInAnUptrend(t *testing.T) {
	p := loose()
	p.TrendFilter, p.TrendEMAPeriod, p.TrendSlopeBars = true, 2, 1
	e, _ := New(p)
	for i, c := range []float64{90, 95, 100} { // a rising trend EMA
		e.TrendBar(data.Kline{Time: t0.Add(time.Duration(i-3) * 15 * time.Minute), Close: c})
	}
	_, at := feed(e, t0, 100, 100, 100, 100, 100, 100, 100, 100, 101, 102, 103, 104)
	if s, _ := feed(e, at, 103); s != nil {
		t.Fatalf("short against the trend: %+v", s)
	}
	if e.Last.Trend != 1 {
		t.Fatalf("trend %d", e.Last.Trend)
	}
}

func TestADXBlocksBothSides(t *testing.T) {
	p := loose()
	p.ADXMax, p.DIMax = 45, 1 // any DI ≥ 1: always blocked
	e, _ := New(p)
	_, at := feed(e, t0, 100, 100, 100, 100, 100, 100, 100, 100, 101, 102, 103, 104)
	if s, _ := feed(e, at, 103); s != nil {
		t.Fatalf("signal with the ADX filter: %+v", s)
	}
	if e.Last.Block == "" {
		t.Fatal("no block reason")
	}
}

func TestStopsInARowHaltTheDay(t *testing.T) {
	p := loose()
	p.MaxSLPerDay, p.MinGap = 2, time.Minute
	e, _ := New(p)
	e.newDay(t0)
	at := t0
	stop := func() {
		e.Opened(Position{Side: 1, Opened: at})
		at = at.Add(5 * time.Minute)
		e.Closed(ExitStop, at)
	}
	stop()
	if e.SLToday != 1 || e.Halted {
		t.Fatalf("after one stop: %d %v", e.SLToday, e.Halted)
	}
	if b := e.block(at.Add(30*time.Second), Snapshot{}); b == "" {
		t.Error("no gap after a stop")
	}
	e.Opened(Position{Side: 1, Opened: at})
	e.Closed(ExitTarget, at.Add(time.Minute)) // a take profit resets the count
	if e.SLToday != 0 {
		t.Fatalf("take profit did not reset: %d", e.SLToday)
	}
	stop()
	stop()
	if !e.Halted {
		t.Fatal("not halted after 2 stops in a row")
	}
	// the next server day starts at 22:00 UTC
	e.newDay(time.Date(2026, 12, 9, 22, 0, 0, 0, time.UTC))
	if e.Halted || e.SLToday != 0 || e.Day != "2026-12-10" {
		t.Fatalf("new day: %v %d %s", e.Halted, e.SLToday, e.Day)
	}
}

func TestBacktestStopWinsTiesAndFees(t *testing.T) {
	p := loose()
	p.MaxHold = 0
	var minutes []data.Kline
	at := t0
	prev := 100.0
	for _, c := range []float64{100, 100, 100, 100, 100, 100, 100, 100, 101, 102, 103, 104, 103} {
		minutes = append(minutes, data.Kline{Time: at, Open: prev, High: math.Max(prev, c) + 0.1, Low: math.Min(prev, c) - 0.1, Close: c})
		at = at.Add(time.Minute)
		prev = c
	}
	// the short is opened at 103 (stop 103.206, target 102.8867): the next
	// minute reaches both
	minutes = append(minutes, data.Kline{Time: at, Open: 103, High: 103.3, Low: 102.5, Close: 103})
	c := Costs{Taker: 0.0005, Maker: 0.0002, TPLimit: true}
	ts, err := Backtest(minutes, time.Minute, 15*time.Minute, p, c, 1030, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 1 {
		t.Fatalf("trades %+v", ts)
	}
	tr := ts[0]
	if tr.Kind != ExitStop || tr.Side != -1 || !near(tr.Exit, 103*1.002) {
		t.Fatalf("trade %+v", tr)
	}
	qty := 1030 / 103.0
	if !near(tr.Gross, -(tr.Exit-103)*qty) || !near(tr.Fees, 103*qty*0.0005+tr.Exit*qty*0.0005) {
		t.Fatalf("gross %v fees %v", tr.Gross, tr.Fees)
	}
}

func TestBucket(t *testing.T) {
	b := &bucket{iv: 5 * time.Minute}
	var got []data.Kline
	for i := 0; i < 12; i++ {
		m := data.Kline{Time: t0.Add(time.Duration(i) * time.Minute), Open: float64(i), High: float64(i) + 1, Low: float64(i), Close: float64(i)}
		if k, ok := b.add(m); ok {
			got = append(got, k)
		}
	}
	if len(got) != 2 || got[0].Open != 0 || got[0].Close != 4 || got[0].High != 5 || got[1].Time != t0.Add(5*time.Minute) {
		t.Fatalf("%+v", got)
	}
}

func TestFixedPercentTarget(t *testing.T) {
	p := loose()
	p.SLFrac, p.TPPriceFrac = 0.01, 0.007
	e, _ := New(p)
	stop, target := e.Levels(1, 4000)
	if !near(stop, 3960) || !near(target, 4028) {
		t.Fatalf("long: stop %v target %v", stop, target)
	}
	stop, target = e.Levels(-1, 4000)
	if !near(stop, 4040) || !near(target, 3972) {
		t.Fatalf("short: stop %v target %v", stop, target)
	}
	// a fixed order value makes a fixed profit and loss: 10000 USDT at 4000
	qty := 10000 / 4000.0
	if !near(qty*(4028-4000), 70) || !near(qty*(4000-3960), 100) {
		t.Fatal("pnl")
	}
}
