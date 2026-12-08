package strategy

import (
	"fmt"
	"math"
	"time"

	"goldline/data"
)

// Swing is a swing-point breakout strategy, after the Swing_Breakout_30min
// MetaTrader EA:
//
//   - A swing high is a bar whose high is strictly above the Frames bars on
//     each side (a fractal); a swing low likewise. Only the most recent one of
//     each is used, and it is confirmed Frames bars after it formed.
//   - A buy is armed at the swing high and a sell at the swing low. When the
//     price trades through an armed level, a market order opens the position.
//   - A level is dropped once a later bar has traded through it (it already
//     broke out without us), and with OncePerPivot each swing point is traded
//     at most once.
//   - The stop is StopLoss (a fraction) behind the entry. Once the position is
//     TrailingMult × StopLoss in profit, the stop trails the price at that same
//     distance and only ever moves in the position's favour (TrailingMult 0
//     keeps the stop fixed). With TakeProfit > 0 the position is also closed
//     once it is TakeProfit (a fraction) in profit; the EA has no take profit.
//   - Filters: new entries only while ATR / price is within [ATRMinPct,
//     ATRMaxPct], and, with UseEMA, only in the direction of the EMA slope on
//     the trend interval (both directions while it is flat).
//
// With Mode "chan" the entries come from Chan theory instead (see chan.go):
// a third buy point (三买) — the price leaves a centre upwards and pulls back
// without re-entering it — arms a buy above the pullback, with a structural
// stop below the pullback's low; a third sell point likewise. With ChanTrend
// only the direction of the price against the last centre of the trend
// interval is traded (none while it is inside that centre). An open position's
// stop follows each new stroke end point (a higher bottom for a long), and
// TakeProfit and TrailingMult still apply when set.
//
// Swing holds the state of one symbol and does no I/O: the caller feeds it
// closed bars and prices, executes the signals it returns and reports the
// fills back.
type Swing struct {
	P SwingParams

	BuyStop  Level // armed long entry, zero when none
	SellStop Level // armed short entry, zero when none
	Pos      *SwingPosition

	UsedHigh time.Time // swing points already traded (OncePerPivot)
	UsedLow  time.Time

	ATRPct float64 // ATR / close of the last closed bar
	ATROK  bool    // ATRPct is within the band
	Dir    int     // EMA slope: +1 up, -1 down, 0 flat or unknown

	Chan ChanStructure // trading interval structure (Mode chan)

	// Mode meanrev
	MR       MeanRevState // indicators of the last bar
	ExitNow  string       // why the position must be closed at market now, empty when not
	LastExit time.Time    // when the last position was closed
}

type SwingParams struct {
	Frames       int     // bars on each side of a swing point
	StopLoss     float64 // stop distance as a fraction of the entry, e.g. 0.002
	TrailingMult float64 // trailing distance = StopLoss × TrailingMult; 0 disables trailing
	TakeProfit   float64 // take-profit distance as a fraction of the entry; 0 means none
	OncePerPivot bool
	Long, Short  bool

	ATRPeriod int
	ATRMinPct float64
	ATRMaxPct float64

	UseEMA    bool
	EMAPeriod int
	SlopeBars int     // slope between the last closed trend bar and this many before it
	FlatEps   float64 // |slope| below this fraction of the price counts as flat

	// Mode is "swing" (or empty) for the swing breakout, "chan" for the third
	// buy/sell points of Chan theory
	Mode    string
	Chan    ChanParams
	MeanRev MeanRevParams
}

// ChanParams are the parameters of Mode chan.
type ChanParams struct {
	MinGap     int     // merged bars between a stroke's two fractals (4: strict stroke)
	StopBuffer float64 // the stop is this fraction beyond the pullback's extreme
	MinStop    float64 // a closer stop (fraction of the entry) is moved out to this distance
	MaxStop    float64 // setups with a stop further than this are skipped; 0 means no limit
	Trend      bool    // trade only the direction of the trend interval's centre
	// FixedStop ignores the structural stop: the stop is StopLoss from the
	// fill and does not follow the strokes (with TakeProfit: fixed exits)
	FixedStop bool
}

func DefaultChanParams() ChanParams {
	return ChanParams{MinGap: 4, StopBuffer: 0.001, MinStop: 0.003, MaxStop: 0.05, Trend: true}
}

