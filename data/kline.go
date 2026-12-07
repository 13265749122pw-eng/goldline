// Package data loads, resamples and downloads klines.
//
// Klines are stored as one gzip CSV per month, 1-minute bars, UTC open times:
//
//	testdata/XAUUSDT/1m/2026-01.csv.gz
//	open_time,open,high,low,close,volume
//	2026-01-01T00:00:00Z,4325.8,4326.1,4324.9,4325.2,12.345
package data

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Kline is one bar. Time is the open time.
type Kline struct {
	Time   time.Time
	Open   float64
	High   float64
	Low    float64
	Close  float64
	Volume float64
}

// ParseInterval turns "1m", "4h", "1d" ... into a duration.
func ParseInterval(s string) (time.Duration, error) {
	if len(s) < 2 {
		return 0, fmt.Errorf("bad interval %q", s)
	}
	n, err := strconv.Atoi(s[:len(s)-1])
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("bad interval %q", s)
	}
	var unit time.Duration
	switch s[len(s)-1] {
	case 'm':
		unit = time.Minute
	case 'h':
		unit = time.Hour
	case 'd':
		unit = 24 * time.Hour
	default:
		return 0, fmt.Errorf("bad interval %q, use m, h or d", s)
	}
	d := time.Duration(n) * unit
	if (24*time.Hour)%d != 0 && d%(24*time.Hour) != 0 {
		return 0, fmt.Errorf("interval %s does not divide a day", s)
	}
	return d, nil
}

// LoadDir reads every *.csv and *.csv.gz file in dir, keeps the bars with
// from <= Time < to (a zero to means no end), and returns them sorted.
func LoadDir(dir string, from, to time.Time) ([]Kline, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.csv*"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no kline files in %s", dir)
	}
	sort.Strings(files)

	var out []Kline
	for _, f := range files {
		ks, err := ReadFile(f)
		if err != nil {
			return nil, err
		}
		for _, k := range ks {
			if k.Time.Before(from) || (!to.IsZero() && !k.Time.Before(to)) {
				continue
			}
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out, nil
}

// ReadFile reads one CSV or gzip CSV file.
func ReadFile(path string) ([]Kline, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		defer gz.Close()
		r = gz
	}

	var out []Kline
	sc := bufio.NewScanner(r)
	line := 0
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "open_time") {
			continue
		}
		k, err := parseLine(text)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, line, err)
		}
		out = append(out, k)
	}
	return out, sc.Err()
}

func parseLine(s string) (Kline, error) {
	f := strings.Split(s, ",")
	if len(f) < 6 {
		return Kline{}, fmt.Errorf("want 6 fields, got %d", len(f))
	}
	t, err := time.Parse(time.RFC3339, f[0])
	if err != nil {
		return Kline{}, err
	}
	var v [5]float64
	for i := range v {
		if v[i], err = strconv.ParseFloat(f[i+1], 64); err != nil {
			return Kline{}, err
		}
	}
	return Kline{Time: t.UTC(), Open: v[0], High: v[1], Low: v[2], Close: v[3], Volume: v[4]}, nil
}

// WriteFile writes klines as a gzip CSV, replacing the file atomically.
func WriteFile(path string, ks []Kline) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(f)
	w := bufio.NewWriter(gz)
	fmt.Fprintln(w, "open_time,open,high,low,close,volume")
	for _, k := range ks {
		fmt.Fprintf(w, "%s,%s,%s,%s,%s,%s\n", k.Time.UTC().Format(time.RFC3339),
			num(k.Open), num(k.High), num(k.Low), num(k.Close), num(k.Volume))
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := gz.Close(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func num(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// Resample merges bars into bars of length d, aligned to UTC midnight (so a
// 1d bar is the Binance daily candle). The last bucket is dropped when the
// source data does not cover all of it.
func Resample(src []Kline, d time.Duration) []Kline {
	if len(src) == 0 {
		return nil
	}
	var out []Kline
	var cur Kline
	var start time.Time
	open := false
	for _, k := range src {
		b := k.Time.Truncate(d)
		if !open || !b.Equal(start) {
			if open {
				out = append(out, cur)
			}
			start, open = b, true
			cur = Kline{Time: b, Open: k.Open, High: k.High, Low: k.Low, Close: k.Close, Volume: k.Volume}
			continue
		}
		if k.High > cur.High {
			cur.High = k.High
		}
		if k.Low < cur.Low {
			cur.Low = k.Low
		}
		cur.Close = k.Close
		cur.Volume += k.Volume
	}

	// the last source bar is 1 minute long: the bucket is complete only if it
	// ends where that bar ends
	last := src[len(src)-1].Time.Add(time.Minute)
	if !start.Add(d).After(last) {
		out = append(out, cur)
	}
	return out
}
