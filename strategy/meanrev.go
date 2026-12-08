package strategy

import (
	"fmt"
	"math"
	"time"

	"goldline/data"
)

// Mode meanrev: range mean reversion.
//
//   - Range filter (all must hold for new entries): ADX below ADXMax and not
//     rising (by more than ADXRise points over ADXRiseBars); Kaufman's efficiency ratio below ERMax; the ADX
//     of the trend interval below HTFADXMax; the Bollinger bandwidth not among
//     the narrowest BWMinPct of the last BWLookback bars (a squeeze comes
//     before a breakout) and not widening by more than BWExpandMax over
//     BWExpandBars; the last bar's volume within VolZMax standard deviations
//     of the previous ones; the last bar's range at most KnifeATR × ATR; not
//     within FundingAvoid of a funding time (00:00, 08:00, 16:00 UTC); and
//     CooldownBars bars since the last exit of the symbol.
//   - Entry: a buy at market as soon as the price touches the lower
//     Bollinger band (TAKE_PROFIT_MARKET; with VWAP:
//     the lower of it and VWAP − VWAPMult σ), at least EntryOffset below the
//     close, re-placed at every bar; a sell at the upper band likewise. Only
//     when the way back to the middle band is at least MinEdge of the price,
//     so that the profit is worth the fees.
//   - Exits: take profit at the middle band, moved with it at every bar, but
//     at least MinTP from the entry (post-only limit, reduce-only); stop
//     StopATR × ATR beyond the entry (STOP_MARKET); time stop after
//     MaxHoldBars bars; and at market when the range breaks: the ADX above
//     ExitADX, or a close beyond ExitSigma σ against the position.

// MeanRevParams are the parameters of Mode meanrev.
type MeanRevParams struct {
	BBPeriod int
	BBMult   float64

	ADXPeriod   int
	ADXMax      float64
	ADXRiseBars int     // the ADX must not have risen by more than ADXRise over this many bars; 0: no check
	ADXRise     float64 // in ADX points
	ERPeriod    int
	ERMax       float64
	HTFADXMax   float64 // ADX of the trend interval; 0: no check

	BWLookback   int
	BWMinPct     float64 // the bandwidth must not be in the lowest fraction of the lookback
	BWExpandBars int
	BWExpandMax  float64 // the bandwidth must not have grown by more than this over BWExpandBars

	VolZMax      float64 // 0: no check
	KnifeATR     float64 // 0: no check
	FundingAvoid time.Duration
	CooldownBars int

	VWAP        bool
	VWAPMult    float64
	EntryOffset float64 // an entry is at least this fraction below (above) the close
	MinEdge     float64 // the middle band must be at least this fraction from the entry

	StopATR     float64
	MinTP       float64
	MaxHoldBars int // 0: no time stop
	ExitADX     float64
	ExitSigma   float64
}

func DefaultMeanRevParams() MeanRevParams {
	return MeanRevParams{
		BBPeriod: 20, BBMult: 2,
		ADXPeriod: 14, ADXMax: 20, ADXRiseBars: 3, ADXRise: 1, ERPeriod: 20, ERMax: 0.3, HTFADXMax: 25,
		BWLookback: 100, BWMinPct: 0.1, BWExpandBars: 3, BWExpandMax: 0.2,
		VolZMax: 3, KnifeATR: 2, FundingAvoid: 10 * time.Minute, CooldownBars: 6,
		VWAP: true, VWAPMult: 1, EntryOffset: 0.0005, MinEdge: 0.004,
		StopATR: 1, MinTP: 0.001, MaxHoldBars: 12, ExitADX: 25, ExitSigma: 3,
	}
}

func (p MeanRevParams) validate() error {
	switch {
	case p.BBPeriod < 2 || p.BBMult <= 0:
		return fmt.Errorf("meanrev bb_period must be at least 2 and bb_mult positive")
	case p.ADXPeriod < 2 || p.ERPeriod < 2:
		return fmt.Errorf("meanrev adx_period and er_period must be at least 2")
	case p.ADXMax <= 0 || p.ERMax <= 0 || p.ERMax > 1:
		return fmt.Errorf("meanrev adx_max must be positive and er_max within (0, 1]")
	case p.BWLookback < 0 || p.BWMinPct < 0 || p.BWMinPct >= 1 || p.BWExpandBars < 0 || p.BWExpandMax < 0:
		return fmt.Errorf("meanrev bandwidth settings are invalid")
	case p.StopATR <= 0:
		return fmt.Errorf("meanrev stop_atr must be positive")
	case p.MinTP < 0 || p.MinEdge < 0 || p.EntryOffset < 0 || p.VWAPMult < 0:
		return fmt.Errorf("meanrev min_tp / min_edge / entry_offset / vwap_mult must not be negative")
	case p.MaxHoldBars < 0 || p.CooldownBars < 0 || p.ADXRiseBars < 0 || p.ADXRise < 0 || p.FundingAvoid < 0:
		return fmt.Errorf("meanrev bar counts must not be negative")
	case p.ExitADX < 0 || p.ExitSigma < 0 || p.HTFADXMax < 0 || p.VolZMax < 0 || p.KnifeATR < 0:
		return fmt.Errorf("meanrev exit_adx / exit_sigma / htf_adx_max / vol_z_max / knife_atr must not be negative")
	}
	return nil
}

