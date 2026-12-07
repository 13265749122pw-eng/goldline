package strategy

import (
	"math"
	"testing"
	"time"

	"goldline/data"
)

var chanT0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// zigzag makes 30m bars moving in straight legs through points, perLeg bars
// a leg, with a wick of 0.2 on each side.
func zigzag(points []float64, perLeg int) []data.Kline {
	var out []data.Kline
	for i := 1; i < len(points); i++ {
		a, b := points[i-1], points[i]
		for j := 0; j < perLeg; j++ {
			o := a + (b-a)*float64(j)/float64(perLeg)
			c := a + (b-a)*float64(j+1)/float64(perLeg)
			out = append(out, data.Kline{
				Time: chanT0.Add(time.Duration(len(out)) * 30 * time.Minute),
				Open: o, Close: c, High: math.Max(o, c) + 0.2, Low: math.Min(o, c) - 0.2,
			})
		}
	}
	return out
}

// thirdBuyPath: a centre [~92, ~96], an up stroke leaving it to 102, a
// pullback to 98 that stays above it, and a small bounce confirming the bottom.
var thirdBuyPath = []float64{95, 100, 90, 96, 92, 97, 93, 102, 98}

func thirdBuyBars() []data.Kline {
	bars := zigzag(thirdBuyPath, 5)
	return append(bars, zigzag([]float64{98, 98.5, 99}, 1)[0:2]...)
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestMergeBars(t *testing.T) {
	k := func(h, l float64) data.Kline { return data.Kline{High: h, Low: l} }
	// up move: an inside bar keeps the higher high and the higher low
	m := MergeBars([]data.Kline{k(10, 8), k(12, 9), k(11.5, 9.5), k(13, 11)})
	if len(m) != 3 || m[1].High != 12 || m[1].Low != 9.5 {
		t.Fatalf("up merge: %+v", m)
	}
	// down move: the lower high and the lower low
	m = MergeBars([]data.Kline{k(13, 11), k(12, 9), k(12.5, 8.5), k(10, 7)})
	if len(m) != 3 || m[1].High != 12 || m[1].Low != 8.5 {
		t.Fatalf("down merge: %+v", m)
	}
}

func TestChanStructure(t *testing.T) {
	s := AnalyzeChan(thirdBuyBars(), 4)
	want := []float64{100.2, 89.8, 96.2, 91.8, 97.2, 92.8, 102.2, 97.8}
	if len(s.Strokes) != len(want)-1 {
		t.Fatalf("%d strokes, want %d: %+v", len(s.Strokes), len(want)-1, s.Strokes)
	}
	for i, st := range s.Strokes {
		if !approx(st.From.Price, want[i]) || !approx(st.To.Price, want[i+1]) {
			t.Errorf("stroke %d: %g → %g, want %g → %g", i, st.From.Price, st.To.Price, want[i], want[i+1])
		}
	}
	if len(s.Centres) != 1 {
		t.Fatalf("centres: %+v", s.Centres)
	}
	c := s.Centres[0]
	if !approx(c.ZG, 96.2) || !approx(c.ZD, 91.8) || c.Start != 0 || c.End != 5 {
		t.Errorf("centre %+v, want [91.8, 96.2] strokes 0..5", c)
	}
	if s.Trend(99) != 1 || s.Trend(94) != 0 || s.Trend(90) != -1 {
		t.Error("trend against the centre")
	}
}

func TestStrokeMinGap(t *testing.T) {
	// legs of 2 bars are too short for a strict stroke
	s := AnalyzeChan(zigzag([]float64{100, 104, 101, 105, 102, 106}, 2), 4)
	if len(s.Strokes) != 0 {
		t.Errorf("short legs made strokes: %+v", s.Strokes)
	}
}

func TestThirdBuyNotWhenPullbackEntersCentre(t *testing.T) {
	path := append(append([]float64{}, thirdBuyPath[:len(thirdBuyPath)-1]...), 95) // pullback to 95 < ZG
	bars := append(zigzag(path, 5), zigzag([]float64{95, 95.5, 96}, 1)[0:2]...)
	if _, ok := AnalyzeChan(bars, 4).ThirdPoint(Buy, 0.001); ok {
		t.Error("third buy armed although the pullback re-entered the centre")
	}
}

func chanParams() SwingParams {
	p := DefaultSwingParams()
	p.Mode = "chan"
	p.TrailingMult = 0
	p.ATRMinPct, p.ATRMaxPct = 0, 1
	return p
}

func TestChanThirdBuyTradeAndTrail(t *testing.T) {
	s, err := NewSwing(chanParams())
	if err != nil {
		t.Fatal(err)
	}
	bars := thirdBuyBars()
	s.OnBar(bars, bars)
	if s.Dir != 1 || !s.BuyStop.Armed() || s.SellStop.Armed() {
		t.Fatalf("dir %d buy %+v sell %+v", s.Dir, s.BuyStop, s.SellStop)
	}
	if !approx(s.BuyStop.Price, 99.2) || !approx(s.BuyStop.Stop, 97.8*0.999) || !s.BuyStop.Pivot.Equal(chanT0.Add(4*30*time.Minute)) {
		t.Errorf("level %+v, want 99.2 stop %g", s.BuyStop, 97.8*0.999)
	}
	if _, ok := s.OnPrice(99.1, true); ok {
		t.Error("entry below the trigger")
	}
	sig, ok := s.OnPrice(99.3, true)
	if !ok || sig.Close || sig.Side != Buy || sig.Stop != s.BuyStop.Stop {
		t.Fatalf("entry signal %+v %v", sig, ok)
	}
	opened := bars[len(bars)-1].Time.Add(30 * time.Minute)
	s.OpenedAt(Buy, 1, 99.3, Level{Pivot: sig.Pivot, Stop: sig.Stop}, opened)
	if !approx(s.Pos.Stop, 97.8*0.999) || s.Pos.Initial != s.Pos.Stop {
		t.Fatalf("stop %g", s.Pos.Stop)
	}

	// up to 104, a higher bottom at 101, up again: the stop follows that bottom
	more := zigzag([]float64{99, 104, 101, 103}, 5)
	for i := range more {
		more[i].Time = opened.Add(time.Duration(i) * 30 * time.Minute)
	}
	all := append(append([]data.Kline{}, bars...), more...)
	s.OnBar(all, all)
	if !approx(s.Pos.Stop, 100.8*0.999) {
		t.Errorf("trailed stop %g, want %g", s.Pos.Stop, 100.8*0.999)
	}
	if s.BuyStop.Armed() {
		t.Error("the centre was traded already")
	}
	sig, ok = s.OnPrice(100.6, true)
	if !ok || !sig.Close || sig.Reason == "" || sig.Reason[:6] != "追踪" {
		t.Errorf("exit %+v %v", sig, ok)
	}
}

func TestChanThirdSell(t *testing.T) {
	bars := thirdBuyBars()
	for i := range bars { // mirror the path: a third sell point
		k := bars[i]
		bars[i].Open, bars[i].Close, bars[i].High, bars[i].Low = 200-k.Open, 200-k.Close, 200-k.Low, 200-k.High
	}
	s, _ := NewSwing(chanParams())
	s.OnBar(bars, bars)
	if s.Dir != -1 || s.BuyStop.Armed() || !s.SellStop.Armed() {
		t.Fatalf("dir %d buy %+v sell %+v", s.Dir, s.BuyStop, s.SellStop)
	}
	if !approx(s.SellStop.Price, 100.8) || !approx(s.SellStop.Stop, 102.2*1.001) {
		t.Errorf("level %+v", s.SellStop)
	}
}

func TestChanStopLimits(t *testing.T) {
	bars := thirdBuyBars() // stop distance ≈ 1.5%
	p := chanParams()
	p.Chan.MinStop = 0.03
	s, _ := NewSwing(p)
	s.OnBar(bars, bars)
	if !approx(s.BuyStop.Stop, 99.2*0.97) {
		t.Errorf("stop %g not widened to min_stop", s.BuyStop.Stop)
	}
	p.Chan.MinStop, p.Chan.MaxStop = 0.001, 0.01
	s, _ = NewSwing(p)
	s.OnBar(bars, bars)
	if s.BuyStop.Armed() {
		t.Error("setup beyond max_stop armed")
	}
	p.Chan.MaxStop, p.Chan.Trend = 0.05, true
	s, _ = NewSwing(p)
	s.OnBar(bars, zigzag([]float64{125, 120, 110, 116, 112, 117, 113, 118, 108}, 5)) // the price is below the trend interval's centre
	if s.BuyStop.Armed() {
		t.Error("buy armed against the trend")
	}
}

func TestChanFixedStop(t *testing.T) {
	p := chanParams()
	p.Chan.FixedStop = true
	p.StopLoss, p.TakeProfit = 0.002, 0.005
	s, _ := NewSwing(p)
	bars := thirdBuyBars()
	s.OnBar(bars, bars)
	if !s.BuyStop.Armed() || s.BuyStop.Stop != 0 {
		t.Fatalf("level %+v: want the setup without a structural stop", s.BuyStop)
	}
	sig, ok := s.OnPrice(99.3, true)
	if !ok || sig.Stop != 0 {
		t.Fatalf("entry %+v %v", sig, ok)
	}
	opened := bars[len(bars)-1].Time.Add(30 * time.Minute)
	s.OpenedAt(Buy, 1, 100, Level{Pivot: sig.Pivot, Stop: sig.Stop}, opened)
	if !approx(s.Pos.Stop, 99.8) || !approx(s.Pos.Target, 100.5) {
		t.Fatalf("stop %g target %g, want 99.8 / 100.5", s.Pos.Stop, s.Pos.Target)
	}
	// a higher bottom forms: the fixed stop stays
	more := zigzag([]float64{99, 104, 101, 103}, 5)
	for i := range more {
		more[i].Time = opened.Add(time.Duration(i) * 30 * time.Minute)
	}
	all := append(append([]data.Kline{}, bars...), more...)
	s.OnBar(all, all)
	if !approx(s.Pos.Stop, 99.8) {
		t.Errorf("fixed stop moved to %g", s.Pos.Stop)
	}
	if sig, ok := s.OnPrice(100.5, true); !ok || !sig.Close || sig.Reason[:6] != "止盈" {
		t.Errorf("take profit %+v %v", sig, ok)
	}
}
