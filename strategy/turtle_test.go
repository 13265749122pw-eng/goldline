package strategy

import (
	"math"
	"testing"
	"time"

	"goldline/data"
)

func near(t *testing.T, got, want float64, msg string) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("%s: got %v, want %v", msg, got, want)
	}
}

// Long with the classic spacing: entry 4,000, N = 40, add every 0.5N, stop 2N.
func TestPositionLong(t *testing.T) {
	var p Position
	now := time.Now()
	p.add(Buy, 40, 4000, 1, 2, now)
	near(t, p.Stop, 3920, "first stop")
	near(t, p.NextAddPrice(0.5), 4020, "next add")
	if p.ShouldAdd(4019, 0.5) || !p.ShouldAdd(4020, 0.5) {
		t.Fatal("add level")
	}
	for _, price := range []float64{4020, 4040, 4060} {
		p.add(Buy, 999, price, 1, 2, now) // N stays the entry N
	}
	near(t, p.N, 40, "N fixed")
	near(t, p.Stop, 3980, "stop after 4 units")
	near(t, p.PnL(p.Stop), -200, "loss at the stop: -20-40-60-80")
	if p.StopHit(3981) || !p.StopHit(3980) {
		t.Fatal("stop")
	}
}

func TestPositionShort(t *testing.T) {
	var p Position
	p.add(Sell, 40, 4000, 1, 2, time.Now())
	near(t, p.Stop, 4080, "first stop")
	near(t, p.NextAddPrice(0.5), 3980, "next add")
	p.add(Sell, 40, 3980, 1, 2, time.Now())
	near(t, p.Stop, 4060, "stop")
	near(t, p.PnL(3800), 380, "profit when the price falls")
	if p.StopHit(4059) || !p.StopHit(4060) {
		t.Fatal("stop")
	}
}

func TestATRWilder(t *testing.T) {
	a := ATR{Window: 3}
	bars := []data.Kline{
		{High: 10, Low: 8, Close: 9},   // tr 2
		{High: 12, Low: 9, Close: 11},  // tr 3
		{High: 11, Low: 10, Close: 10}, // tr 1 -> first value (2+3+1)/3 = 2
		{High: 14, Low: 10, Close: 13}, // tr 4 -> (2*2+4)/3
	}
	for i, k := range bars {
		a.Update(k)
		if i == 1 && a.Ready() {
			t.Fatal("ready too early")
		}
	}
	near(t, a.Value, 8.0/3, "wilder smoothing")
}

func bar(t time.Time, o, h, l, c float64) data.Kline {
	return data.Kline{Time: t, Open: o, High: h, Low: l, Close: c}
}

// A flat range, a breakout up, a run that adds units, then a drop through the
// exit channel; then a breakdown that goes short.
func TestTurtleLongThenShort(t *testing.T) {
	p := DefaultTurtleParams()
	p.EntryWindow, p.ExitWindow, p.ATRWindow = 5, 3, 3
	p.MaxLeverage = 10
	tt, err := NewTurtle(p)
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	i := 0
	next := func(o, h, l, c float64) []Order {
		i++
		return tt.OnBar(bar(t0.Add(time.Duration(i)*time.Hour), o, h, l, c), 10000)
	}

	for range 6 { // range 99..101, ATR 2
		if o := next(100, 101, 99, 100); len(o) != 0 {
			t.Fatalf("no signal in the range, got %v", o)
		}
	}

	o := next(100, 103, 100, 102) // breakout above 101
	if len(o) != 1 || o[0].Side != Buy {
		t.Fatalf("want a long entry, got %v", o)
	}
	if !tt.Pos.Open() || tt.Pos.Side != Buy {
		t.Fatal("position not recorded")
	}
	n := tt.Pos.N
	near(t, o[0].Qty, 10000*0.01/n, "unit size")

	o = next(102, 104, 102, 102+0.5*n+0.01) // half an N higher: add
	if len(o) != 1 || o[0].Side != Buy || len(tt.Pos.Units) != 2 {
		t.Fatalf("want an add-on, got %v", o)
	}

	// close below the 3-bar low: exit everything
	qty := tt.Pos.Qty()
	o = next(103, 103, 98, 98.5)
	if len(o) == 0 || o[0].Side != Sell {
		t.Fatalf("want an exit, got %v", o)
	}
	near(t, o[0].Qty, qty, "exit closes all units")

	// the same bar is not below the 5-bar low (99), so no short yet; the next one is
	o = next(98.5, 98.6, 96, 96.5)
	if len(o) != 1 || o[0].Side != Sell || tt.Pos.Side != Sell {
		t.Fatalf("want a short entry, got %v", o)
	}
}

func TestTurtleLongOnly(t *testing.T) {
	p := DefaultTurtleParams()
	p.EntryWindow, p.ExitWindow, p.ATRWindow = 3, 2, 2
	p.Short = false
	tt, _ := NewTurtle(p)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 5 {
		tt.OnBar(bar(t0.Add(time.Duration(i)*time.Hour), 100, 101, 99, 100), 10000)
	}
	if o := tt.OnBar(bar(t0.Add(6*time.Hour), 100, 100, 90, 91), 10000); len(o) != 0 {
		t.Fatalf("short disabled, got %v", o)
	}
}

func TestLeverageCap(t *testing.T) {
	p := DefaultTurtleParams()
	p.EntryWindow, p.ExitWindow, p.ATRWindow = 3, 2, 2
	p.MaxLeverage = 1
	tt, _ := NewTurtle(p)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// tiny ATR (0.2) makes the planned unit huge: 10000 × 1% / 0.2 = 500 units of 100
	for i := range 5 {
		tt.OnBar(bar(t0.Add(time.Duration(i)*time.Hour), 100, 100.1, 99.9, 100), 10000)
	}
	o := tt.OnBar(bar(t0.Add(6*time.Hour), 100, 100.3, 100, 100.25), 10000)
	if len(o) != 1 {
		t.Fatalf("want an entry, got %v", o)
	}
	if o[0].Qty*100.25 > 10000*1.0001 {
		t.Fatalf("notional %v exceeds equity × leverage", o[0].Qty*100.25)
	}
}
