package strategy

import (
	"math"

	"github.com/cinar/indicator/v2/helper"
	"github.com/cinar/indicator/v2/trend"
	"github.com/cinar/indicator/v2/volatility"

	"goldline/data"
)

// The indicators come from github.com/cinar/indicator/v2, which works on
// channels. These helpers take and return slices aligned with the input: out[i]
// belongs to bars[i], and the warm-up values the library does not produce are
// NaN.

// SeriesATR is the average true range, an SMA of the true range like MetaTrader's
// iATR (Wilder's version would be volatility.NewAtrWithMa with an RMA).
func SeriesATR(bars []data.Kline, period int) []float64 {
	n := len(bars)
	highs, lows, closes := make([]float64, n), make([]float64, n), make([]float64, n)
	for i, k := range bars {
		highs[i], lows[i], closes[i] = k.High, k.Low, k.Close
	}
	atr := volatility.NewAtrWithPeriod[float64](period)
	out := helper.ChanToSlice(atr.Compute(
		helper.SliceToChan(highs), helper.SliceToChan(lows), helper.SliceToChan(closes)))
	return alignRight(out, n)
}

// SeriesEMA is the exponential moving average of values, seeded with their SMA.
func SeriesEMA(values []float64, period int) []float64 {
	ema := trend.NewEmaWithPeriod[float64](period)
	out := helper.ChanToSlice(ema.Compute(helper.SliceToChan(values)))
	return alignRight(out, len(values))
}

// alignRight pads out on the left with NaN to length n: indicator outputs are
// shorter than their input by the warm-up, and their last value belongs to the
// last input.
func alignRight(out []float64, n int) []float64 {
	if len(out) >= n {
		return out[len(out)-n:]
	}
	res := make([]float64, n)
	pad := n - len(out)
	for i := 0; i < pad; i++ {
		res[i] = math.NaN()
	}
	copy(res[pad:], out)
	return res
}

func closes(bars []data.Kline) []float64 {
	out := make([]float64, len(bars))
	for i, k := range bars {
		out[i] = k.Close
	}
	return out
}
