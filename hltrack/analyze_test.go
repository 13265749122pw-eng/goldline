package hltrack

import "testing"

func fill(coin, side string, sz, px, start, pnl float64, t, oid int64) Fill {
	return Fill{Coin: coin, Side: side, Sz: Num(sz), Px: Num(px), StartPosition: Num(start), ClosedPnl: Num(pnl), Time: t, Oid: oid, Tid: t}
}

func TestTrips(t *testing.T) {
	fills := []Fill{
		fill("BTC", "B", 1, 100, 0, 0, 1, 1),     // open long
		fill("BTC", "B", 1, 110, 1, 0, 2, 2),     // add
		fill("BTC", "A", 0.5, 120, 2, 7.5, 3, 3), // reduce
		fill("BTC", "A", 1.5, 120, 1.5, 22.5, 4, 4),
		fill("ETH", "A", 2, 10, 0, 0, 5, 5), // open short
		fill("ETH", "B", 3, 9, -2, 2, 6, 6), // flip to long 1
		fill("SOL", "A", 1, 50, 3, 1, 7, 7), // already open before history
		fill("ETH", "A", 1, 11, 1, 2, 8, 8), // close the flipped long
	}
	trips := Trips(fills, "0xme")
	if len(trips) != 4 {
		t.Fatalf("want 4 trips, got %d: %+v", len(trips), trips)
	}
	b := trips[0]
	if b.Coin != "BTC" || !b.Long || b.Entries != 2 || b.Exits != 2 || b.Pnl != 30 || b.Close != 4 || b.MaxSize != 2 {
		t.Errorf("BTC trip wrong: %+v", b)
	}
	e := trips[1]
	if e.Coin != "ETH" || e.Long || e.Close != 6 || e.Pnl != 2 {
		t.Errorf("ETH short wrong: %+v", e)
	}
	e2 := trips[2]
	if e2.Coin != "ETH" || !e2.Long || e2.Open != 6 || e2.Close != 8 || e2.Pnl != 2 {
		t.Errorf("ETH long wrong: %+v", e2)
	}
	if s := trips[3]; s.Coin != "SOL" || !s.Partial || s.Close != 0 {
		t.Errorf("SOL partial wrong: %+v", s)
	}
}

func TestFinalOrders(t *testing.T) {
	o := Order{Oid: 1}
	h := []HistOrder{{Order: o, Status: "filled", StatusTimestamp: 5}, {Order: o, Status: "open", StatusTimestamp: 5}}
	if f := FinalOrders(h); len(f) != 1 || f[0].Status != "filled" {
		t.Fatalf("got %+v", f)
	}
}
