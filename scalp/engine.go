// Package scalp is the M1 RSI pullback scalper of mql5/grid1.mq5, evaluated on
// closed bars: one position at a time, an RSI cross back from overbought /
// oversold on the side of the EMA where the move is stretched, gated by the
// trend EMA slope, ADX, an ATR band and a daily cap on stops (the EA's spread,
// rest window and news filters are not used). The exits are a fixed stop and
// take profit set at the entry, and a time stop.
//
// The engine only decides; the runner (replay or live) fills the orders and
// reports back with Opened and Closed.
package scalp

import (
	"errors"
	"fmt"
	"time"

	"goldline/data"
)

// Params are the EA's inputs (names in brackets), with grid1.mq5's set file
// xauusdm1.set as the defaults.
type Params struct {
	EMAPeriod       int     // [InpEMAPeriod] EMA of the signal interval
	RSIPeriod       int     // [InpRSIPeriod]
	RSIBuyBelow     float64 // [InpRSI_BuyBelow] oversold
	RSISellAbove    float64 // [InpRSI_SellAbove] overbought
	RSIReturnBuffer float64 // [InpRSI_ReturnBuffer] the cross back is at level ± this

	TrendFilter    bool    // [InpUseEMADirFilter] no trade against the trend EMA's slope
	TrendEMAPeriod int     // [lt_ema_period]
	TrendSlopeBars int     // [lt_ema_slope_bars] slope between the last closed trend bar and this many before
	FlatEps        float64 // [InpFlatEpsFrac] a slope within price × this is flat

	ATRStop bool    // [use_atr_sl] SLFrac is a multiple of the ATR, else a fraction of the price
	SLFrac  float64 // [InpSL_Frac]
	TPFrac  float64 // [InpTP_Frac] take profit distance = stop distance × this
	// TPPriceFrac > 0 sets the take profit distance to price × this instead,
	// apart from the stop (with a fixed order value: a fixed profit)
	TPPriceFrac float64
	ATRPeriod   int     // [InpATRPeriod]
	ATRMinFrac  float64 // [InpATRMinFrac] no entry while ATR / price is below (0: off)
	ATRMaxFrac  float64 // [InpATRMaxFrac] or above (0: off)

	ADXPeriod int     // [InpADXPeriod]
	ADXWilder bool    // [InpUseADXWilder]
	ADXMax    float64 // [InpADXMax] 0: no ADX filter
	DIMax     float64 // [di_diff]
	// ADXDirectional only blocks the side against a strong trend: longs when
	// the ADX is at least ADXMax with -DI ahead of +DI by DIMax, and the
	// reverse. Off, as in the EA: no entry at all while the ADX is at least
	// ADXMax, or either DI is at least DIMax.
	ADXDirectional bool

	MaxSLPerDay int           // [InpMaxSLPerDay] stops in a row that end the day
	MinGap      time.Duration // [InpMinSecondsBetweenTrades] after a stop or a time stop
	MaxHold     time.Duration // [InpMaxHoldingMinutes] 0: off

	// ServerOffset is the broker's server time minus UTC (MT5 servers are
	// usually UTC+2, UTC+3 in the US summer): the day of the stop count starts
	// at 00:00 of that time.
	ServerOffset time.Duration
}

// DefaultParams are xauusdm1.set.
func DefaultParams() Params {
	return Params{
		EMAPeriod: 50, RSIPeriod: 14, RSIBuyBelow: 30, RSISellAbove: 70,
		TrendFilter: true, TrendEMAPeriod: 50, TrendSlopeBars: 3, FlatEps: 0.00015,
		SLFrac: 0.002, TPFrac: 0.55, ATRPeriod: 14, ATRMinFrac: 0.0005, ATRMaxFrac: 0.0015,
		ADXPeriod: 14, ADXWilder: true, ADXMax: 45, DIMax: 42,
		MaxSLPerDay: 6, MinGap: time.Minute, MaxHold: 120 * time.Minute,
		ServerOffset: 2 * time.Hour,
	}
}

func (p Params) Validate() error {
	switch {
	case p.EMAPeriod < 1 || p.RSIPeriod < 1 || p.ATRPeriod < 1 || p.ADXPeriod < 1 || p.TrendEMAPeriod < 1:
		return errors.New("scalp: periods must be at least 1")
	case p.RSIBuyBelow <= 0 || p.RSISellAbove >= 100 || p.RSIBuyBelow >= p.RSISellAbove:
		return errors.New("scalp: need 0 < rsi_buy_below < rsi_sell_above < 100")
	case p.SLFrac <= 0 || (p.TPFrac <= 0 && p.TPPriceFrac <= 0) || p.TPPriceFrac < 0:
		return errors.New("scalp: sl_frac and tp_frac (or tp_price_frac) must be positive")
	case p.TrendSlopeBars < 1:
		return errors.New("scalp: trend_slope_bars must be at least 1")
	case p.MaxSLPerDay < 1:
		return errors.New("scalp: max_sl_per_day must be at least 1")
	case p.MinGap < 0 || p.MaxHold < 0:
		return errors.New("scalp: min_gap and max_hold must not be negative")
	}
	return nil
}

