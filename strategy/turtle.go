// Package strategy holds the trading rules. A strategy only sees bars and the
// equity, and answers with market orders; it knows nothing about exchanges.
package strategy

import (
	"fmt"
	"math"
	"time"

	"goldline/data"
)

type Side int

const (
	Buy  Side = 1
	Sell Side = -1
)

func (s Side) String() string {
	if s == Sell {
		return "SELL"
	}
	return "BUY"
}

// Order is a market order filled at the close of the bar that produced it.
type Order struct {
	Side   Side
	Qty    float64
	Reason string
}

// TurtleParams are the rules; see DefaultTurtleParams.
type TurtleParams struct {
	EntryWindow int     // breakout channel, in bars
	ExitWindow  int     // exit channel, in bars
	ATRWindow   int     // N = ATR(ATRWindow), Wilder smoothing
	RiskPerN    float64 // equity fraction a unit gains or loses per N
	AddN        float64 // add a unit every AddN × N in favour
	StopN       float64 // shared stop StopN × N behind the latest unit
	MaxUnits    int
	MaxLeverage float64 // position notional <= equity × MaxLeverage
	Long        bool
	Short       bool
	StopOnWick  bool // check the stop against high/low instead of the close
	// SkipAfterWin skips the first breakout after a winning trade (System 1).
	SkipAfterWin bool
}

func DefaultTurtleParams() TurtleParams {
	return TurtleParams{
		EntryWindow: 20,
		ExitWindow:  10,
		ATRWindow:   20,
		RiskPerN:    0.01,
		AddN:        0.5,
		StopN:       2,
		MaxUnits:    4,
		MaxLeverage: 1,
		Long:        true,
		Short:       true,
	}
}

func (p TurtleParams) Validate() error {
	switch {
	case p.EntryWindow < 1 || p.ExitWindow < 1 || p.ATRWindow < 1:
		return fmt.Errorf("windows must be >= 1")
	case p.RiskPerN <= 0 || p.RiskPerN > 0.05:
		return fmt.Errorf("riskPerN must be in (0, 0.05], got %g", p.RiskPerN)
	case p.AddN <= 0 || p.StopN <= 0:
		return fmt.Errorf("addN and stopN must be positive")
	case p.MaxUnits < 1:
		return fmt.Errorf("maxUnits must be >= 1")
	case p.MaxLeverage <= 0:
		return fmt.Errorf("maxLeverage must be positive")
	case !p.Long && !p.Short:
		return fmt.Errorf("enable long, short or both")
	}
	return nil
}

// Unit is one entry or add-on.
type Unit struct {
	Price float64
	Qty   float64
	Time  time.Time
}

// Position is the open turtle position.
type Position struct {
	Side  Side
	N     float64 // ATR at entry, fixed for the trade
	Units []Unit
	Stop  float64 // shared by all units
}

func (p *Position) Open() bool { return len(p.Units) > 0 }

func (p *Position) Qty() float64 {
	q := 0.0
	for _, u := range p.Units {
		q += u.Qty
	}
	return q
}

// NextAddPrice is AddN × N beyond the latest unit.
func (p *Position) NextAddPrice(addN float64) float64 {
	return p.Units[len(p.Units)-1].Price + float64(p.Side)*addN*p.N
}

func (p *Position) ShouldAdd(price, addN float64) bool {
	next := p.NextAddPrice(addN)
	if p.Side == Sell {
		return price <= next
	}
	return price >= next
}

func (p *Position) StopHit(price float64) bool {
	if p.Side == Sell {
		return price >= p.Stop
	}
	return price <= p.Stop
}

// add records a unit; the first fixes the side and N. The stop moves to
// stopN × N behind the new unit.
func (p *Position) add(side Side, n, price, qty, stopN float64, t time.Time) {
	if !p.Open() {
		p.Side, p.N = side, n
	}
	p.Units = append(p.Units, Unit{Price: price, Qty: qty, Time: t})
	p.Stop = price - float64(p.Side)*stopN*p.N
}

// PnL is the gross profit of the units closed at price.
func (p *Position) PnL(price float64) float64 {
	pnl := 0.0
	for _, u := range p.Units {
		pnl += (price - u.Price) * u.Qty * float64(p.Side)
	}
	return pnl
}

// Turtle runs the Turtle rules, long and short:
//
//   - Entry: a close above the highest high (below the lowest low) of the
//     previous EntryWindow bars.
//   - Size: equity × RiskPerN / N per unit, so one N move is RiskPerN of the equity.
//   - Add: a unit every AddN × N in favour, up to MaxUnits.
//   - Stop: StopN × N behind the latest unit, shared by all units.
//   - Exit: the stop, or a close beyond the opposite ExitWindow channel.
//
// It assumes its orders fill: that holds in the backtest, a live runner must
// check the fills before the next bar.
type Turtle struct {
	P   TurtleParams
	Pos Position

	lastWin bool
	bars    []data.Kline // the last max(window)+1 bars
	atr     ATR
}

