package data

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

// FuturesKlinesURL is Binance's public USDⓈ-M futures kline endpoint (no API key).
const FuturesKlinesURL = "https://fapi.binance.com/fapi/v1/klines"

// Download fetches the closed 1-minute klines of symbol from since until now and
// merges them into the monthly files under dir. It returns how many bars were new.
func Download(symbol, dir string, since time.Time, logf func(string, ...any)) (int, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	now := time.Now().UTC()

	var fetched []Kline
	cursor := since.UTC().Truncate(time.Minute)
	for cursor.Before(now) {
		batch, err := fetch(client, symbol, cursor)
		if err != nil {
			return 0, err
		}
		if len(batch) == 0 {
			break
		}
		for _, k := range batch {
			if k.Time.Add(time.Minute).After(now) { // still open
				continue
			}
			fetched = append(fetched, k)
		}
		cursor = batch[len(batch)-1].Time.Add(time.Minute)
		if logf != nil {
			logf("fetched up to %s", cursor.Format(time.RFC3339))
		}
		if len(batch) < 1500 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	// merge per month
	byMonth := map[string][]Kline{}
	for _, k := range fetched {
		m := k.Time.Format("2006-01")
		byMonth[m] = append(byMonth[m], k)
	}
	added := 0
	for m, ks := range byMonth {
		path := filepath.Join(dir, m+".csv.gz")
		existing, _ := ReadFile(path) // a missing file is an empty month
		seen := map[int64]bool{}
		for _, k := range existing {
			seen[k.Time.Unix()] = true
		}
		for _, k := range ks {
			if !seen[k.Time.Unix()] {
				existing = append(existing, k)
				seen[k.Time.Unix()] = true
				added++
			}
		}
		sort.Slice(existing, func(i, j int) bool { return existing[i].Time.Before(existing[j].Time) })
		if err := WriteFile(path, existing); err != nil {
			return added, err
		}
	}
	return added, nil
}

// LastTime returns the open time of the newest bar in dir, or the zero time.
func LastTime(dir string) time.Time {
	files, _ := filepath.Glob(filepath.Join(dir, "*.csv*"))
	if len(files) == 0 {
		return time.Time{}
	}
	sort.Strings(files)
	ks, err := ReadFile(files[len(files)-1])
	if err != nil || len(ks) == 0 {
		return time.Time{}
	}
	return ks[len(ks)-1].Time
}

func fetch(client *http.Client, symbol string, start time.Time) ([]Kline, error) {
	q := url.Values{}
	q.Set("symbol", symbol)
	q.Set("interval", "1m")
	q.Set("startTime", strconv.FormatInt(start.UnixMilli(), 10))
	q.Set("limit", "1500")

	resp, err := client.Get(FuturesKlinesURL + "?" + q.Encode())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("binance klines: HTTP %d", resp.StatusCode)
	}

	var raw [][]any
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	out := make([]Kline, 0, len(raw))
	for _, r := range raw {
		if len(r) < 6 {
			continue
		}
		ms, _ := r[0].(float64)
		k := Kline{Time: time.UnixMilli(int64(ms)).UTC()}
		for i, dst := range []*float64{&k.Open, &k.High, &k.Low, &k.Close, &k.Volume} {
			s, _ := r[i+1].(string)
			if *dst, err = strconv.ParseFloat(s, 64); err != nil {
				return nil, fmt.Errorf("binance klines: %w", err)
			}
		}
		out = append(out, k)
	}
	return out, nil
}
