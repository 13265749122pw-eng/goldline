// goldline: a small trend-following backtester for gold (Binance XAUUSDT).
//
//	go run . backtest -interval 1d
//	go run . backtest -interval 4h -leverage 2 -short=false
//	go run . download
package main

import (
	"encoding/csv"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"goldline/backtest"
	"goldline/data"
	"goldline/strategy"
)

const usage = `goldline — 黄金趋势策略回测

用法:
  go run . backtest [参数]   用本地 1 分钟数据回测海龟策略（任意周期）
  go run . download [参数]   从币安下载最新的 1 分钟 K 线，合并进 testdata
  go run . ticks [参数]      从币安数据归档下载逐笔成交 (aggTrades)
  go run . live [参数]       接收币安实时逐笔成交，可录制到本地
  go run . swing [参数]      多品种摆动突破策略，实时交易币安 U 本位合约 (默认模拟，-live 才真实下单)
  go run . hltrack [参数]    只读分析 Hyperliquid 某地址的下单习惯 (-watch 实时跟踪)
  go run . pullback [参数]   结构回抽: 5 分钟定结构、1 分钟等回抽出信号，只打印不下单 (-replay 用本地数据回放)
  go run . scalp [参数]      RSI 剥头皮 (mql5/grid1.mq5): 默认模拟，-live 真实下单，-replay 用本地数据回测

用 -h 查看每个命令的参数，例如: go run . backtest -h
`

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	openLogFile()
	var err error
	switch os.Args[1] {
	case "backtest":
		err = runBacktest(os.Args[2:])
	case "download":
		err = runDownload(os.Args[2:])
	case "ticks":
		err = runTicks(os.Args[2:])
	case "live":
		err = runLive(os.Args[2:])
	case "swing":
		err = runSwing(os.Args[2:])
	case "hltrack":
		err = runHLTrack(os.Args[2:])
	case "pullback":
		err = runPullback(os.Args[2:])
	case "scalp":
		err = runScalp(os.Args[2:])
	default:
		fmt.Print(usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(tee(os.Stderr), "error:", err)
		os.Exit(1)
	}
}

func runBacktest(args []string) error {
	fs := flag.NewFlagSet("backtest", flag.ExitOnError)
	dir := fs.String("data", "testdata/XAUUSDT/1m", "1 分钟 K 线目录")
	interval := fs.String("interval", "1d", "交易周期: 1m 5m 15m 30m 1h 2h 4h 6h 8h 12h 1d")
	from := fs.String("from", "2026-01-01", "回测开始日期 (UTC)；之前的数据只用来预热指标")
	to := fs.String("to", "", "回测结束日期 (UTC，不含)；空表示到数据末尾")
	capital := fs.Float64("capital", 10000, "本金 (USDT)")
	fee := fs.Float64("fee", 0.0005, "每笔手续费率，币安合约 taker 为 0.0005")
	slip := fs.Float64("slippage", 0, "滑点，占价格的比例，例如 0.0001")
	tradesOut := fs.String("trades", "", "把每笔成交写到这个 CSV 文件")

	p := strategy.DefaultTurtleParams()
	fs.IntVar(&p.EntryWindow, "entry", p.EntryWindow, "入场通道: 突破前 N 根 K 线的高/低点")
	fs.IntVar(&p.ExitWindow, "exit", p.ExitWindow, "离场通道: 反向突破前 N 根 K 线的低/高点")
	fs.IntVar(&p.ATRWindow, "atr", p.ATRWindow, "N = ATR(窗口)")
	fs.Float64Var(&p.RiskPerN, "risk", p.RiskPerN, "每份仓位: 价格走 1N 盈亏权益的比例")
	fs.Float64Var(&p.AddN, "add", p.AddN, "每朝有利方向走 add × N 加一份")
	fs.Float64Var(&p.StopN, "stop", p.StopN, "止损在最新一份后方 stop × N")
	fs.IntVar(&p.MaxUnits, "units", p.MaxUnits, "最多几份")
	fs.Float64Var(&p.MaxLeverage, "leverage", p.MaxLeverage, "总持仓价值不超过 权益 × leverage")
	fs.BoolVar(&p.Long, "long", p.Long, "允许做多")
	fs.BoolVar(&p.Short, "short", p.Short, "允许做空")
	fs.BoolVar(&p.StopOnWick, "wick", p.StopOnWick, "用影线 (最高/最低价) 判断止损，默认用收盘价")
	fs.BoolVar(&p.SkipAfterWin, "skip-after-win", p.SkipAfterWin, "上一笔盈利时跳过下一次突破 (海龟系统 1)")
	fs.Parse(args)

	d, err := data.ParseInterval(*interval)
	if err != nil {
		return err
	}
	start, err := time.Parse("2006-01-02", *from)
	if err != nil {
		return fmt.Errorf("-from: %w", err)
	}
	var end time.Time
	if *to != "" {
		if end, err = time.Parse("2006-01-02", *to); err != nil {
			return fmt.Errorf("-to: %w", err)
		}
	}

	minutes, err := data.LoadDir(*dir, time.Time{}, end)

	if err != nil {
		return err
	}
	bars := data.Resample(minutes, d)

	turtle, err := strategy.NewTurtle(p)
	if err != nil {
		return err
	}
	res := backtest.Run(bars, turtle, backtest.Config{Capital: *capital, FeeRate: *fee, Slippage: *slip, Start: start})
	if len(res.Equity) == 0 {
		return fmt.Errorf("no bars after %s", *from)
	}

	printReport(res, *interval, *capital, p)
	if *tradesOut != "" {
		if err := writeFills(*tradesOut, res.Fills); err != nil {
			return err
		}
		fmt.Println("成交明细已写入", *tradesOut)
	}
	return nil
}