func DefaultSwingParams() SwingParams {
	return SwingParams{
		Frames: 2, StopLoss: 0.002, TrailingMult: 0.5, OncePerPivot: true, Long: true, Short: true,
		ATRPeriod: 14, ATRMinPct: 0.0015, ATRMaxPct: 0.025,
		UseEMA: true, EMAPeriod: 50, SlopeBars: 3, FlatEps: 0.0002,
		Mode: "swing", Chan: DefaultChanParams(), MeanRev: DefaultMeanRevParams(),
	}
}

func (p SwingParams) Validate() error {
	switch {
	case p.Frames < 1:
		return fmt.Errorf("frames must be at least 1")
	case p.StopLoss <= 0 || p.StopLoss >= 1:
		return fmt.Errorf("stop_loss must be in (0, 1)")
	case p.TrailingMult < 0:
		return fmt.Errorf("trailing_mult must not be negative")
	case p.TakeProfit < 0 || p.TakeProfit >= 1:
		return fmt.Errorf("take_profit must be in [0, 1)")
	case p.ATRPeriod < 1:
		return fmt.Errorf("atr period must be at least 1")
	case p.UseEMA && (p.EMAPeriod < 1 || p.SlopeBars < 1):
		return fmt.Errorf("ema period and slope_bars must be at least 1")
	case !p.Long && !p.Short:
		return fmt.Errorf("long and short are both disabled")
	case p.Mode != "" && p.Mode != "swing" && p.Mode != "chan" && p.Mode != "meanrev":
		return fmt.Errorf("strategy must be swing, chan or meanrev")
	case p.Mode == "meanrev":
		return p.MeanRev.validate()
	case p.Mode == "chan" && p.Chan.MinGap < 2:
		return fmt.Errorf("chan min_gap must be at least 2")
	case p.Mode == "chan" && (p.Chan.StopBuffer < 0 || p.Chan.MinStop < 0 || p.Chan.MaxStop < 0 ||
		(p.Chan.MaxStop > 0 && p.Chan.MaxStop <= p.Chan.MinStop)):
		return fmt.Errorf("chan stop_buffer / min_stop / max_stop are invalid")
	}
	return nil
}

// Level is an armed entry price and the swing point it comes from.
type Level struct {
	Price float64
	Pivot time.Time // open time of the swing bar (chan: of the centre)
	Stop  float64   // stop of the position it opens; 0: StopLoss from the fill
	// Target is the take profit of the position it opens (meanrev: the
	// middle band); 0: TakeProfit from the fill
	Target float64
}

func (l Level) Armed() bool { return l.Price > 0 }

type SwingPosition struct {
	Side   Side
	Qty    float64
	Entry  float64
	Stop   float64
	Target float64 // take-profit price, 0 when none
	// Initial is the stop the position was opened with (0 in state files
	// written before it existed)
	Initial float64 `json:",omitempty"`
	Pivot   time.Time
	Opened  time.Time
}

// Signal is an order the strategy wants: open a position (Close false) or
// close the whole position (Close true).
type Signal struct {
	Close  bool
	Side   Side // side of the order
	Price  float64
	Pivot  time.Time
	Stop   float64 // entry: the stop of the level, 0 when none
	Target float64 // entry: the take profit of the level, 0 when none
	Reason string
}

func NewSwing(p SwingParams) (*Swing, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &Swing{P: p}, nil
}

// Trail returns the trailing distance as a fraction of the price, 0 when the
// stop does not trail.
func (s *Swing) Trail() float64 { return s.P.StopLoss * s.P.TrailingMult }

// TargetFor returns the take-profit price of a position opened at entry, or 0.
func (s *Swing) TargetFor(side Side, entry float64) float64 {
	if s.P.TakeProfit <= 0 {
		return 0
	}
	return entry * (1 + float64(side)*s.P.TakeProfit)
}

// Pivots returns the indexes of the most recent swing high and swing low in
// bars (oldest first), or -1. Every bar must be closed.
func Pivots(bars []data.Kline, frames int) (high, low int) {
	high, low = -1, -1
	for i := len(bars) - 1 - frames; i >= frames && (high < 0 || low < 0); i-- {
		isHigh, isLow := true, true
		for j := 1; j <= frames; j++ {
			if bars[i-j].High >= bars[i].High || bars[i+j].High >= bars[i].High {
				isHigh = false
			}
			if bars[i-j].Low <= bars[i].Low || bars[i+j].Low <= bars[i].Low {
				isLow = false
			}
		}
		if isHigh && high < 0 {
			high = i
		}
		if isLow && low < 0 {
			low = i
		}
	}
	return high, low
}

