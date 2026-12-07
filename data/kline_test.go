package data

import (
	"path/filepath"
	"testing"
	"time"
)

func TestParseInterval(t *testing.T) {
	for s, want := range map[string]time.Duration{"1m": time.Minute, "15m": 15 * time.Minute, "4h": 4 * time.Hour, "1d": 24 * time.Hour} {
		got, err := ParseInterval(s)
		if err != nil || got != want {
			t.Fatalf("%s: got %v %v", s, got, err)
		}
	}
	for _, s := range []string{"", "7m", "5x", "0h"} {
		if _, err := ParseInterval(s); err == nil {
			t.Fatalf("%q should fail", s)
		}
	}
}

func TestResample(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var src []Kline
	for i := range 150 { // 2.5 hours of minutes
		p := float64(100 + i)
		src = append(src, Kline{Time: t0.Add(time.Duration(i) * time.Minute), Open: p, High: p + 1, Low: p - 1, Close: p + 0.5, Volume: 1})
	}
	out := Resample(src, time.Hour)
	if len(out) != 2 {
		t.Fatalf("the partial third hour must be dropped, got %d bars", len(out))
	}
	h := out[1]
	if !h.Time.Equal(t0.Add(time.Hour)) || h.Open != 160 || h.High != 220 || h.Low != 159 || h.Close != 219.5 || h.Volume != 60 {
		t.Fatalf("bad bar %+v", h)
	}
}

func TestWriteReadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "2026-01.csv.gz")
	in := []Kline{{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Open: 1, High: 2, Low: 0.5, Close: 1.5, Volume: 10}}
	if err := WriteFile(path, in); err != nil {
		t.Fatal(err)
	}
	out, err := ReadFile(path)
	if err != nil || len(out) != 1 || out[0] != in[0] {
		t.Fatalf("got %v %v", out, err)
	}
}

func TestLoadTestdata(t *testing.T) {
	ks, err := LoadDir("../testdata/XAUUSDT/1m", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Skip("no testdata:", err)
	}
	if len(ks) != 1440 {
		t.Fatalf("want 1440 minutes on 2026-01-01, got %d", len(ks))
	}
}