// MeanRevState is what the last bar showed, for the log.
type MeanRevState struct {
	Mid, Upper, Lower float64
	ADX, ER, HTFADX   float64
	BWPct             float64 // rank of the bandwidth in the lookback, 0..1
	Range             bool    // the range filter passes
	Why               string  // why not, when it does not
}

// onBarMeanRev is OnBar of Mode meanrev.
func (s *Swing) onBarMeanRev(bars, trend []data.Kline) {
	p := s.P.MeanRev
	n := len(bars)
	last := bars[n-1]
	s.Dir = 0
	s.BuyStop, s.SellStop = Level{}, Level{}
	s.ExitNow = ""
	st := MeanRevState{Mid: math.NaN(), Upper: math.NaN(), Lower: math.NaN(),
		ADX: math.NaN(), ER: math.NaN(), HTFADX: math.NaN(), BWPct: math.NaN()}
	defer func() { s.MR = st }()

	cl := closes(bars)
	mid, sd := Bollinger(cl, p.BBPeriod)
	adx := SeriesADX(bars, p.ADXPeriod)
	atr := SeriesATR(bars, s.P.ATRPeriod)
	if math.IsNaN(mid[n-1]) || math.IsNaN(adx[n-1]) || math.IsNaN(atr[n-1]) {
		st.Why = "K 线不够"
		return
	}
	m, d := mid[n-1], sd[n-1]
	st.Mid, st.Upper, st.Lower = m, m+p.BBMult*d, m-p.BBMult*d
	st.ADX = adx[n-1]
	st.ER = EfficiencyRatio(cl, p.ERPeriod)
	if p.HTFADXMax > 0 && len(trend) > 0 {
		if h := SeriesADX(trend, p.ADXPeriod); !math.IsNaN(h[len(h)-1]) {
			st.HTFADX = h[len(h)-1]
		}
	}
	bw := make([]float64, n)
	for i := range bw {
		bw[i] = 2 * p.BBMult * sd[i] / mid[i]
	}
	st.BWPct = rank(bw, p.BWLookback)

	if pos := s.Pos; pos != nil {
		pos.Target = s.meanRevTarget(pos.Side, pos.Entry, m)
		iv := interval(bars)
		held := 0
		for _, k := range bars {
			if k.Time.Add(iv).After(pos.Opened) {
				held++
			}
		}
		side := float64(pos.Side)
		switch {
		case p.MaxHoldBars > 0 && held >= p.MaxHoldBars:
			s.ExitNow = fmt.Sprintf("时间止损: 持有 %d 根 K 线未回到中轨", held)
		case p.ExitADX > 0 && st.ADX > p.ExitADX:
			s.ExitNow = fmt.Sprintf("震荡结束: ADX %.1f > %g", st.ADX, p.ExitADX)
		case p.ExitSigma > 0 && side*(last.Close-(m-side*p.ExitSigma*d)) < 0:
			s.ExitNow = fmt.Sprintf("震荡结束: 收盘 %g 越过 %gσ", last.Close, p.ExitSigma)
		}
		st.Why = "有持仓"
		return
	}

	if why := s.rangeFilter(bars, st, bw, adx, atr[n-1]); why != "" {
		st.Why = why
		return
	}
	st.Range = true

	buy, sell := st.Lower, st.Upper
	if p.VWAP {
		if vw, vsd, ok := VWAP(bars, p.BBPeriod); ok {
			buy = math.Min(buy, vw-p.VWAPMult*vsd)
			sell = math.Max(sell, vw+p.VWAPMult*vsd)
		}
	}
	buy = math.Min(buy, last.Close*(1-p.EntryOffset))
	sell = math.Max(sell, last.Close*(1+p.EntryOffset))
	stopDist := p.StopATR * atr[n-1]
	var skipped []string
	if s.P.Long {
		if (m-buy)/last.Close >= p.MinEdge {
			s.BuyStop = Level{Price: buy, Pivot: last.Time, Stop: buy - stopDist, Target: m}
		} else {
			skipped = append(skipped, "多")
		}
	}
	if s.P.Short {
		if (sell-m)/last.Close >= p.MinEdge {
			s.SellStop = Level{Price: sell, Pivot: last.Time, Stop: sell + stopDist, Target: m}
		} else {
			skipped = append(skipped, "空")
		}
	}
	if !s.BuyStop.Armed() && !s.SellStop.Armed() && len(skipped) > 0 {
		st.Why = fmt.Sprintf("带宽太窄: 到中轨不足 %.2f%%", p.MinEdge*100)
	}
}

