package strategy

import (
	"math"
	"time"

	"goldline/data"
)

// Chan theory (缠论) structure, after chan.py: bars with containment merged,
// fractals (分型), strokes (笔) and centres (中枢). The rules are fixed here,
// so the same bars always give the same structure:
//
//   - Containment (包含): when one bar's range contains the other's, the two
//     are merged — in an up move to the higher high and higher low, in a down
//     move to the lower high and lower low. The move is up when the last
//     merged bar has a higher high than the one before it.
//   - Fractal (分型): a top is a merged bar whose high is above both
//     neighbours; a bottom likewise with lows. It is confirmed by the bar
//     after it, and later bars cannot undo it.
//   - Stroke (笔): runs from a fractal to the next fractal of the other kind,
//     at least MinGap merged bars further on (4 means the two fractals share
//     no bar), and the top must be above the bottom. A later fractal of the
//     same kind as the last end point, but more extreme, extends the stroke.
//     So the last stroke is tentative; every earlier one is final.
//   - Centre (中枢): the overlap of three consecutive final strokes,
//     [ZD, ZG] = [highest low, lowest high], extended by each following
//     stroke that still overlaps it. ZG and ZD stay those of the first three.

// CBar is a bar after containment merging.
type CBar struct {
	High, Low         float64
	HighTime, LowTime time.Time // open time of the raw bar of the high / low
}

// MergeBars merges contained bars.
func MergeBars(bars []data.Kline) []CBar {
	out := make([]CBar, 0, len(bars))
	for _, k := range bars {
		c := CBar{High: k.High, Low: k.Low, HighTime: k.Time, LowTime: k.Time}
		n := len(out)
		if n == 0 {
			out = append(out, c)
			continue
		}
		last := &out[n-1]
		inside := c.High <= last.High && c.Low >= last.Low
		outside := c.High >= last.High && c.Low <= last.Low
		if !inside && !outside {
			out = append(out, c)
			continue
		}
		up := n < 2 || last.High > out[n-2].High
		if up {
			if c.High > last.High {
				last.High, last.HighTime = c.High, c.HighTime
			}
			if c.Low > last.Low {
				last.Low, last.LowTime = c.Low, c.LowTime
			}
		} else {
			if c.High < last.High {
				last.High, last.HighTime = c.High, c.HighTime
			}
			if c.Low < last.Low {
				last.Low, last.LowTime = c.Low, c.LowTime
			}
		}
	}
	return out
}

// Fractal is a top or bottom fractal of merged bars.
type Fractal struct {
	Top   bool
	Idx   int       // index of the merged bar
	Price float64   // its high (top) or low (bottom)
	Time  time.Time // open time of the raw bar of that price
}

// Fractals finds the confirmed fractals of merged bars, in order.
func Fractals(m []CBar) []Fractal {
	var out []Fractal
	for i := 1; i+1 < len(m); i++ {
		switch {
		case m[i].High > m[i-1].High && m[i].High > m[i+1].High:
			out = append(out, Fractal{Top: true, Idx: i, Price: m[i].High, Time: m[i].HighTime})
		case m[i].Low < m[i-1].Low && m[i].Low < m[i+1].Low:
			out = append(out, Fractal{Idx: i, Price: m[i].Low, Time: m[i].LowTime})
		}
	}
	return out
}

// Stroke (笔) runs between two fractals of opposite kinds.
type Stroke struct{ From, To Fractal }

func (s Stroke) Up() bool { return s.To.Top }
func (s Stroke) High() float64 {
	return math.Max(s.From.Price, s.To.Price)
}
func (s Stroke) Low() float64 {
	return math.Min(s.From.Price, s.To.Price)
}

// Strokes links the fractals into strokes; the last one is tentative.
func Strokes(fx []Fractal, minGap int) []Stroke {
	var pts []Fractal
	for _, f := range fx {
		n := len(pts)
		if n == 0 {
			pts = append(pts, f)
			continue
		}
		last := pts[n-1]
		if f.Top == last.Top {
			if (f.Top && f.Price > last.Price) || (!f.Top && f.Price < last.Price) {
				pts[n-1] = f // the move goes on: extend the stroke
			}
			continue
		}
		if f.Idx-last.Idx < minGap {
			continue
		}
		if (f.Top && f.Price <= last.Price) || (!f.Top && f.Price >= last.Price) {
			continue
		}
		pts = append(pts, f)
	}
	var out []Stroke
	for i := 1; i < len(pts); i++ {
		out = append(out, Stroke{pts[i-1], pts[i]})
	}
	return out
}

// Centre (中枢) is the overlap of at least three consecutive strokes.
type Centre struct {
	ZG, ZD     float64 // upper and lower edge
	Start, End int     // indexes of its first and last stroke
	Time       time.Time
}

// Centres finds the centres of final strokes, in order.
func Centres(st []Stroke) []Centre {
	var out []Centre
	for i := 0; i+2 < len(st); {
		zg := math.Min(st[i].High(), math.Min(st[i+1].High(), st[i+2].High()))
		zd := math.Max(st[i].Low(), math.Max(st[i+1].Low(), st[i+2].Low()))
		if zg <= zd {
			i++
			continue
		}
		c := Centre{ZG: zg, ZD: zd, Start: i, End: i + 2, Time: st[i].From.Time}
		j := i + 3
		for j < len(st) && st[j].Low() < zg && st[j].High() > zd {
			c.End = j
			j++
		}
		out = append(out, c)
		i = j
	}
	return out
}

// ChanStructure is the structure of a bar series.
type ChanStructure struct {
	Merged  []CBar
	Strokes []Stroke // the last one is tentative
	Centres []Centre // of the final strokes
}

