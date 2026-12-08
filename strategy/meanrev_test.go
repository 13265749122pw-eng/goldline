package strategy

import (
	"math"
	"strings"
	"testing"
	"time"

	"goldline/data"
)

// 02:00 UTC: far from the funding times
var mrT0 = time.Date(2026, 3, 2, 2, 0, 0, 0, time.UTC)

// rangeBars oscillates around 100 with amplitude amp (a fraction), a cycle
// every period bars, with a little deterministic noise.
func rangeBars(n int, iv time.Duration, amp float64, period int) []data.Kline {
	out := make([]data.Kline, n)
	seed := uint32(7)
	noise := func() float64 {
		seed = seed*1664525 + 1013904223
		return float64(seed)/float64(1<<32) - 0.5
	}
	prev := 100.0
	for i := range out {
		c := 100 * (1 + amp*math.Sin(2*math.Pi*float64(i)/float64(period)) + amp*0.3*noise())
		out[i] = data.Kline{Time: mrT0.Add(time.Duration(i) * iv), Open: prev, Close: c,
			High: math.Max(prev, c) + 0.05, Low: math.Min(prev, c) - 0.05, Volume: 100 + 20*noise()}
		prev = c
	}
	return out
}

func trendBars(n int, iv time.Duration, step float64) []data.Kline {
	out := make([]data.Kline, n)
	for i := range out {
		o := 100 + step*float64(i)
		out[i] = data.Kline{Time: mrT0.Add(time.Duration(i) * iv), Open: o, Close: o + step,
			High: o + step + 0.05, Low: o - 0.05, Volume: 100}
	}
	return out
}

func meanRevParams() SwingParams {
	p := DefaultSwingParams()
	p.Mode = "meanrev"
	p.ATRMinPct, p.ATRMaxPct = 0, 1
	p.MeanRev.BWMinPct = 0 // the synthetic range has an almost constant bandwidth
	p.MeanRev.FundingAvoid = 0
	return p
}

// shift moves bars so that the last one ends at end.
func shift(bars []data.Kline, end time.Time) []data.Kline {
	d := end.Sub(bars[len(bars)-1].Time)
	for i := range bars {
		bars[i].Time = bars[i].Time.Add(d)
	}
	return bars
}

func TestIndicatorsTrendVersusRange(t *testing.T) {
	up := trendBars(200, 5*time.Minute, 0.1)
	rg := rangeBars(200, 5*time.Minute, 0.01, 8)
	adxUp, adxRg := SeriesADX(up, 14), SeriesADX(rg, 14)
	if !math.IsNaN(adxUp[26]) || math.IsNaN(adxUp[28]) {
		t.Errorf("warm-up: adx[26] %g adx[28] %g", adxUp[26], adxUp[28])
	}
	if a := adxUp[199]; a < 50 {
		t.Errorf("trend ADX %g, want > 50", a)
	}
	if a := adxRg[199]; a > 20 {
		t.Errorf("range ADX %g, want < 20", a)
	}
	if er := EfficiencyRatio(closes(up), 20); !approx(er, 1) {
		t.Errorf("trend ER %g", er)
	}
	if er := EfficiencyRatio(closes(rg), 20); er > 0.3 {
		t.Errorf("range ER %g", er)
	}
	mid, sd := Bollinger([]float64{1, 2, 3, 4}, 3)
	if !math.IsNaN(mid[1]) || !approx(mid[3], 3) || !approx(sd[3], math.Sqrt(2.0/3)) {
		t.Errorf("bollinger %v %v", mid, sd)
	}
	if r := rank([]float64{1, 2, 3, 4, 2.5}, 4); !approx(r, 0.5) {
		t.Errorf("rank %g", r)
	}
}

