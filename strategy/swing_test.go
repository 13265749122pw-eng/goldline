package strategy

import (
	"math"
	"testing"
	"time"

	"goldline/data"
)

var t0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// barsHL builds 30m bars from high/low pairs; close is the midpoint.
func barsHL(hl ...[2]float64) []data.Kline {
	out := make([]data.Kline, len(hl))
	for i, x := range hl {
		mid := (x[0] + x[1]) / 2
		out[i] = data.Kline{Time: t0.Add(time.Duration(i) * 30 * time.Minute), Open: mid, High: x[0], Low: x[1], Close: mid}
	}
	return out
}

func TestPivots(t *testing.T) {
	bars := barsHL(
		[2]float64{100, 90},
		[2]float64{101, 89},
		[2]float64{105, 92}, // 2: swing high
		[2]float64{102, 91},
		[2]float64{101, 85}, // 4: swing low
		[2]float64{100, 88},
		[2]float64{99, 90},
	)
	hi, lo := Pivots(bars, 2)
	if hi != 2 || lo != 4 {
		t.Fatalf("hi %d lo %d", hi, lo)
	}
	// a swing point needs Frames closed bars on its right
	if hi, lo := Pivots(bars[:6], 2); hi != 2 || lo != -1 {
		t.Fatalf("partial: hi %d lo %d", hi, lo)
	}
	// equal highs are not a swing high
	bars[3].High = 105
	if hi, _ := Pivots(bars, 2); hi != -1 {
		t.Fatalf("tie: hi %d", hi)
	}
}

// swingBars has a swing high at 105 (bar 2) and a swing low at 85 (bar 4),
// preceded by enough flat-ish bars for ATR(3).
func swingBars() []data.Kline {
	return barsHL(
		[2]float64{100, 90},
		[2]float64{101, 89},
		[2]float64{105, 92},
		[2]float64{102, 91},
		[2]float64{101, 85},
		[2]float64{100, 88},
		[2]float64{99, 90},
	)
}

func testParams() SwingParams {
	p := DefaultSwingParams()
	p.ATRPeriod = 3
	p.ATRMinPct, p.ATRMaxPct = 0, 1
	p.UseEMA = false
	p.StopLoss = 0.02
	p.TrailingMult = 0.5 // trail 1%
	return p
}

func TestSwingArmsTradesAndTrails(t *testing.T) {
	s, _ := NewSwing(testParams())
	s.OnBar(swingBars(), nil)
	if !s.ATROK || s.BuyStop.Price != 105 || s.SellStop.Price != 85 {
		t.Fatalf("armed buy %+v sell %+v atr %v", s.BuyStop, s.SellStop, s.ATRPct)
	}
	if _, ok := s.OnPrice(104.9, true); ok {
		t.Fatal("below the level")
	}
	if _, ok := s.OnPrice(106, false); ok {
		t.Fatal("entries are closed")
	}
	sig, ok := s.OnPrice(105.2, true)
	if !ok || sig.Close || sig.Side != Buy || sig.Pivot != t0.Add(60*time.Minute) {
		t.Fatalf("entry %+v %v", sig, ok)
	}
	s.Opened(Buy, 1, 105.2, sig.Pivot, t0)
	if math.Abs(s.Pos.Stop-105.2*0.98) > 1e-9 || s.BuyStop.Armed() {
		t.Fatalf("pos %+v", s.Pos)
	}

	// 0.5% up: not yet trailing; 2% up: stop trails 1% below
	s.OnPrice(105.7, true)
	if math.Abs(s.Pos.Stop-105.2*0.98) > 1e-9 {
		t.Fatalf("trailed too early: %v", s.Pos.Stop)
	}
	s.OnPrice(107.3, true)
	if math.Abs(s.Pos.Stop-107.3*0.99) > 1e-9 {
		t.Fatalf("stop %v", s.Pos.Stop)
	}
	s.OnPrice(106.5, true) // never loosens
	if math.Abs(s.Pos.Stop-107.3*0.99) > 1e-9 {
		t.Fatalf("stop moved back: %v", s.Pos.Stop)
	}
	sig, ok = s.OnPrice(106.2, true)
	if !ok || !sig.Close || sig.Side != Sell {
		t.Fatalf("exit %+v %v", sig, ok)
	}
	s.Closed()

	// the same swing high is not traded again
	s.OnBar(swingBars(), nil)
	if s.BuyStop.Armed() || !s.SellStop.Armed() {
		t.Fatalf("after trade: buy %+v sell %+v", s.BuyStop, s.SellStop)
	}
}

