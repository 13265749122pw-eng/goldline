package data

import (
	"archive/zip"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestTickArchives(t *testing.T) {
	d := func(s string) time.Time { tt, _ := time.Parse("2006-01-02", s); return tt }
	got := TickArchives("XAUUSDT", d("2026-10-30"), d("2026-12-03"))
	want := []string{
		"daily/aggTrades/XAUUSDT/XAUUSDT-aggTrades-2026-10-30.zip",
		"daily/aggTrades/XAUUSDT/XAUUSDT-aggTrades-2026-10-31.zip",
		"monthly/aggTrades/XAUUSDT/XAUUSDT-aggTrades-2026-11.zip",
		"daily/aggTrades/XAUUSDT/XAUUSDT-aggTrades-2026-12-01.zip",
		"daily/aggTrades/XAUUSDT/XAUUSDT-aggTrades-2026-12-02.zip",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestParseTick(t *testing.T) {
	tk, err := parseTick("117917312,3735.3,0.002,273022718,273022718,1796342400244,false")
	if err != nil {
		t.Fatal(err)
	}
	if tk.ID != 117917312 || tk.Price != 3735.3 || tk.Qty != 0.002 || tk.BuyerMaker ||
		!tk.Time.Equal(time.UnixMilli(1796342400244)) {
		t.Fatalf("bad tick %+v", tk)
	}
	// microseconds, as in the newer spot archives
	if !epoch(1796342400244123).Equal(time.UnixMicro(1796342400244123)) {
		t.Fatal("microsecond timestamp")
	}
}

func TestReadTicksZip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "XAUUSDT-aggTrades-2026-12-04.zip")
	f, _ := os.Create(path)
	zw := zip.NewWriter(f)
	w, _ := zw.Create("XAUUSDT-aggTrades-2026-12-04.csv")
	w.Write([]byte("agg_trade_id,price,quantity,first_trade_id,last_trade_id,transact_time,is_buyer_maker\n" +
		"1,3735.29,0.005,1,1,1796342400114,true\n" +
		"2,3735.30,0.016,2,3,1796342400242,false\n"))
	zw.Close()
	f.Close()

	var ticks []Tick
	if err := ReadTicks(path, func(tk Tick) error { ticks = append(ticks, tk); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(ticks) != 2 || !ticks[0].BuyerMaker || ticks[1].Price != 3735.30 {
		t.Fatalf("got %+v", ticks)
	}
}