func TestVWAPAndFunding(t *testing.T) {
	day := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	bars := []data.Kline{
		{Time: day.Add(-time.Hour), High: 50, Low: 50, Close: 50, Volume: 100}, // yesterday
		{Time: day, High: 11, Low: 9, Close: 10, Volume: 1},
		{Time: day.Add(time.Hour), High: 21, Low: 19, Close: 20, Volume: 3},
	}
	vw, sd, ok := VWAP(bars, 2)
	if !ok || !approx(vw, 17.5) || !approx(sd, math.Sqrt((1*7.5*7.5+3*2.5*2.5)/4)) {
		t.Errorf("vwap %g sd %g", vw, sd)
	}
	if vw, _, _ = VWAP(bars, 3); !approx(vw, (50*100+10+60)/104.0) { // early in the day: from yesterday
		t.Errorf("early vwap %g", vw)
	}
	for _, c := range []struct {
		at   string
		near bool
	}{{"07:55", true}, {"08:05", true}, {"08:15", false}, {"12:00", false}, {"23:52", true}, {"16:00", true}} {
		at, _ := time.Parse("15:04", c.at)
		if got := nearFunding(at, 10*time.Minute); got != c.near {
			t.Errorf("%s near funding %v", c.at, got)
		}
	}
}

func TestMeanRevArmsInRange(t *testing.T) {
	s, err := NewSwing(meanRevParams())
	if err != nil {
		t.Fatal(err)
	}
	bars := rangeBars(300, 5*time.Minute, 0.01, 8)
	trend := rangeBars(300, time.Hour, 0.01, 8)
	s.OnBar(bars, trend)
	last := bars[len(bars)-1]
	if !s.MR.Range || !s.BuyStop.Armed() || !s.SellStop.Armed() {
		t.Fatalf("not armed: %+v buy %+v sell %+v", s.MR, s.BuyStop, s.SellStop)
	}
	b, sl := s.BuyStop, s.SellStop
	if b.Price > s.MR.Lower+1e-9 || b.Price >= last.Close || sl.Price < s.MR.Upper-1e-9 || sl.Price <= last.Close {
		t.Errorf("levels %g / %g against bands %g / %g, close %g", b.Price, sl.Price, s.MR.Lower, s.MR.Upper, last.Close)
	}
	if b.Target != s.MR.Mid || b.Stop >= b.Price || sl.Stop <= sl.Price {
		t.Errorf("buy %+v sell %+v", b, sl)
	}

	// too narrow for the fees
	p := meanRevParams()
	p.MeanRev.MinEdge = 0.05
	s2, _ := NewSwing(p)
	s2.OnBar(bars, trend)
	if s2.BuyStop.Armed() || !strings.Contains(s2.MR.Why, "带宽太窄") {
		t.Errorf("armed with min_edge 5%%: %+v", s2.MR)
	}

	// close to a funding time
	p = meanRevParams()
	p.MeanRev.FundingAvoid = 10 * time.Minute
	s3, _ := NewSwing(p)
	s3.OnBar(shift(rangeBars(300, 5*time.Minute, 0.01, 8), time.Date(2026, 3, 2, 7, 50, 0, 0, time.UTC)), trend)
	if s3.BuyStop.Armed() || s3.MR.Why != "资金费率结算前后" {
		t.Errorf("armed before funding: %+v", s3.MR)
	}
}

func TestMeanRevNoEntryInTrend(t *testing.T) {
	s, _ := NewSwing(meanRevParams())
	bars := trendBars(300, 5*time.Minute, 0.1)
	s.OnBar(bars, rangeBars(300, time.Hour, 0.01, 8))
	if s.BuyStop.Armed() || s.SellStop.Armed() || !strings.HasPrefix(s.MR.Why, "ADX") {
		t.Errorf("armed in a trend: %+v", s.MR)
	}
	// a ranging trading interval inside a trending trend interval
	s.OnBar(rangeBars(300, 5*time.Minute, 0.01, 8), trendBars(300, time.Hour, 0.5))
	if s.BuyStop.Armed() || !strings.HasPrefix(s.MR.Why, "大周期 ADX") {
		t.Errorf("armed against the trend interval: %+v", s.MR)
	}
}