func NewTurtle(p TurtleParams) (*Turtle, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &Turtle{P: p, atr: ATR{Window: p.ATRWindow}}, nil
}

// Warmup feeds a bar to the indicators without trading.
func (t *Turtle) Warmup(k data.Kline) {
	t.push(k)
}

func (t *Turtle) push(k data.Kline) {
	t.atr.Update(k)
	t.bars = append(t.bars, k)
	keep := max(t.P.EntryWindow, t.P.ExitWindow) + 1
	if len(t.bars) > keep {
		t.bars = t.bars[len(t.bars)-keep:]
	}
}

func (t *Turtle) ready() bool {
	return t.atr.Ready() && len(t.bars) > max(t.P.EntryWindow, t.P.ExitWindow)
}

// channel is the high and low of the n bars before the current one.
func (t *Turtle) channel(n int) (high, low float64) {
	prev := t.bars[len(t.bars)-1-n : len(t.bars)-1]
	high, low = math.Inf(-1), math.Inf(1)
	for _, b := range prev {
		high = math.Max(high, b.High)
		low = math.Min(low, b.Low)
	}
	return high, low
}

// OnBar handles a closed bar and returns the orders to fill at its close.
// equity is the account value (capital + realized + unrealized profit).
func (t *Turtle) OnBar(k data.Kline, equity float64) []Order {
	t.push(k)
	if !t.ready() {
		return nil
	}

	var orders []Order
	if t.Pos.Open() {
		o, closed := t.manage(k, equity)
		orders = append(orders, o...)
		if !closed {
			return orders
		}
		// closed on this bar: a breakout the other way may open a new trade.
		// equity already includes the closed position's profit as unrealized.
	}
	if o, ok := t.entry(k, equity); ok {
		orders = append(orders, o)
	}
	return orders
}

func (t *Turtle) manage(k data.Kline, equity float64) ([]Order, bool) {
	p := &t.Pos
	price := k.Close

	stopPrice := price
	if t.P.StopOnWick {
		stopPrice = k.Low
		if p.Side == Sell {
			stopPrice = k.High
		}
	}
	if p.StopHit(stopPrice) {
		return []Order{t.closeAll(price, fmt.Sprintf("stop %.2f", p.Stop))}, true
	}

	high, low := t.channel(t.P.ExitWindow)
	if p.Side == Buy && price < low {
		return []Order{t.closeAll(price, fmt.Sprintf("below %d-bar low %.2f", t.P.ExitWindow, low))}, true
	}
	if p.Side == Sell && price > high {
		return []Order{t.closeAll(price, fmt.Sprintf("above %d-bar high %.2f", t.P.ExitWindow, high))}, true
	}

	if len(p.Units) < t.P.MaxUnits && p.ShouldAdd(price, t.P.AddN) {
		if o, ok := t.addUnit(p.Side, p.N, k, equity, fmt.Sprintf("add at %.2f", p.NextAddPrice(t.P.AddN))); ok {
			return []Order{o}, false
		}
	}
	return nil, false
}

func (t *Turtle) entry(k data.Kline, equity float64) (Order, bool) {
	price := k.Close
	high, low := t.channel(t.P.EntryWindow)

	var side Side
	switch {
	case t.P.Long && price > high:
		side = Buy
	case t.P.Short && price < low:
		side = Sell
	default:
		return Order{}, false
	}
	if t.P.SkipAfterWin && t.lastWin {
		t.lastWin = false
		return Order{}, false
	}
	return t.addUnit(side, t.atr.Value, k, equity, fmt.Sprintf("%d-bar breakout", t.P.EntryWindow))
}

// minUnitFraction: an add-on the leverage cap cuts below this fraction of its
// planned size is skipped. The first unit is always taken at whatever size the
// cap allows; on short intervals N is small and the planned unit is often far
// above the cap.
const minUnitFraction = 0.5

func (t *Turtle) addUnit(side Side, n float64, k data.Kline, equity float64, reason string) (Order, bool) {
	if n <= 0 || equity <= 0 {
		return Order{}, false
	}
	price := k.Close
	planned := equity * t.P.RiskPerN / n
	room := (equity*t.P.MaxLeverage - t.Pos.Qty()*price) / price
	qty := math.Min(planned, room)
	if qty <= 0 || (t.Pos.Open() && qty < planned*minUnitFraction) {
		return Order{}, false
	}
	t.Pos.add(side, n, price, qty, t.P.StopN, k.Time)
	return Order{Side: side, Qty: qty, Reason: reason}, true
}

// closeAll flattens the position and remembers whether it was a winner.
func (t *Turtle) closeAll(price float64, reason string) Order {
	p := t.Pos
	t.lastWin = p.PnL(price) > 0
	t.Pos = Position{}
	return Order{Side: -p.Side, Qty: p.Qty(), Reason: "exit: " + reason}
}
