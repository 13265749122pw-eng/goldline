package main

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"goldline/data"
	"goldline/scalp"
)

// runScalp runs the M1 RSI scalper of mql5/grid1.mq5 (scalp package): replayed
// over the local 1-minute klines (-replay), simulated on live data (default),
// or trading on Binance (-live).
func runScalp(args []string) error {
	fs := flag.NewFlagSet("scalp", flag.ExitOnError)
	path := fs.String("config", "config/scalp.yaml", "配置文件")
	live := fs.Bool("live", false, "真实下单；不加时只模拟，不向币安发送任何订单")
	duration := fs.Duration("for", 0, "运行多久后自动退出，例如 2h；0 表示一直运行 (Ctrl+C 退出)")
	replay := fs.Bool("replay", false, "用本地 1 分钟 K 线回测，不连实时行情")
	dir := fs.String("data", "", "回测用的 1 分钟 K 线目录，默认 testdata/<symbol>/1m")
	from := fs.String("from", "", "回测: 从这天开始交易 (UTC)，之前的数据只用来预热；默认数据开头后 3 天")
	to := fs.String("to", "", "回测: 到这天为止 (UTC，不含)；默认数据末尾")
	quiet := fs.Bool("quiet", false, "回测: 不逐笔打印，只打印统计")
	tradesOut := fs.String("trades", "", "回测: 把每笔交易写到这个 CSV 文件")
	symbol := fs.String("symbol", "", "回测: 回测哪个品种 (一次一个)，默认配置里的第一个")
	fs.Parse(args)

	cfg, err := scalp.LoadConfig(*path)
	if err != nil {
		return err
	}
	if *replay {
		sym := strings.ToUpper(*symbol)
		if sym == "" {
			sym = cfg.Symbols[0]
		}
		if *dir == "" {
			*dir = "testdata/" + sym + "/1m"
		}
		cfg.Symbols = []string{sym}
		return scalpReplay(cfg, *dir, *from, *to, *quiet, *tradesOut)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if *duration > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, *duration)
		defer stop()
	}
	r := &scalpRun{cfg: cfg, live: *live, logf: logLine}
	err = r.run(ctx)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

func scalpParamsLine(cfg scalp.Config) string {
	tp := "限价挂单 (maker)"
	if cfg.TPOrder == "market" {
		tp = "TAKE_PROFIT_MARKET (taker)"
	}
	stop := fmt.Sprintf("价格的 %.2f%% (每单亏 %.2f USDT)", cfg.SLFrac*100, cfg.OrderUSDT*cfg.SLFrac)
	if cfg.ATRStop {
		stop = fmt.Sprintf("%.2f 倍 ATR", cfg.SLFrac)
	}
	target := fmt.Sprintf("止损 × %g", cfg.TPFrac)
	if cfg.TPPriceFrac > 0 {
		target = fmt.Sprintf("价格的 %.2f%% (每单赚 %.2f USDT)", cfg.TPPriceFrac*100, cfg.OrderUSDT*cfg.TPPriceFrac)
	}
	adx := "ADX 关"
	if cfg.ADXMax > 0 {
		mode := "任一超过就两边都不开"
		if cfg.ADXDirectional {
			mode = "只挡逆势一边"
		}
		adx = fmt.Sprintf("ADX(%d) ≥ %g 或 DI ≥ %g 时%s", cfg.ADXPeriod, cfg.ADXMax, cfg.DIMax, mode)
	}
	return fmt.Sprintf("%s 每单 %.0f USDT | %s RSI(%d) %g/%g 回穿, EMA%d | 趋势 %s EMA%d 斜率 %d 根 (开=%v) | 止损 %s, 止盈 %s (%s) | ATR %.3f%%~%.3f%% | %s | 每天最多连续止损 %d 次, 间隔 %s, 最长持仓 %s | 每天按 UTC%+d 的 0 点重新计止损次数",
		symbolList(cfg.Symbols), cfg.OrderUSDT, cfg.Interval, cfg.RSIPeriod, cfg.RSIBuyBelow, cfg.RSISellAbove, cfg.EMAPeriod,
		cfg.TrendInterval, cfg.TrendEMAPeriod, cfg.TrendSlopeBars, cfg.TrendFilter, stop, target, tp,
		cfg.ATRMinFrac*100, cfg.ATRMaxFrac*100, adx, cfg.MaxSLPerDay, cfg.MinGap, cfg.MaxHold,
		int(cfg.ServerOffset/time.Hour))
}