// ExitKind is why a position closed.
type ExitKind int

const (
	ExitStop    ExitKind = iota + 1 // the stop loss order
	ExitTarget                      // the take profit order
	ExitTimeout                     // held MaxHold
	ExitOther                       // closed outside the program (by hand, liquidation)
)

func (k ExitKind) String() string {
	switch k {
	case ExitStop:
		return "止损"
	case ExitTarget:
		return "止盈"
	case ExitTimeout:
		return "超时平仓"
	default:
		return "外部平仓"
	}
}

// Position is the open position.
type Position struct {
	Side   int // 1 long, -1 short
	Entry  float64
	Qty    float64
	Stop   float64
	Target float64
	Opened time.Time
}

// Signal is an entry the engine wants at the close of a bar.
type Signal struct {
	Side   int
	Price  float64 // the close: the reference for the stop and target
	Stop   float64
	Target float64
	Time   time.Time // bar close
}

// Snapshot is the state at a bar close, for the log.
type Snapshot struct {
	Close, EMA, RSI, PrevRSI float64
	ATRFrac                  float64
	ADX, PDI, NDI            float64
	Trend                    int // trend EMA slope: 1 up, -1 down, 0 flat or unknown
	SLToday                  int
	Block                    string // why no entry is possible now, empty when one is
}

// Engine is the strategy state. Feed the trend bars with TrendBar and the
// signal bars with Bar, each at its close; report fills with Opened and
// Closed.
type Engine struct {
	P Params

	ema       EMA
	rsi       RSI
	atr       ATR
	adx       ADX
	trend     EMA
	trendHist []float64 // trend EMA after each closed trend bar (last few)

	prevRSI        float64
	haveRSI        bool
	seenOB, seenOS bool
	lastClose      float64

	Pos *Position

	Day      string    // server-time day of the counters
	SLToday  int       // stops in a row today
	LastExit time.Time // last stop or time stop (the gap before the next entry)
	Halted   bool      // MaxSLPerDay reached today

	Last Snapshot
}

func New(p Params) (*Engine, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &Engine{P: p,
		ema: EMA{Period: p.EMAPeriod}, rsi: RSI{Period: p.RSIPeriod},
		atr: ATR{Period: p.ATRPeriod}, adx: ADX{Period: p.ADXPeriod, Wilder: p.ADXWilder},
		trend: EMA{Period: p.TrendEMAPeriod},
	}, nil
}

// TrendBar feeds a closed bar of the trend interval.
func (e *Engine) TrendBar(k data.Kline) {
	e.trend.Update(k.Close)
	if !e.trend.Ready() {
		return
	}
	e.trendHist = append(e.trendHist, e.trend.Value)
	if n := e.P.TrendSlopeBars + 1; len(e.trendHist) > 2*n {
		e.trendHist = append([]float64(nil), e.trendHist[len(e.trendHist)-n:]...)
	}
}

// TrendDir is the slope of the trend EMA over TrendSlopeBars closed bars,
// against a flat band of FlatEps × price: 1 up, -1 down, 0 flat or not ready.
func (e *Engine) TrendDir(price float64) int {
	n := e.P.TrendSlopeBars
	h := e.trendHist
	if len(h) < n+1 || price <= 0 {
		return 0
	}
	diff := h[len(h)-1] - h[len(h)-1-n]
	if abs(diff) <= price*e.P.FlatEps {
		return 0
	}
	if diff > 0 {
		return 1
	}
	return -1
}

// serverTime is t in the broker's server time.
func (e *Engine) serverTime(t time.Time) time.Time { return t.UTC().Add(e.P.ServerOffset) }

func (e *Engine) newDay(t time.Time) {
	d := e.serverTime(t).Format("2006-01-02")
	if d == e.Day {
		return
	}
	e.Day, e.SLToday, e.Halted = d, 0, false
	e.seenOB, e.seenOS = false, false
}

