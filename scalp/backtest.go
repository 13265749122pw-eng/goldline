package scalp

import (
	"errors"
	"math"
	"sort"
	"time"

	"goldline/data"
)

// Costs are the fees of the backtest, as fractions of the order value.
type Costs struct {
	Taker float64 // the market entry, the stop, the time stop
	Maker float64 // the take profit when it is a limit order
	// TPLimit makes the take profit a resting limit order (maker), else a
	// TAKE_PROFIT_MARKET (taker)
	TPLimit bool
	// Slippage is added against the trade on market fills (entry, stop, time
	// stop), as a fraction of the price
	Slippage float64
}

// Trade is one closed position of the backtest.
type Trade struct {
	Side           int
	Opened, Closed time.Time
	Entry, Exit    float64
	Stop, Target   float64
	Qty            float64
	Kind           ExitKind
	Gross, Fees    float64 // USDT
}

func (t Trade) Net() float64 { return t.Gross - t.Fees }

// Backtest replays minute bars: the signal bars (signal interval) and the trend
// bars are built from them, entries are made at the close of the signal bar,
// and exits are checked on every minute. A minute that reaches both the stop
// and the target counts as the stop. Only signals at or after `from` trade;
// the bars before warm the indicators up.
func Backtest(minutes []data.Kline, signalIv, trendIv time.Duration, p Params, c Costs, orderUSDT float64, from time.Time) ([]Trade, error) {
	if signalIv < time.Minute || signalIv%time.Minute != 0 || trendIv%time.Minute != 0 {
		return nil, errors.New("scalp: intervals must be whole minutes")
	}
	if orderUSDT <= 0 {
		return nil, errors.New("scalp: order value must be positive")
	}
	e, err := New(p)
	if err != nil {
		return nil, err
	}
	var trades []Trade
	sig := &bucket{iv: signalIv}
	trd := &bucket{iv: trendIv}

	slip := func(price float64, side int, opening bool) float64 {
		// against the trade: a buy pays more, a sell gets less
		buy := (side > 0) == opening
		if buy {
			return price * (1 + c.Slippage)
		}
		return price * (1 - c.Slippage)
	}
	closePos := func(kind ExitKind, price float64, at time.Time) {
		pos := e.Pos
		exit := price
		fee := c.Taker
		if kind == ExitTarget && c.TPLimit {
			fee = c.Maker
		} else {
			exit = slip(price, pos.Side, false)
		}
		gross := float64(pos.Side) * (exit - pos.Entry) * pos.Qty
		fees := pos.Entry*pos.Qty*c.Taker + exit*pos.Qty*fee
		trades = append(trades, Trade{Side: pos.Side, Opened: pos.Opened, Closed: at, Entry: pos.Entry, Exit: exit,
			Stop: pos.Stop, Target: pos.Target, Qty: pos.Qty, Kind: kind, Gross: gross, Fees: fees})
		e.Closed(kind, at)
	}

	for _, m := range minutes {
		end := m.Time.Add(time.Minute)
		// exits inside this minute (the position was opened at an earlier close)
		if pos := e.Pos; pos != nil {
			hitStop := (pos.Side > 0 && m.Low <= pos.Stop) || (pos.Side < 0 && m.High >= pos.Stop)
			hitTarget := (pos.Side > 0 && m.High >= pos.Target) || (pos.Side < 0 && m.Low <= pos.Target)
			switch {
			case hitStop:
				price := pos.Stop
				if (pos.Side > 0 && m.Open < pos.Stop) || (pos.Side < 0 && m.Open > pos.Stop) {
					price = m.Open // gapped through the stop
				}
				closePos(ExitStop, price, end)
			case hitTarget:
				closePos(ExitTarget, pos.Target, end)
			case e.Expired(end):
				closePos(ExitTimeout, m.Close, end)
			}
		}
		if k, ok := trd.add(m); ok {
			e.TrendBar(k)
		}
		k, ok := sig.add(m)
		if !ok {
			continue
		}
		s := e.Bar(k, end, !end.Before(from))
		if s == nil {
			continue
		}
		entry := slip(s.Price, s.Side, true)
		stop, target := e.Levels(s.Side, entry)
		e.Opened(Position{Side: s.Side, Entry: entry, Qty: orderUSDT / entry, Stop: stop, Target: target, Opened: end})
	}
	return trades, nil
}

// bucket builds bars of iv from minute bars, returning each when its last
// minute arrives.
type bucket struct {
	iv   time.Duration
	cur  data.Kline
	open bool
}

func (b *bucket) add(m data.Kline) (data.Kline, bool) {
	start := m.Time.Truncate(b.iv)
	if !b.open || !b.cur.Time.Equal(start) {
		b.cur = data.Kline{Time: start, Open: m.Open, High: m.High, Low: m.Low, Close: m.Close, Volume: m.Volume}
		b.open = true
	} else {
		b.cur.High = math.Max(b.cur.High, m.High)
		b.cur.Low = math.Min(b.cur.Low, m.Low)
		b.cur.Close = m.Close
		b.cur.Volume += m.Volume
	}
	if m.Time.Add(time.Minute).Equal(start.Add(b.iv)) {
		b.open = false
		return b.cur, true
	}
	return data.Kline{}, false
}

// Stats summarise trades.
type Stats struct {
	Trades, Wins     int
	ByKind           map[ExitKind]int
	Gross, Fees, Net float64
	MaxDrawdown      float64 // USDT, from the peak of the cumulative net
	ProfitFactor     float64 // net wins / net losses
	AvgWin, AvgLoss  float64
	Months           []Month
}

type Month struct {
	Month  string
	Trades int
	Net    float64
}

func Summarize(ts []Trade) Stats {
	s := Stats{ByKind: map[ExitKind]int{}}
	var cum, peak, won, lost float64
	months := map[string]*Month{}
	for _, t := range ts {
		s.Trades++
		s.ByKind[t.Kind]++
		s.Gross += t.Gross
		s.Fees += t.Fees
		n := t.Net()
		if n > 0 {
			s.Wins++
			won += n
		} else {
			lost -= n
		}
		cum += n
		peak = math.Max(peak, cum)
		s.MaxDrawdown = math.Max(s.MaxDrawdown, peak-cum)
		key := t.Closed.Format("2006-01")
		if months[key] == nil {
			months[key] = &Month{Month: key}
		}
		months[key].Trades++
		months[key].Net += n
	}
	s.Net = s.Gross - s.Fees
	if lost > 0 {
		s.ProfitFactor = won / lost
	}
	if s.Wins > 0 {
		s.AvgWin = won / float64(s.Wins)
	}
	if l := s.Trades - s.Wins; l > 0 {
		s.AvgLoss = -lost / float64(l)
	}
	for _, m := range months {
		s.Months = append(s.Months, *m)
	}
	sort.Slice(s.Months, func(i, j int) bool { return s.Months[i].Month < s.Months[j].Month })
	return s
}