func printReport(r backtest.Result, interval string, capital float64, p strategy.TurtleParams) {
	first, last := r.Equity[0].Time, r.Equity[len(r.Equity)-1].Time
	fmt.Printf("海龟策略 %s  %s ~ %s  (%d 根 K 线)\n", interval, first.Format("2006-01-02"), last.Format("2006-01-02"), len(r.Equity))
	fmt.Printf("参数: 入场 %d / 离场 %d / ATR %d, 每份 %.2f%%/N, 加仓 %.2gN, 止损 %.2gN, 最多 %d 份, 杠杆上限 %.2gx, 做多 %v 做空 %v\n\n",
		p.EntryWindow, p.ExitWindow, p.ATRWindow, p.RiskPerN*100, p.AddN, p.StopN, p.MaxUnits, p.MaxLeverage, p.Long, p.Short)

	fmt.Printf("%-4s %-6s %-17s %-17s %4s %12s\n", "#", "方向", "开仓", "平仓", "成交", "净盈亏")
	wins := 0
	for i, rd := range r.Rounds {
		side := "多"
		if rd.Side == strategy.Sell {
			side = "空"
		}
		closeAt := "持仓中"
		if !rd.Close.IsZero() {
			closeAt = rd.Close.Format("2006-01-02 15:04")
		}
		if rd.NetProfit > 0 {
			wins++
		}
		fmt.Printf("%-4d %-6s %-17s %-17s %4d %+12.2f\n", i+1, side, rd.Open.Format("2006-01-02 15:04"), closeAt, rd.Fills, rd.NetProfit)
	}

	winRate := 0.0
	if len(r.Rounds) > 0 {
		winRate = float64(wins) / float64(len(r.Rounds))
	}
	fmt.Printf("\n净利润      %+.2f USDT (%+.2f%%)\n", r.NetProfit, r.NetProfit/capital*100)
	fmt.Printf("最大回撤    %.2f%%\n", r.MaxDrawdown*100)
	fmt.Printf("交易笔数    %d (胜率 %.0f%%), 成交 %d 次, 手续费 %.2f\n", len(r.Rounds), winRate*100, len(r.Fills), r.Fees)
	fmt.Printf("同期持有    %+.2f%%\n", r.BuyAndHold*100)
	if r.OpenQty != 0 {
		fmt.Printf("期末持仓    %+.4f (已按最后收盘价计入净利润)\n", r.OpenQty)
	}
}