// AnalyzeChan builds the structure of closed bars.
func AnalyzeChan(bars []data.Kline, minGap int) ChanStructure {
	var s ChanStructure
	s.Merged = MergeBars(bars)
	s.Strokes = Strokes(Fractals(s.Merged), minGap)
	if n := len(s.Strokes); n > 1 {
		s.Centres = Centres(s.Strokes[:n-1])
	}
	return s
}

// Trend is +1 when the price is above the last centre, -1 below it and 0
// inside it or without a centre.
func (s ChanStructure) Trend(price float64) int {
	if len(s.Centres) == 0 {
		return 0
	}
	c := s.Centres[len(s.Centres)-1]
	switch {
	case price > c.ZG:
		return 1
	case price < c.ZD:
		return -1
	}
	return 0
}

// Setup is an armed third buy or sell point (三买 / 三卖).
type Setup struct {
	Trigger float64   // entry: the break of the high (low) after the pullback
	Stop    float64   // structural stop: beyond the pullback's extreme
	Centre  Centre    // the centre the price left
	Pivot   time.Time // identifies the setup: the centre's start
}

// ThirdPoint returns the third buy (side Buy) or sell point of the structure,
// if the last stroke is a pullback that stays outside the centre:
//
//   - the last final stroke L belongs to the last centre (it overlaps it) but
//     is not one of its first three strokes, and leaves it: an up stroke
//     ending above ZG (down: below ZD);
//   - the tentative stroke P after it pulls back without reaching the centre:
//     its low stays above ZG (down: its high below ZD), and its end is a
//     confirmed fractal.
//
// The entry triggers above the highest high since that bottom fractal (a
// sell below the lowest low since the top fractal); the stop is buffer (a
// fraction) beyond P's extreme.
func (s ChanStructure) ThirdPoint(side Side, buffer float64) (Setup, bool) {
	n := len(s.Strokes)
	if n < 5 || len(s.Centres) == 0 {
		return Setup{}, false
	}
	c := s.Centres[len(s.Centres)-1]
	l, p := s.Strokes[n-2], s.Strokes[n-1]
	if c.End != n-2 || c.End-c.Start < 3 {
		return Setup{}, false
	}
	after := s.Merged[p.To.Idx+1:]
	if side == Buy {
		if !l.Up() || l.High() <= c.ZG || p.Up() || p.Low() <= c.ZG {
			return Setup{}, false
		}
		trig := 0.0
		for _, b := range after {
			trig = math.Max(trig, b.High)
		}
		return Setup{Trigger: trig, Stop: p.Low() * (1 - buffer), Centre: c, Pivot: c.Time}, true
	}
	if l.Up() || l.Low() >= c.ZD || !p.Up() || p.High() >= c.ZD {
		return Setup{}, false
	}
	trig := math.Inf(1)
	for _, b := range after {
		trig = math.Min(trig, b.Low)
	}
	return Setup{Trigger: trig, Stop: p.High() * (1 + buffer), Centre: c, Pivot: c.Time}, true
}

// LastSwing returns the most recent stroke end point that is a bottom (side
// Buy) or a top (side Sell).
func (s ChanStructure) LastSwing(side Side) (Fractal, bool) {
	for i := len(s.Strokes) - 1; i >= 0; i-- {
		for _, f := range []Fractal{s.Strokes[i].To, s.Strokes[i].From} {
			if f.Top == (side == Sell) {
				return f, true
			}
		}
	}
	return Fractal{}, false
}

// onBarChan is OnBar of Mode chan.
func (s *Swing) onBarChan(bars, trend []data.Kline) {
	p := s.P.Chan
	last := bars[len(bars)-1]
	s.Chan = AnalyzeChan(bars, p.MinGap)
	s.Dir = 0
	if p.Trend {
		s.Dir = AnalyzeChan(trend, p.MinGap).Trend(last.Close)
	}
	if s.Pos != nil && !p.FixedStop {
		s.trailChan(last.Close)
	}

	s.BuyStop, s.SellStop = Level{}, Level{}
	for _, side := range []Side{Buy, Sell} {
		if (side == Buy && !s.P.Long) || (side == Sell && !s.P.Short) || (p.Trend && s.Dir != int(side)) {
			continue
		}
		st, ok := s.Chan.ThirdPoint(side, p.StopBuffer)
		if !ok {
			continue
		}
		used := s.UsedHigh
		if side == Sell {
			used = s.UsedLow
		}
		if s.P.OncePerPivot && st.Pivot.Equal(used) {
			continue // one trade per centre and direction
		}
		if float64(side)*(last.Close-st.Trigger) >= 0 {
			continue // already past the trigger: it broke out without us
		}
		lvl := Level{Price: st.Trigger, Pivot: st.Pivot}
		if !p.FixedStop { // structural stop
			dist := float64(side) * (st.Trigger - st.Stop) / st.Trigger
			if p.MaxStop > 0 && dist > p.MaxStop {
				continue
			}
			lvl.Stop = st.Stop
			if dist < p.MinStop {
				lvl.Stop = st.Trigger * (1 - float64(side)*p.MinStop)
			}
		}
		if side == Buy {
			s.BuyStop = lvl
		} else {
			s.SellStop = lvl
		}
	}
}

// trailChan moves the stop of the position behind the last stroke end point
// formed after the entry (a bottom for a long), only in its favour.
func (s *Swing) trailChan(price float64) {
	pos := s.Pos
	f, ok := s.Chan.LastSwing(pos.Side)
	if !ok || !f.Time.After(pos.Opened) {
		return
	}
	side := float64(pos.Side)
	stop := f.Price * (1 - side*s.P.Chan.StopBuffer)
	if side*(stop-pos.Stop) > 0 && side*(price-stop) > 0 {
		pos.Stop = stop
	}
}