// OnBar re-evaluates the filters and the armed levels. bars are the closed bars
// of the trading interval and trend those of the EMA interval, oldest first.
func (s *Swing) OnBar(bars, trend []data.Kline) {
	n := len(bars)
	if n == 0 {
		return
	}
	last := bars[n-1]

	s.ATRPct, s.ATROK = math.NaN(), false
	if atr := SeriesATR(bars, s.P.ATRPeriod); !math.IsNaN(atr[n-1]) && last.Close > 0 {
		s.ATRPct = atr[n-1] / last.Close
		s.ATROK = s.ATRPct >= s.P.ATRMinPct && s.ATRPct <= s.P.ATRMaxPct
	}
	switch s.P.Mode {
	case "chan":
		s.onBarChan(bars, trend)
		return
	case "meanrev":
		s.onBarMeanRev(bars, trend)
		return
	}
	s.Dir = s.emaDirection(trend, last.Close)

	hi, lo := Pivots(bars, s.P.Frames)

	s.BuyStop = Level{}
	if hi >= 0 && s.P.Long && s.allowed(Buy) {
		pivot := bars[hi]
		broken := false
		for _, k := range bars[hi+1:] {
			if k.High > pivot.High {
				broken = true
				break
			}
		}
		used := s.P.OncePerPivot && pivot.Time.Equal(s.UsedHigh)
		if !broken && !used && last.Close < pivot.High {
			s.BuyStop = Level{Price: pivot.High, Pivot: pivot.Time}
		}
	}

	s.SellStop = Level{}
	if lo >= 0 && s.P.Short && s.allowed(Sell) {
		pivot := bars[lo]
		broken := false
		for _, k := range bars[lo+1:] {
			if k.Low < pivot.Low {
				broken = true
				break
			}
		}
		used := s.P.OncePerPivot && pivot.Time.Equal(s.UsedLow)
		if !broken && !used && last.Close > pivot.Low {
			s.SellStop = Level{Price: pivot.Low, Pivot: pivot.Time}
		}
	}
}

func (s *Swing) emaDirection(trend []data.Kline, price float64) int {
	if !s.P.UseEMA || len(trend) == 0 {
		return 0
	}
	ema := SeriesEMA(closes(trend), s.P.EMAPeriod)
	now := len(ema) - 1
	back := now - s.P.SlopeBars
	if back < 0 || math.IsNaN(ema[now]) || math.IsNaN(ema[back]) {
		return 0
	}
	diff := ema[now] - ema[back]
	if math.Abs(diff) <= price*s.P.FlatEps {
		return 0
	}
	if diff > 0 {
		return 1
	}
	return -1
}

func (s *Swing) allowed(side Side) bool {
	return s.Dir == 0 || s.Dir == int(side)
}

// OnPrice checks a trade price against the stop of the open position, or
// against the armed levels when flat. canEnter is false outside trading hours.
// It returns the order to send, if any; the stop is trailed in place.
func (s *Swing) OnPrice(price float64, canEnter bool) (Signal, bool) {
	if s.P.Mode == "meanrev" {
		return s.onPriceMeanRev(price, canEnter)
	}
	if p := s.Pos; p != nil {
		trail := s.Trail()
		if p.Target > 0 && float64(p.Side)*(price-p.Target) >= 0 {
			return Signal{Close: true, Side: -p.Side, Price: price, Reason: fmt.Sprintf("止盈 %.6g", p.Target)}, true
		}
		if p.Side == Buy {
			if trail > 0 && (price-p.Entry)/p.Entry >= trail {
				p.Stop = max(p.Stop, price*(1-trail))
			}
			if price <= p.Stop {
				return Signal{Close: true, Side: Sell, Price: price, Reason: s.stopReason()}, true
			}
		} else {
			if trail > 0 && (p.Entry-price)/p.Entry >= trail {
				p.Stop = min(p.Stop, price*(1+trail))
			}
			if price >= p.Stop {
				return Signal{Close: true, Side: Buy, Price: price, Reason: s.stopReason()}, true
			}
		}
		return Signal{}, false
	}

	if !canEnter || !s.ATROK {
		return Signal{}, false
	}
	if s.BuyStop.Armed() && price >= s.BuyStop.Price {
		return Signal{Side: Buy, Price: price, Pivot: s.BuyStop.Pivot, Stop: s.BuyStop.Stop,
			Reason: s.entryReason(Buy, s.BuyStop.Price)}, true
	}
	if s.SellStop.Armed() && price <= s.SellStop.Price {
		return Signal{Side: Sell, Price: price, Pivot: s.SellStop.Pivot, Stop: s.SellStop.Stop,
			Reason: s.entryReason(Sell, s.SellStop.Price)}, true
	}
	return Signal{}, false
}