// rangeFilter returns why the market is not ranging, or "" when it is.
func (s *Swing) rangeFilter(bars []data.Kline, st MeanRevState, bw, adx []float64, atr float64) string {
	p := s.P.MeanRev
	n := len(bars)
	last := bars[n-1]
	iv := interval(bars)
	now := last.Time.Add(iv)
	switch {
	case st.ADX >= p.ADXMax:
		return fmt.Sprintf("ADX %.1f ≥ %g", st.ADX, p.ADXMax)
	case p.ADXRiseBars > 0 && n > p.ADXRiseBars && adx[n-1]-adx[n-1-p.ADXRiseBars] > p.ADXRise:
		return fmt.Sprintf("ADX 上升中 (%d 根升了 %.1f)", p.ADXRiseBars, adx[n-1]-adx[n-1-p.ADXRiseBars])
	case math.IsNaN(st.ER) || st.ER >= p.ERMax:
		return fmt.Sprintf("效率比 %.2f ≥ %g", st.ER, p.ERMax)
	case p.HTFADXMax > 0 && (math.IsNaN(st.HTFADX) || st.HTFADX >= p.HTFADXMax):
		return fmt.Sprintf("大周期 ADX %.1f ≥ %g", st.HTFADX, p.HTFADXMax)
	case p.BWLookback > 0 && st.BWPct < p.BWMinPct:
		return "带宽处于收窄末端 (可能要突破)"
	case p.BWExpandBars > 0 && n > p.BWExpandBars && bw[n-1] > bw[n-1-p.BWExpandBars]*(1+p.BWExpandMax):
		return "带宽正在扩张"
	case p.VolZMax > 0 && volumeZ(bars, p.BBPeriod) > p.VolZMax:
		return "成交量异常放大"
	case p.KnifeATR > 0 && last.High-last.Low > p.KnifeATR*atr:
		return "最后一根 K 线振幅过大"
	case p.FundingAvoid > 0 && nearFunding(now, p.FundingAvoid):
		return "资金费率结算前后"
	case p.CooldownBars > 0 && !s.LastExit.IsZero() && now.Before(s.LastExit.Add(time.Duration(p.CooldownBars)*iv)):
		return "平仓后冷却中"
	}
	return ""
}

// meanRevTarget is the take profit of a position at entry: the middle band,
// but at least MinTP from the entry.
func (s *Swing) meanRevTarget(side Side, entry, mid float64) float64 {
	floor := entry * (1 + float64(side)*s.P.MeanRev.MinTP)
	if math.IsNaN(mid) || mid <= 0 {
		return floor
	}
	if side == Buy {
		return math.Max(mid, floor)
	}
	return math.Min(mid, floor)
}

// Bollinger returns the simple moving average of values and the (population)
// standard deviation over period, NaN during the warm-up.
func Bollinger(values []float64, period int) (mid, sd []float64) {
	n := len(values)
	mid, sd = make([]float64, n), make([]float64, n)
	for i := range values {
		if i+1 < period {
			mid[i], sd[i] = math.NaN(), math.NaN()
			continue
		}
		w := values[i+1-period : i+1]
		sum := 0.0
		for _, v := range w {
			sum += v
		}
		mean := sum / float64(period)
		ss := 0.0
		for _, v := range w {
			ss += (v - mean) * (v - mean)
		}
		mid[i], sd[i] = mean, math.Sqrt(ss/float64(period))
	}
	return mid, sd
}

