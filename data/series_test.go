package data

import (
	"testing"
	"time"
)

func TestSeriesFromHistoryAndTrades(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	s := NewSeries(30*time.Minute, 0)
	// two closed bars and one in progress at 11:10
	s.Seed([]Kline{
		{Time: t0, Open: 1, High: 2, Low: 1, Close: 2},
		{Time: t0.Add(30 * time.Minute), Open: 2, High: 3, Low: 2, Close: 3},
		{Time: t0.Add(60 * time.Minute), Open: 3, High: 4, Low: 3, Close: 3.5},
	}, t0.Add(70*time.Minute))
	if len(s.Closed()) != 2 {
		t.Fatalf("closed %d", len(s.Closed()))
	}

	if c := s.Update(t0.Add(75*time.Minute), 5, 1); len(c) != 0 {
		t.Fatal("no bar should close yet")
	}
	if c := s.Update(t0.Add(50*time.Minute), 100, 1); len(c) != 0 { // late trade of an old bar: ignored
		t.Fatal("late trade")
	}
	// 11:30-12:30 has no trades; the next trade is at 12:31
	c := s.Update(t0.Add(151*time.Minute), 6, 1)
	if len(c) != 3 {
		t.Fatalf("want the 11:00 bar and flat 11:30 and 12:00 bars, got %+v", c)
	}
	if c[0].High != 5 || c[0].Close != 5 || c[0].Low != 3 {
		t.Fatalf("11:00 bar %+v", c[0])
	}
	if c[1].Time != t0.Add(90*time.Minute) || c[1].Open != 5 || c[1].High != 5 || c[1].Volume != 0 {
		t.Fatalf("flat bar %+v", c[1])
	}
	if got := s.Closed(); len(got) != 5 || got[4].Time != t0.Add(120*time.Minute) {
		t.Fatalf("closed %+v", got)
	}
	if cur, _ := s.Current(); cur.Time != t0.Add(150*time.Minute) || cur.Open != 6 {
		t.Fatalf("current %+v", cur)
	}
}

func TestSeriesRoll(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	s := NewSeries(time.Hour, 0)
	s.Update(t0.Add(time.Minute), 10, 1)
	if c := s.Roll(t0.Add(59 * time.Minute)); len(c) != 0 {
		t.Fatal("too early")
	}
	c := s.Roll(t0.Add(61 * time.Minute))
	if len(c) != 1 || c[0].Close != 10 {
		t.Fatalf("got %+v", c)
	}
	cur, ok := s.Current()
	if !ok || cur.Time != t0.Add(time.Hour) || cur.Open != 10 {
		t.Fatalf("current %+v", cur)
	}
	// the first trade of the placeholder bar is its open
	s.Update(t0.Add(62*time.Minute), 12, 1)
	if cur, _ := s.Current(); cur.Open != 12 || cur.Low != 12 {
		t.Fatalf("current after trade %+v", cur)
	}
}