func (s *Swing) entryReason(side Side, level float64) string {
	switch {
	case s.P.Mode == "chan" && side == Buy:
		return fmt.Sprintf("三买: 突破回调高点 %g", level)
	case s.P.Mode == "chan":
		return fmt.Sprintf("三卖: 跌破反弹低点 %g", level)
	case s.P.Mode == "meanrev" && side == Buy:
		return fmt.Sprintf("均值回归: 限价买在下轨 %.6g", level)
	case s.P.Mode == "meanrev":
		return fmt.Sprintf("均值回归: 限价卖在上轨 %.6g", level)
	case side == Buy:
		return fmt.Sprintf("突破摆动高点 %g", level)
	}
	return fmt.Sprintf("跌破摆动低点 %g", level)
}

func (s *Swing) stopReason() string {
	p := s.Pos
	initial := p.Initial
	if initial == 0 {
		initial = p.Entry * (1 - float64(p.Side)*s.P.StopLoss)
	}
	if math.Abs(p.Stop-initial) > 1e-9*p.Entry {
		return fmt.Sprintf("追踪止损 %.6g", p.Stop)
	}
	return fmt.Sprintf("止损 %.6g", p.Stop)
}

// Opened records a filled entry: the swing point is used up and the stop set.
func (s *Swing) Opened(side Side, qty, price float64, pivot, at time.Time) {
	s.OpenedAt(side, qty, price, Level{Price: price, Pivot: pivot}, at)
}

// OpenedAt records an entry filled at price from lvl: the stop is lvl.Stop
// when it is on the right side of the price, else StopLoss from the price.
func (s *Swing) OpenedAt(side Side, qty, price float64, lvl Level, at time.Time) {
	pivot := lvl.Pivot
	stop := price * (1 - float64(side)*s.P.StopLoss)
	if lvl.Stop > 0 && float64(side)*(price-lvl.Stop) > 0 {
		stop = lvl.Stop
	}
	target := s.TargetFor(side, price)
	if s.P.Mode == "meanrev" {
		target = s.meanRevTarget(side, price, lvl.Target)
	}
	s.Pos = &SwingPosition{
		Side: side, Qty: qty, Entry: price, Pivot: pivot, Opened: at,
		Stop: stop, Initial: stop,
		Target: target,
	}
	if side == Buy {
		s.UsedHigh, s.BuyStop = pivot, Level{}
	} else {
		s.UsedLow, s.SellStop = pivot, Level{}
	}
}

// Skip drops an armed level until the next bar, e.g. when the order was
// rejected, so that it is not retried on every trade.
func (s *Swing) Skip(side Side) {
	if side == Buy {
		s.BuyStop = Level{}
	} else {
		s.SellStop = Level{}
	}
}

// Closed records that the position is gone.
func (s *Swing) Closed() {
	s.Pos, s.ExitNow, s.LastExit = nil, "", time.Now()
}

// onPriceMeanRev is OnPrice of Mode meanrev, with limit order semantics: a
// resting limit fills at its own price once a trade goes through it (a trade
// at the price alone may leave it unfilled in the queue).
func (s *Swing) onPriceMeanRev(price float64, canEnter bool) (Signal, bool) {
	if p := s.Pos; p != nil {
		side := float64(p.Side)
		switch {
		case s.ExitNow != "":
			return Signal{Close: true, Side: -p.Side, Price: price, Reason: s.ExitNow}, true
		case p.Target > 0 && side*(price-p.Target) > 0:
			return Signal{Close: true, Side: -p.Side, Price: p.Target, Reason: fmt.Sprintf("止盈 (中轨) %.6g", p.Target)}, true
		case side*(price-p.Stop) <= 0:
			return Signal{Close: true, Side: -p.Side, Price: price, Reason: s.stopReason()}, true
		}
		return Signal{}, false
	}
	if !canEnter || !s.ATROK {
		return Signal{}, false
	}
	for _, l := range []struct {
		side Side
		lvl  Level
	}{{Buy, s.BuyStop}, {Sell, s.SellStop}} {
		if l.lvl.Armed() && float64(l.side)*(l.lvl.Price-price) >= 0 { // touched: market order
			return Signal{Side: l.side, Price: l.lvl.Price, Pivot: l.lvl.Pivot, Stop: l.lvl.Stop, Target: l.lvl.Target,
				Reason: s.entryReason(l.side, l.lvl.Price)}, true
		}
	}
	return Signal{}, false
}