// SeriesADX is Wilder's average directional index, NaN during the warm-up
// (about 2 × period bars).
func SeriesADX(bars []data.Kline, period int) []float64 {
	n := len(bars)
	out := make([]float64, n)
	for i := range out {
		out[i] = math.NaN()
	}
	if n < 2*period+1 {
		return out
	}
	p := float64(period)
	var trS, pS, mS, adx float64
	dxs := 0
	for i := 1; i < n; i++ {
		h, l, pc := bars[i].High, bars[i].Low, bars[i-1].Close
		up, dn := h-bars[i-1].High, bars[i-1].Low-l
		pdm, mdm := 0.0, 0.0
		if up > dn && up > 0 {
			pdm = up
		}
		if dn > up && dn > 0 {
			mdm = dn
		}
		tr := math.Max(h-l, math.Max(math.Abs(h-pc), math.Abs(l-pc)))
		if i <= period {
			trS, pS, mS = trS+tr, pS+pdm, mS+mdm
			if i < period {
				continue
			}
		} else {
			trS, pS, mS = trS-trS/p+tr, pS-pS/p+pdm, mS-mS/p+mdm
		}
		dx := 0.0
		if trS > 0 {
			pdi, mdi := 100*pS/trS, 100*mS/trS
			if pdi+mdi > 0 {
				dx = 100 * math.Abs(pdi-mdi) / (pdi + mdi)
			}
		}
		dxs++
		switch {
		case dxs < period:
			adx += dx
		case dxs == period:
			adx = (adx + dx) / p
			out[i] = adx
		default:
			adx = (adx*(p-1) + dx) / p
			out[i] = adx
		}
	}
	return out
}

// EfficiencyRatio is Kaufman's efficiency ratio of the last period changes:
// |net change| / sum of |changes|, 0 (noise) .. 1 (straight line). NaN with
// too few values.
func EfficiencyRatio(values []float64, period int) float64 {
	n := len(values)
	if n <= period {
		return math.NaN()
	}
	path := 0.0
	for i := n - period; i < n; i++ {
		path += math.Abs(values[i] - values[i-1])
	}
	if path == 0 {
		return 0
	}
	return math.Abs(values[n-1]-values[n-1-period]) / path
}

// VWAP is the volume weighted average of the typical price since 00:00 UTC
// of the last bar's day, and its volume weighted standard deviation. Early in
// the day (fewer than minBars bars) it starts from the day before.
func VWAP(bars []data.Kline, minBars int) (vwap, sd float64, ok bool) {
	n := len(bars)
	if n == 0 {
		return 0, 0, false
	}
	anchor := bars[n-1].Time.UTC().Truncate(24 * time.Hour)
	from := n
	for from > 0 && !bars[from-1].Time.Before(anchor) {
		from--
	}
	if n-from < minBars {
		anchor = anchor.Add(-24 * time.Hour)
		for from > 0 && !bars[from-1].Time.Before(anchor) {
			from--
		}
	}
	var sv, spv float64
	for _, k := range bars[from:] {
		tp := (k.High + k.Low + k.Close) / 3
		sv += k.Volume
		spv += k.Volume * tp
	}
	if sv <= 0 {
		return 0, 0, false
	}
	vwap = spv / sv
	var ss float64
	for _, k := range bars[from:] {
		tp := (k.High + k.Low + k.Close) / 3
		ss += k.Volume * (tp - vwap) * (tp - vwap)
	}
	return vwap, math.Sqrt(ss / sv), true
}

// rank is the fraction of the lookback values before the last one that are
// below the last one; NaN without enough values.
func rank(values []float64, lookback int) float64 {
	n := len(values)
	last := values[n-1]
	if lookback <= 0 || math.IsNaN(last) {
		return math.NaN()
	}
	below, total := 0, 0
	for i := max(0, n-1-lookback); i < n-1; i++ {
		if math.IsNaN(values[i]) {
			continue
		}
		total++
		if values[i] < last {
			below++
		}
	}
	if total < lookback/2 {
		return math.NaN()
	}
	return float64(below) / float64(total)
}

// volumeZ is the z-score of the last bar's volume against the period bars
// before it.
func volumeZ(bars []data.Kline, period int) float64 {
	n := len(bars)
	if n <= period {
		return 0
	}
	sum, ss := 0.0, 0.0
	for _, k := range bars[n-1-period : n-1] {
		sum += k.Volume
	}
	mean := sum / float64(period)
	for _, k := range bars[n-1-period : n-1] {
		ss += (k.Volume - mean) * (k.Volume - mean)
	}
	sd := math.Sqrt(ss / float64(period))
	if sd == 0 {
		return 0
	}
	return (bars[n-1].Volume - mean) / sd
}

// nearFunding reports whether t is within d of a funding time (every 8 hours
// from 00:00 UTC).
func nearFunding(t time.Time, d time.Duration) bool {
	since := t.UTC().Sub(t.UTC().Truncate(8 * time.Hour))
	return since < d || 8*time.Hour-since < d
}

// interval is the bar interval of bars, from their last two open times.
func interval(bars []data.Kline) time.Duration {
	if n := len(bars); n >= 2 {
		return bars[n-1].Time.Sub(bars[n-2].Time)
	}
	return time.Minute
}
