package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"goldline/data"
	"goldline/stream"

	"github.com/gogf/gf/v2/frame/g"
)

// runLive prints (and optionally records) Binance's real-time aggregated trades.
func runLive(args []string) error {
	fs := flag.NewFlagSet("live", flag.ExitOnError)
	symbol := fs.String("symbol", "XAUUSDT", "币安 U 本位合约交易对")
	record := fs.String("record", "", "把逐笔写入这个目录 (每天一个 CSV，格式同官方归档)；重启时从最后一笔续传")
	quiet := fs.Bool("quiet", false, "不逐笔打印，每分钟打印一行汇总")
	duration := fs.Duration("for", 0, "运行多久后自动退出，例如 10m；0 表示一直运行 (Ctrl+C 退出)")
	fs.Parse(args)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if *duration > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, *duration)
		defer stop()
	}

	s := &stream.AggTrades{
		Symbol: strings.ToUpper(*symbol),
		Logf: func(format string, a ...any) {
			fmt.Fprintf(tee(os.Stderr), "%s [stream] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, a...))
		},
	}

	var rec *recorder
	if *record != "" {
		rec = &recorder{dir: *record, symbol: s.Symbol}
		defer rec.close()
		if last, err := lastRecordedID(*record); err != nil {
			return err
		} else if last > 0 {
			s.LastID = last
			fmt.Fprintf(tee(os.Stderr), "从已录制的最后一笔 %d 之后续传\n", last)
		}
	}

	var minute summary
	err := s.Run(ctx, func(t data.Tick) error {
		if rec != nil {
			if err := rec.write(t); err != nil {
				return err
			}
		}
		if !*quiet {
			g.Dump(t)
			return nil
		}
		if line, ok := minute.add(t); ok {
			fmt.Println(line)
		}
		return nil
	})
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

// summary prints one line per minute in -quiet mode.
type summary struct {
	start                  time.Time
	open, high, low, close float64
	buy, sell              float64
	n                      int
}

func (m *summary) add(t data.Tick) (string, bool) {
	b := t.Time.Truncate(time.Minute)
	var out string
	flushed := false
	if !m.start.IsZero() && !b.Equal(m.start) {
		out = fmt.Sprintf("%s  O %.2f H %.2f L %.2f C %.2f  %d 笔  主动买 %.3f  主动卖 %.3f",
			m.start.Local().Format("01-02 15:04"), m.open, m.high, m.low, m.close, m.n, m.buy, m.sell)
		flushed = true
	}
	if m.start.IsZero() || !b.Equal(m.start) {
		*m = summary{start: b, open: t.Price, high: t.Price, low: t.Price}
	}
	m.high = max(m.high, t.Price)
	m.low = min(m.low, t.Price)
	m.close = t.Price
	m.n++
	if t.BuyerMaker {
		m.sell += t.Qty
	} else {
		m.buy += t.Qty
	}
	return out, flushed
}

// recorder appends ticks to <dir>/<symbol>-aggTrades-<UTC date>.csv.
type recorder struct {
	dir, symbol string
	day         string
	f           *os.File
	w           *bufio.Writer
	lastFlush   time.Time
}

func (r *recorder) write(t data.Tick) error {
	day := t.Time.UTC().Format("2006-01-02")
	if day != r.day {
		r.close()
		if err := os.MkdirAll(r.dir, 0o755); err != nil {
			return err
		}
		path := filepath.Join(r.dir, fmt.Sprintf("%s-aggTrades-%s.csv", r.symbol, day))
		_, statErr := os.Stat(path)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		r.f, r.w, r.day = f, bufio.NewWriter(f), day
		if os.IsNotExist(statErr) {
			fmt.Fprintln(r.w, data.CSVHeader)
		}
	}
	fmt.Fprintln(r.w, t.CSV())
	if time.Since(r.lastFlush) > time.Second {
		r.lastFlush = time.Now()
		return r.w.Flush()
	}
	return nil
}

func (r *recorder) close() {
	if r.f != nil {
		r.w.Flush()
		r.f.Close()
		r.f = nil
	}
}

// lastRecordedID is the ID of the newest trade recorded in dir, or 0.
func lastRecordedID(dir string) (int64, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*-aggTrades-*.csv"))
	if err != nil || len(files) == 0 {
		return 0, err
	}
	var last int64
	for i := len(files) - 1; i >= 0 && last == 0; i-- { // newest non-empty file
		err := data.ReadTicks(files[i], func(t data.Tick) error {
			last = max(last, t.ID)
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	return last, nil
}