func TestSwingShortStop(t *testing.T) {
	s, _ := NewSwing(testParams())
	s.OnBar(swingBars(), nil)
	sig, ok := s.OnPrice(84.9, true)
	if !ok || sig.Side != Sell {
		t.Fatalf("entry %+v", sig)
	}
	s.Opened(Sell, 2, 84.9, sig.Pivot, t0)
	if math.Abs(s.Pos.Stop-84.9*1.02) > 1e-9 {
		t.Fatalf("stop %v", s.Pos.Stop)
	}
	if _, ok := s.OnPrice(86, true); ok {
		t.Fatal("inside the stop")
	}
	sig, ok = s.OnPrice(86.6, true)
	if !ok || !sig.Close || sig.Side != Buy {
		t.Fatalf("stop %+v %v", sig, ok)
	}
}

func TestSwingDropsBrokenLevels(t *testing.T) {
	bars := append(swingBars(), data.Kline{Time: t0.Add(7 * 30 * time.Minute), Open: 99, High: 106, Low: 98, Close: 104})
	s, _ := NewSwing(testParams())
	s.OnBar(bars, nil)
	if s.BuyStop.Armed() {
		t.Fatalf("bar 7 already traded above the swing high: %+v", s.BuyStop)
	}
}

func TestSwingFilters(t *testing.T) {
	p := testParams()
	p.ATRMinPct = 0.5 // ATR is far below 50% of the price
	s, _ := NewSwing(p)
	s.OnBar(swingBars(), nil)
	if s.ATROK {
		t.Fatal("ATR filter")
	}
	if _, ok := s.OnPrice(200, true); ok {
		t.Fatal("entries must be blocked by the ATR filter")
	}

	// EMA slope up: only longs are armed
	p = testParams()
	p.UseEMA, p.EMAPeriod, p.SlopeBars = true, 3, 1
	s, _ = NewSwing(p)
	var trend []data.Kline
	for i := 0; i < 10; i++ {
		trend = append(trend, data.Kline{Time: t0.Add(time.Duration(i) * time.Hour), Close: 90 + float64(i)})
	}
	s.OnBar(swingBars(), trend)
	if s.Dir != 1 || !s.BuyStop.Armed() || s.SellStop.Armed() {
		t.Fatalf("dir %d buy %+v sell %+v", s.Dir, s.BuyStop, s.SellStop)
	}
}

func TestIndicatorsAligned(t *testing.T) {
	vals := []float64{1, 2, 3, 4, 5, 6}
	ema := SeriesEMA(vals, 3)
	if len(ema) != 6 || !math.IsNaN(ema[1]) || ema[2] != 2 || ema[3] != 3 {
		t.Fatalf("ema %v", ema)
	}
	atr := SeriesATR(swingBars(), 3)
	if len(atr) != 7 || !math.IsNaN(atr[2]) || math.IsNaN(atr[3]) {
		t.Fatalf("atr %v", atr)
	}
	// TR of bars 1..3 = max(H-L, |H-prevC|, |L-prevC|) = 12, 13, 11 → 12
	if math.Abs(atr[3]-12) > 1e-9 {
		t.Fatalf("atr[3] = %v", atr[3])
	}
}

func TestSwingTakeProfitWithoutTrailing(t *testing.T) {
	p := testParams()
	p.StopLoss, p.TakeProfit, p.TrailingMult = 0.005, 0.01, 0
	s, err := NewSwing(p)
	if err != nil {
		t.Fatal(err)
	}
	s.Opened(Buy, 1, 100, t0, t0)
	if math.Abs(s.Pos.Stop-99.5) > 1e-9 || math.Abs(s.Pos.Target-101) > 1e-9 {
		t.Fatalf("pos %+v", s.Pos)
	}
	if _, ok := s.OnPrice(100.9, true); ok || math.Abs(s.Pos.Stop-99.5) > 1e-9 {
		t.Fatalf("no trailing expected, stop %v", s.Pos.Stop)
	}
	sig, ok := s.OnPrice(101.01, true)
	if !ok || !sig.Close || sig.Side != Sell {
		t.Fatalf("take profit %+v %v", sig, ok)
	}

	s.Closed()
	s.Opened(Sell, 1, 100, t0, t0)
	if math.Abs(s.Pos.Target-99) > 1e-9 {
		t.Fatalf("short target %v", s.Pos.Target)
	}
	if sig, ok := s.OnPrice(100.5, true); !ok || !sig.Close || sig.Side != Buy {
		t.Fatalf("short stop %+v %v", sig, ok)
	}
}