func writeFills(path string, fills []backtest.Fill) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	w.Write([]string{"time", "side", "qty", "price", "fee", "reason"})
	for _, x := range fills {
		w.Write([]string{
			x.Time.Format(time.RFC3339), x.Side.String(),
			strconv.FormatFloat(x.Qty, 'f', 6, 64), strconv.FormatFloat(x.Price, 'f', 2, 64),
			strconv.FormatFloat(x.Fee, 'f', 4, 64), x.Reason,
		})
	}
	w.Flush()
	return w.Error()
}

func runDownload(args []string) error {
	fs := flag.NewFlagSet("download", flag.ExitOnError)
	symbol := fs.String("symbol", "XAUUSDT", "币安 U 本位合约交易对")
	dir := fs.String("dir", "", "保存目录，默认 testdata/<symbol>/1m")
	since := fs.String("since", "", "从这天开始下载 (UTC)，默认接着本地最后一根 K 线")
	fs.Parse(args)

	if *dir == "" {
		*dir = "testdata/" + *symbol + "/1m"
	}
	var start time.Time
	if *since != "" {
		t, err := time.Parse("2006-01-02", *since)
		if err != nil {
			return fmt.Errorf("-since: %w", err)
		}
		start = t
	} else if last := data.LastTime(*dir); !last.IsZero() {
		start = last.Add(time.Minute)
	} else {
		return fmt.Errorf("%s 里没有数据，请用 -since 指定开始日期", *dir)
	}

	fmt.Printf("下载 %s 1m K 线，从 %s 开始 → %s\n", *symbol, start.Format(time.RFC3339), *dir)
	n, err := data.Download(*symbol, *dir, start, func(format string, a ...any) {
		fmt.Printf("  "+format+"\n", a...)
	})
	if err != nil {
		return err
	}
	fmt.Printf("新增 %d 根 K 线\n", n)
	return nil
}

func runTicks(args []string) error {
	fs := flag.NewFlagSet("ticks", flag.ExitOnError)
	symbol := fs.String("symbol", "XAUUSDT", "币安 U 本位合约交易对")
	dir := fs.String("dir", "", "保存目录，默认 testdata/<symbol>/aggTrades")
	since := fs.String("since", "2026-01-01", "开始日期 (UTC)")
	until := fs.String("until", "", "结束日期 (UTC，不含)，默认今天；归档有一天延迟，昨天的文件可能还没发布")
	workers := fs.Int("workers", 3, "同时下载的文件数")
	stats := fs.Bool("stats", false, "不下载，只统计本地已有文件的逐笔数量和时间范围")
	fs.Parse(args)

	if *dir == "" {
		*dir = "testdata/" + *symbol + "/aggTrades"
	}
	if *stats {
		return tickStats(*dir)
	}

	start, err := time.Parse("2006-01-02", *since)
	if err != nil {
		return fmt.Errorf("-since: %w", err)
	}
	end := time.Now().UTC().Truncate(24 * time.Hour)
	if *until != "" {
		if end, err = time.Parse("2006-01-02", *until); err != nil {
			return fmt.Errorf("-until: %w", err)
		}
	}

	fmt.Printf("下载 %s aggTrades %s ~ %s → %s\n", *symbol, start.Format("2006-01-02"), end.Format("2006-01-02"), *dir)
	return data.DownloadTicks(*symbol, *dir, start, end, *workers, func(format string, a ...any) {
		fmt.Printf("  "+format+"\n", a...)
	})
}

func tickStats(dir string) error {
	files, err := data.TickFiles(dir)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("%s 里没有 aggTrades 文件", dir)
	}
	var total int64
	for _, f := range files {
		var n int64
		var first, last data.Tick
		err := data.ReadTicks(f, func(t data.Tick) error {
			if n == 0 {
				first = t
			}
			last = t
			n++
			return nil
		})
		if err != nil {
			return err
		}
		total += n
		fmt.Printf("%-40s %10d 笔  %s ~ %s\n", filepath.Base(f), n,
			first.Time.Format("2006-01-02 15:04:05"), last.Time.Format("2006-01-02 15:04:05"))
	}
	fmt.Printf("合计 %d 个文件, %d 笔\n", len(files), total)
	return nil
}
