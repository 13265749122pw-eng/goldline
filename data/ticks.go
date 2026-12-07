package data

import (
	"archive/zip"
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ArchiveURL is Binance's public data archive for USDⓈ-M futures.
const ArchiveURL = "https://data.binance.vision/data/futures/um"

// Tick is one aggregated trade: the fills of one taker order at one price.
type Tick struct {
	// Symbol is set by the live stream; the archives hold one symbol per file
	// and leave it empty.
	Symbol string
	ID     int64
	Time   time.Time
	Price  float64
	Qty    float64
	// BuyerMaker is true when the buyer was the maker, i.e. the taker sold.
	BuyerMaker bool
	// FirstID and LastID are the range of raw trade IDs merged into this one.
	FirstID int64
	LastID  int64
}

// CSVHeader is the column order of the aggTrades archives, also used when
// recording the live stream.
const CSVHeader = "agg_trade_id,price,quantity,first_trade_id,last_trade_id,transact_time,is_buyer_maker"

// CSV formats the tick as one archive line (without the newline).
func (t Tick) CSV() string {
	return fmt.Sprintf("%d,%s,%s,%d,%d,%d,%t", t.ID,
		strconv.FormatFloat(t.Price, 'f', -1, 64), strconv.FormatFloat(t.Qty, 'f', -1, 64),
		t.FirstID, t.LastID, t.Time.UnixMilli(), t.BuyerMaker)
}

// TickArchives lists the aggTrades zip names covering [since, until): monthly
// files for the whole months that have ended, daily files for the rest.
func TickArchives(symbol string, since, until time.Time) []string {
	var names []string
	day := since.UTC().Truncate(24 * time.Hour)
	thisMonth := time.Date(until.Year(), until.Month(), 1, 0, 0, 0, 0, time.UTC)
	for day.Before(until) {
		monthStart := time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC)
		nextMonth := monthStart.AddDate(0, 1, 0)
		if day.Equal(monthStart) && !nextMonth.After(thisMonth) {
			names = append(names, fmt.Sprintf("monthly/aggTrades/%s/%s-aggTrades-%s.zip", symbol, symbol, day.Format("2006-01")))
			day = nextMonth
			continue
		}
		names = append(names, fmt.Sprintf("daily/aggTrades/%s/%s-aggTrades-%s.zip", symbol, symbol, day.Format("2006-01-02")))
		day = day.AddDate(0, 0, 1)
	}
	return names
}

// DownloadTicks fetches the aggTrades archives of symbol for [since, until)
// into dir, checks each against its published SHA-256, and skips the files
// already present and valid. A daily file the archive does not have yet (it
// publishes a day later) is reported and skipped.
func DownloadTicks(symbol, dir string, since, until time.Time, workers int, logf func(string, ...any)) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	names := TickArchives(symbol, since, until)
	client := &http.Client{Timeout: 30 * time.Minute}

	jobs := make(chan string)
	errs := make(chan error, len(names))
	var wg sync.WaitGroup
	for range max(workers, 1) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for name := range jobs {
				if err := fetchArchive(client, name, dir, logf); err != nil {
					errs <- fmt.Errorf("%s: %w", filepath.Base(name), err)
				}
			}
		}()
	}
	for _, n := range names {
		jobs <- n
	}
	close(jobs)
	wg.Wait()
	close(errs)

	var failed []string
	for err := range errs {
		failed = append(failed, err.Error())
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		return fmt.Errorf("%d file(s) failed, run the command again to retry:\n  %s", len(failed), strings.Join(failed, "\n  "))
	}
	return nil
}

var errNotPublished = fmt.Errorf("not published yet")

func fetchArchive(client *http.Client, name, dir string, logf func(string, ...any)) error {
	path := filepath.Join(dir, filepath.Base(name))
	want, err := fetchChecksum(client, ArchiveURL+"/"+name+".CHECKSUM")
	if err == errNotPublished {
		logf("skip %s: not published yet", filepath.Base(name))
		return nil
	}
	if err != nil {
		return err
	}

	if got, err := fileSHA256(path); err == nil && got == want {
		logf("ok   %s (already downloaded)", filepath.Base(name))
		return nil
	}

	resp, err := client.Get(ArchiveURL + "/" + name)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		os.Remove(tmp)
		return fmt.Errorf("checksum mismatch: got %s, want %s", got, want)
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	logf("got  %s (%.1f MB)", filepath.Base(name), float64(n)/1e6)
	return nil
}

func fetchChecksum(client *http.Client, url string) (string, error) {
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", errNotPublished
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("checksum: HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 || len(fields[0]) != 64 {
		return "", fmt.Errorf("bad checksum file %q", string(b))
	}
	return fields[0], nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ReadTicks streams the ticks of one aggTrades zip (or plain CSV) to fn, in
// file order. Returning an error from fn stops the read.
func ReadTicks(path string, fn func(Tick) error) error {
	if strings.HasSuffix(path, ".zip") {
		zr, err := zip.OpenReader(path)
		if err != nil {
			return err
		}
		defer zr.Close()
		for _, f := range zr.File {
			rc, err := f.Open()
			if err != nil {
				return err
			}
			err = scanTicks(rc, fn)
			rc.Close()
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
		}
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return scanTicks(f, fn)
}

// TickFiles returns the aggTrades files in dir in time order (monthly files
// sort before the daily files of later months by name).
func TickFiles(dir string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*-aggTrades-*.zip"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

func scanTicks(r io.Reader, fn func(Tick) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] < '0' || line[0] > '9' { // header
			continue
		}
		t, err := parseTick(line)
		if err != nil {
			return fmt.Errorf("%q: %w", line, err)
		}
		if err := fn(t); err != nil {
			return err
		}
	}
	return sc.Err()
}

// parseTick reads agg_trade_id,price,quantity,first_trade_id,last_trade_id,transact_time,is_buyer_maker.
func parseTick(line string) (Tick, error) {
	f := strings.Split(line, ",")
	if len(f) < 7 {
		return Tick{}, fmt.Errorf("want 7 fields, got %d", len(f))
	}
	id, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return Tick{}, err
	}
	price, err := strconv.ParseFloat(f[1], 64)
	if err != nil {
		return Tick{}, err
	}
	qty, err := strconv.ParseFloat(f[2], 64)
	if err != nil {
		return Tick{}, err
	}
	ts, err := strconv.ParseInt(f[5], 10, 64)
	if err != nil {
		return Tick{}, err
	}
	first, _ := strconv.ParseInt(f[3], 10, 64)
	last, _ := strconv.ParseInt(f[4], 10, 64)
	return Tick{ID: id, Time: epoch(ts), Price: price, Qty: qty, BuyerMaker: strings.EqualFold(f[6], "true"),
		FirstID: first, LastID: last}, nil
}

// epoch reads a millisecond or microsecond timestamp; Binance archives have used both.
func epoch(v int64) time.Time {
	if v > 1e14 {
		return time.UnixMicro(v).UTC()
	}
	return time.UnixMilli(v).UTC()
}