func TestMeanRevFillTakeProfitAndTimeStop(t *testing.T) {
	s, _ := NewSwing(meanRevParams())
	bars := rangeBars(300, 5*time.Minute, 0.01, 8)
	trend := rangeBars(300, time.Hour, 0.01, 8)
	s.OnBar(bars, trend)
	lvl := s.BuyStop
	if _, ok := s.OnPrice(lvl.Price+0.01, true); ok {
		t.Fatal("filled above a buy level")
	}
	sig, ok := s.OnPrice(lvl.Price, true) // touched: market order
	if !ok || sig.Close || sig.Side != Buy || sig.Price != lvl.Price || sig.Stop != lvl.Stop || sig.Target != lvl.Target {
		t.Fatalf("entry %+v %v (level %+v)", sig, ok, lvl)
	}
	opened := bars[len(bars)-1].Time.Add(5 * time.Minute)
	s.OpenedAt(Buy, 1, sig.Price, Level{Pivot: sig.Pivot, Stop: sig.Stop, Target: sig.Target}, opened)
	pos := s.Pos
	if pos.Target != math.Max(lvl.Target, sig.Price*1.001) || pos.Stop != lvl.Stop {
		t.Fatalf("position %+v", pos)
	}
	if _, ok := s.OnPrice(pos.Target, true); ok {
		t.Error("take profit at the price alone")
	}
	sig, ok = s.OnPrice(pos.Target+0.01, true)
	if !ok || !sig.Close || sig.Price != pos.Target || !strings.HasPrefix(sig.Reason, "止盈") {
		t.Fatalf("take profit %+v %v", sig, ok)
	}

	// time stop: 12 bars later the position is closed at market
	s.OpenedAt(Buy, 1, lvl.Price, Level{Stop: lvl.Stop - 50, Target: lvl.Target}, opened)
	more := rangeBars(312, 5*time.Minute, 0.01, 8)
	s.OnBar(more[:311], trend)
	if s.ExitNow != "" {
		t.Fatalf("exit after 11 bars: %s", s.ExitNow)
	}
	s.OnBar(more, trend)
	sig, ok = s.OnPrice(101, true)
	if !strings.HasPrefix(s.ExitNow, "时间止损") || !ok || !sig.Close || sig.Price != 101 {
		t.Fatalf("time stop %q %+v %v", s.ExitNow, sig, ok)
	}
	s.Closed()
	if s.ExitNow != "" || s.LastExit.IsZero() {
		t.Error("closed state")
	}
}

func TestMeanRevStopAndRangeBreak(t *testing.T) {
	s, _ := NewSwing(meanRevParams())
	bars := rangeBars(300, 5*time.Minute, 0.01, 8)
	trend := rangeBars(300, time.Hour, 0.01, 8)
	s.OnBar(bars, trend)
	lvl := s.SellStop
	s.OpenedAt(Sell, 1, lvl.Price, Level{Stop: lvl.Stop, Target: lvl.Target}, bars[len(bars)-1].Time.Add(5*time.Minute))
	if sig, ok := s.OnPrice(lvl.Stop, true); !ok || !sig.Close || sig.Side != Buy || !strings.HasPrefix(sig.Reason, "止损") {
		t.Fatalf("stop %+v %v", sig, ok)
	}
	// the range breaks upwards: a short is closed at the bar close
	up := append(append([]data.Kline{}, bars...), trendBars(30, 5*time.Minute, 0.4)...)
	for i := len(bars); i < len(up); i++ {
		up[i].Time = bars[len(bars)-1].Time.Add(time.Duration(i-len(bars)+1) * 5 * time.Minute)
		up[i].Open += 5
		up[i].Close += 5
		up[i].High += 5
		up[i].Low += 5
	}
	s.OnBar(up[:len(bars)+1], trend) // one bar jumps far beyond 3σ
	if !strings.HasPrefix(s.ExitNow, "震荡结束") {
		t.Fatalf("range break not seen: %q (adx %.1f)", s.ExitNow, s.MR.ADX)
	}
}