// Bar feeds a closed signal bar, at its close time `at`, and returns the entry
// to make now, if any. trade false only warms the indicators up.
func (e *Engine) Bar(k data.Kline, at time.Time, trade bool) *Signal {
	e.ema.Update(k.Close)
	e.rsi.Update(k.Close)
	e.atr.Update(k)
	e.adx.Update(k)
	e.lastClose = k.Close
	e.newDay(at)

	rsi := e.rsi.Value
	prev := e.prevRSI
	havePrev := e.haveRSI
	if e.rsi.Ready() {
		e.prevRSI, e.haveRSI = rsi, true
		if rsi >= e.P.RSISellAbove {
			e.seenOB = true
		}
		if rsi <= e.P.RSIBuyBelow {
			e.seenOS = true
		}
	}
	s := Snapshot{Close: k.Close, EMA: e.ema.Value, RSI: rsi, PrevRSI: prev,
		ADX: e.adx.Value, PDI: e.adx.PDI, NDI: e.adx.NDI, Trend: e.TrendDir(k.Close), SLToday: e.SLToday}
	if k.Close > 0 {
		s.ATRFrac = e.atr.Value / k.Close
	}
	s.Block = e.block(at, s)
	e.Last = s
	if !trade || s.Block != "" || !havePrev {
		return nil
	}

	sellLevel := e.P.RSISellAbove - e.P.RSIReturnBuffer
	buyLevel := e.P.RSIBuyBelow + e.P.RSIReturnBuffer
	var side int
	switch {
	case e.seenOS && prev <= buyLevel && rsi > buyLevel && k.Close < e.ema.Value && e.allowed(1, s):
		side = 1
	case e.seenOB && prev >= sellLevel && rsi < sellLevel && k.Close > e.ema.Value && e.allowed(-1, s):
		side = -1
	default:
		return nil
	}
	stop, target := e.Levels(side, k.Close)
	return &Signal{Side: side, Price: k.Close, Stop: stop, Target: target, Time: at}
}

// block is why no entry can be made at `at`, empty when one can.
func (e *Engine) block(at time.Time, s Snapshot) string {
	switch {
	case !e.ready():
		return "指标预热中"
	case e.Pos != nil:
		return "持仓中"
	case e.Halted:
		return fmt.Sprintf("今天已连续止损 %d 次，停到明天", e.SLToday)
	case !e.LastExit.IsZero() && at.Sub(e.LastExit) < e.P.MinGap:
		return "距上次止损/超时平仓不足间隔"
	}
	if e.P.ATRMinFrac > 0 && s.ATRFrac < e.P.ATRMinFrac {
		return fmt.Sprintf("ATR %.4f%% 低于 %.4f%%", s.ATRFrac*100, e.P.ATRMinFrac*100)
	}
	if e.P.ATRMaxFrac > 0 && s.ATRFrac > e.P.ATRMaxFrac {
		return fmt.Sprintf("ATR %.4f%% 高于 %.4f%%", s.ATRFrac*100, e.P.ATRMaxFrac*100)
	}
	if e.P.ADXMax > 0 && !e.P.ADXDirectional && (s.ADX >= e.P.ADXMax || s.PDI >= e.P.DIMax || s.NDI >= e.P.DIMax) {
		return fmt.Sprintf("趋势强 (ADX %.1f, +DI %.1f, -DI %.1f)", s.ADX, s.PDI, s.NDI)
	}
	return ""
}

func (e *Engine) ready() bool {
	return e.ema.Ready() && e.rsi.Ready() && e.atr.Ready() && e.adx.Ready() &&
		(!e.P.TrendFilter || len(e.trendHist) > e.P.TrendSlopeBars)
}

// allowed applies the direction filters: the trend EMA slope and, when
// directional, the ADX.
func (e *Engine) allowed(side int, s Snapshot) bool {
	if e.P.TrendFilter && s.Trend != 0 && s.Trend != side {
		return false
	}
	if e.P.ADXMax > 0 && e.P.ADXDirectional && s.ADX >= e.P.ADXMax {
		if side < 0 && s.PDI-s.NDI >= e.P.DIMax {
			return false
		}
		if side > 0 && s.NDI-s.PDI >= e.P.DIMax {
			return false
		}
	}
	return true
}

// Levels are the stop and target of an entry at price.
func (e *Engine) Levels(side int, price float64) (stop, target float64) {
	dist := price * e.P.SLFrac
	if e.P.ATRStop {
		dist = e.atr.Value * e.P.SLFrac
	}
	tp := dist * e.P.TPFrac
	if e.P.TPPriceFrac > 0 {
		tp = price * e.P.TPPriceFrac
	}
	f := float64(side)
	return price - f*dist, price + f*tp
}

// Opened records the position the runner opened.
func (e *Engine) Opened(p Position) {
	e.Pos = &p
	e.seenOB, e.seenOS = false, false
}

// Closed records the end of the position at `at`.
func (e *Engine) Closed(kind ExitKind, at time.Time) {
	e.Pos = nil
	e.newDay(at)
	switch kind {
	case ExitStop:
		e.LastExit = at
		e.SLToday++
		e.seenOB, e.seenOS = false, false
		if e.SLToday >= e.P.MaxSLPerDay {
			e.Halted = true
		}
	case ExitTarget:
		e.SLToday, e.Halted = 0, false
		e.seenOB, e.seenOS = false, false
	case ExitTimeout, ExitOther:
		e.LastExit = at
	}
}

// Expired reports whether the position has been held MaxHold by now.
func (e *Engine) Expired(now time.Time) bool {
	return e.Pos != nil && e.P.MaxHold > 0 && now.Sub(e.Pos.Opened) >= e.P.MaxHold
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}
