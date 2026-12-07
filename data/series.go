package data

import "time"

// Series is a kline series of one interval kept up to date from trades: seed it
// with the history from REST, then feed it every trade. Bars are aligned to
// UTC like Binance's, and an interval without trades becomes a flat bar at the
// previous close, as Binance does.
type Series struct {
	Interval time.Duration
	// Max is the number of closed bars kept; 0 keeps all.
	Max int

	closed []Kline
	cur    Kline
	open   bool // cur is valid
	traded bool // cur has had a trade (else it is a flat placeholder)
}

func NewSeries(interval time.Duration, max int) *Series {
	return &Series{Interval: interval, Max: max}
}

// Closed returns the closed bars, oldest first. The slice must not be modified.
func (s *Series) Closed() []Kline { return s.closed }

// Current returns the bar in progress.
func (s *Series) Current() (Kline, bool) { return s.cur, s.open }

// Seed replaces the series with bars (oldest first, as returned by the klines
// endpoint): those that ended by now are closed, a last one still running
// becomes the bar in progress.
func (s *Series) Seed(bars []Kline, now time.Time) {
	s.closed, s.open = nil, false
	for _, k := range bars {
		if !k.Time.Add(s.Interval).After(now) {
			s.push(k)
		} else {
			s.cur, s.open, s.traded = k, true, true
			break
		}
	}
}

// Update applies a trade and returns the bars it closed (usually none, one
// when t is the first trade of a new bar). Trades older than the bar in
// progress are ignored.
func (s *Series) Update(t time.Time, price, qty float64) []Kline {
	start := t.UTC().Truncate(s.Interval)
	if s.open && start.Before(s.cur.Time) {
		return nil
	}
	closed := s.rollTo(start)
	if !s.open || !s.traded { // first trade of the bar: it is the open
		s.cur = Kline{Time: start, Open: price, High: price, Low: price, Close: price}
		s.open, s.traded = true, true
	}
	s.cur.High = max(s.cur.High, price)
	s.cur.Low = min(s.cur.Low, price)
	s.cur.Close = price
	s.cur.Volume += qty
	return closed
}

// Roll closes the bar in progress once now is past its end, for intervals
// without trades, and returns the bars closed. Pass a time a little behind the
// clock so that the last trades of a bar can still arrive.
func (s *Series) Roll(now time.Time) []Kline {
	if !s.open {
		return nil
	}
	return s.rollTo(now.UTC().Truncate(s.Interval))
}

// rollTo closes bars until the bar in progress starts at start, filling empty
// intervals with flat bars.
func (s *Series) rollTo(start time.Time) []Kline {
	var closed []Kline
	for s.open && s.cur.Time.Before(start) {
		done := s.cur
		s.push(done)
		closed = append(closed, done)
		c := done.Close
		s.cur = Kline{Time: done.Time.Add(s.Interval), Open: c, High: c, Low: c, Close: c}
		s.traded = false
	}
	return closed
}

func (s *Series) push(k Kline) {
	s.closed = append(s.closed, k)
	if s.Max > 0 && len(s.closed) > 2*s.Max { // trim in batches
		s.closed = append([]Kline(nil), s.closed[len(s.closed)-s.Max:]...)
	}
}