func scalpReplay(cfg scalp.Config, dir, fromS, toS string, quiet bool, tradesOut string) error {
	var from, to time.Time
	var err error
	if fromS != "" {
		if from, err = time.Parse("2006-01-02", fromS); err != nil {
			return fmt.Errorf("-from: %w", err)
		}
	}
	if toS != "" {
		if to, err = time.Parse("2006-01-02", toS); err != nil {
			return fmt.Errorf("-to: %w", err)
		}
	}
	load := time.Time{}
	if !from.IsZero() {
		load = from.Add(-10 * 24 * time.Hour) // warm-up
	}
	minutes, err := data.LoadDir(dir, load, to)
	if err != nil {
		return fmt.Errorf("%w (先用 go run . download -symbol %s 下载 1 分钟 K 线，或用 -data 指定目录)", err, cfg.Symbols[0])
	}
	if len(minutes) == 0 {
		return fmt.Errorf("%s 里没有数据", dir)
	}
	if from.IsZero() {
		from = minutes[0].Time.Add(3 * 24 * time.Hour)
	}
	sigIv, err := data.ParseInterval(cfg.Interval)
	if err != nil {
		return err
	}
	trendIv, err := data.ParseInterval(cfg.TrendInterval)
	if err != nil {
		return err
	}
	logLine("RSI 剥头皮回测 (grid1.mq5) %s", scalpParamsLine(cfg))
	c := cfg.Costs()
	tpFee := c.Taker
	if c.TPLimit {
		tpFee = c.Maker
	}
	logLine("数据 %s ~ %s，%s 起交易 (UTC) | 手续费: 开仓 %.3f%%, 止盈 %.3f%%, 止损/超时 %.3f%%, 滑点 %.3f%% | K 线回测: 同一分钟同时碰到止损和止盈算止损",
		minutes[0].Time.Format("2006-01-02 15:04"), minutes[len(minutes)-1].Time.Format("2006-01-02 15:04"),
		from.Format("2006-01-02"), c.Taker*100, tpFee*100, c.Taker*100, c.Slippage*100)

	trades, err := scalp.Backtest(minutes, sigIv, trendIv, cfg.Params(), c, cfg.OrderUSDT, from)
	if err != nil {
		return err
	}
	if !quiet {
		for _, t := range trades {
			logLine("[交易] %s %s → %s | %s @ %.2f → %.2f (止损 %.2f 止盈 %.2f) | %s | 盈亏 %+.2f 手续费 %.2f 净 %+.2f USDT",
				t.Opened.Format("01-02 15:04"), t.Closed.Format("01-02 15:04"), t.Closed.Sub(t.Opened),
				longShort(t.Side), t.Entry, t.Exit, t.Stop, t.Target, t.Kind, t.Gross, t.Fees, t.Net())
		}
	}
	printScalpStats(cfg, scalp.Summarize(trades))
	if tradesOut != "" {
		if err := writeScalpTrades(tradesOut, trades); err != nil {
			return err
		}
		logLine("逐笔交易已写到 %s", tradesOut)
	}
	return nil
}

func printScalpStats(cfg scalp.Config, s scalp.Stats) {
	if s.Trades == 0 {
		logLine("== 没有交易")
		return
	}
	logLine("== %d 笔: 止盈 %d, 止损 %d, 超时 %d | 净赚的笔数 %d (%.1f%%) | 平均每笔赚 %+.2f / 亏 %+.2f USDT | 盈亏比 (总赚/总亏) %.2f",
		s.Trades, s.ByKind[scalp.ExitTarget], s.ByKind[scalp.ExitStop], s.ByKind[scalp.ExitTimeout],
		s.Wins, float64(s.Wins)/float64(s.Trades)*100, s.AvgWin, s.AvgLoss, s.ProfitFactor)
	logLine("== 每单 %.0f USDT: 不算手续费 %+.2f, 手续费 %.2f, 净 %+.2f USDT (每笔 %+.3f%% 的下单金额) | 最大回撤 %.2f USDT",
		cfg.OrderUSDT, s.Gross, s.Fees, s.Net, s.Net/float64(s.Trades)/cfg.OrderUSDT*100, s.MaxDrawdown)
	for _, m := range s.Months {
		logLine("   %s  %3d 笔  净 %+9.2f USDT", m.Month, m.Trades, m.Net)
	}
}

func writeScalpTrades(path string, ts []scalp.Trade) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	w.Write([]string{"opened", "closed", "side", "entry", "exit", "stop", "target", "qty", "exit_kind", "gross", "fees", "net"})
	ff := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	for _, t := range ts {
		w.Write([]string{t.Opened.Format(time.RFC3339), t.Closed.Format(time.RFC3339), longShort(t.Side),
			ff(t.Entry), ff(t.Exit), ff(t.Stop), ff(t.Target), ff(t.Qty), t.Kind.String(), ff(t.Gross), ff(t.Fees), ff(t.Net())})
	}
	w.Flush()
	return w.Error()
}

// symbolList names the symbols, or counts them when there are many.
func symbolList(syms []string) string {
	if len(syms) <= 5 {
		return strings.Join(syms, ",")
	}
	return fmt.Sprintf("%s 等 %d 个品种", strings.Join(syms[:3], ","), len(syms))
}

func longShort(side int) string {
	if side > 0 {
		return "多"
	}
	return "空"
}
