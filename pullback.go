package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"goldline/binance"
	"goldline/data"
	"goldline/pullback"
	"goldline/stream"
)

// runPullback runs the 结构回抽 strategy (pullback package) on live Binance
// futures data, or replays it over the local 1-minute klines (-replay). It
// only prints: no order is ever sent.
func runPullback(args []string) error {
	fs := flag.NewFlagSet("pullback", flag.ExitOnError)
	symbol := fs.String("symbol", "XAUUSDT", "币安 U 本位合约交易对")
	structIv := fs.String("struct", "5m", "结构周期 (找摆动点)")
	entryIv := fs.String("entry", "1m", "入场周期 (看回抽和动能)")
	history := fs.Int("history", 1000, "启动时回放多少根结构周期 K 线 (实时模式，最多 1500)")
	duration := fs.Duration("for", 0, "实时模式运行多久后退出，例如 2h；0 表示一直运行 (Ctrl+C 退出)")
	replay := fs.Bool("replay", false, "用本地 1 分钟 K 线回放，不连实时行情")
	dir := fs.String("data", "", "回放用的 1 分钟 K 线目录，默认 testdata/<symbol>/1m (用 download 命令下载)")
	from := fs.String("from", "", "回放: 从这天开始出信号 (UTC)，之前的数据只用来预热；默认数据开头后 3 天")
	to := fs.String("to", "", "回放: 到这天为止 (UTC，不含)；默认数据末尾")
	quiet := fs.Bool("quiet", false, "回放: 只打印信号和结果，不打印每个摆动点和结构变化")

	p := pullback.DefaultParams()
	fs.IntVar(&p.ATRPeriod, "atr", p.ATRPeriod, "结构周期 ATR 的周期")
	fs.Float64Var(&p.ZZATR, "zz", p.ZZATR, "价格反向走多少倍 ATR 才确认摆动点 (越大点越少)")
	fs.Float64Var(&p.TolATR, "tol", p.TolATR, "\"更低 / 更高\" 至少差多少倍 ATR")
	fs.BoolVar(&p.Short, "short", p.Short, "下跌结构里逢高做空")
	fs.BoolVar(&p.Long, "long", p.Long, "上涨结构里逢低做多")
	fs.Float64Var(&p.ZoneFrac, "zone", p.ZoneFrac, "回抽到这段走势的多少比例以上才算高位 (0.5 = 一半)")
	fs.IntVar(&p.RSIPeriod, "rsi", p.RSIPeriod, "入场周期 RSI 的周期")
	fs.Float64Var(&p.RSIPeak, "peak", p.RSIPeak, "做空: 最近几根 RSI 到过它以上")
	fs.Float64Var(&p.RSITrough, "trough", p.RSITrough, "做多: 最近几根 RSI 到过它以下")
	fs.IntVar(&p.PeakLookback, "lookback", p.PeakLookback, "在最近几根 K 线里找 RSI 的高点 / 低点")
	fs.BoolVar(&p.RequireCandle, "candle", p.RequireCandle, "还要求这根收阴 (做空) / 收阳 (做多)")
	fs.Float64Var(&p.SLBufATR, "slbuf", p.SLBufATR, "参考止损在摆动点外多少倍 ATR")
	fs.BoolVar(&p.OnePerLeg, "one", p.OnePerLeg, "每段走势同一方向只出一次信号")
	fs.Parse(args)

	sym := strings.ToUpper(*symbol)
	sd, err := data.ParseInterval(*structIv)
	if err != nil {
		return err
	}
	ed, err := data.ParseInterval(*entryIv)
	if err != nil {
		return err
	}
	if ed > sd || sd%ed != 0 {
		return fmt.Errorf("结构周期 (%s) 必须是入场周期 (%s) 的整数倍", *structIv, *entryIv)
	}
	eng, err := pullback.New(p)
	if err != nil {
		return err
	}
	r := &pullbackRun{eng: eng, symbol: sym, structIv: sd, entryIv: ed, structName: *structIv, logf: logLine}
	logLine("结构回抽 (只出信号，不下单) %s 结构 %s / 入场 %s | zz %g ATR, tol %g, zone %g, RSI(%d) 峰 %g / 谷 %g / 回看 %d 根, 阴阳线 %v, 止损缓冲 %g ATR, 每段一次 %v",
		sym, *structIv, *entryIv, p.ZZATR, p.TolATR, p.ZoneFrac, p.RSIPeriod, p.RSIPeak, p.RSITrough, p.PeakLookback,
		p.RequireCandle, p.SLBufATR, p.OnePerLeg)

	if *replay {
		if *dir == "" {
			*dir = "testdata/" + sym + "/1m"
		}
		r.quiet = *quiet
		return r.replay(*dir, *from, *to)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if *duration > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, *duration)
		defer stop()
	}
	err = r.live(ctx, *history)
	r.summary()
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

type pullbackRun struct {
	eng                *pullback.Engine
	symbol, structName string
	structIv, entryIv  time.Duration
	quiet              bool
	logf               func(string, ...any)
}

// structBar feeds a closed structure bar; print the swings it confirmed.
func (r *pullbackRun) structBar(k data.Kline, print bool) {
	for _, s := range r.eng.StructBar(k, r.structIv) {
		if print && !r.quiet {
			kind := "低"
			if s.High {
				kind = "高"
			}
			r.logf("%s 摆动%s点确认: %g @ %s (确认于 %s 收盘)", r.structName, kind, s.Price,
				s.Time.Format("01-02 15:04"), s.Confirmed.Format("01-02 15:04"))
		}
	}
	if print && !r.quiet {
		r.status()
	}
}

// entryBar feeds a closed entry bar at price.
func (r *pullbackRun) entryBar(k data.Kline, price float64, trade bool) {
	u := r.eng.EntryBar(k, price, trade)
	if !trade {
		return
	}
	if u.TrendChanged && !r.quiet {
		r.logf("%s 结构变化: %s", r.structName, r.eng.TrendDesc)
	}
	for _, o := range u.Outcomes {
		what := fmt.Sprintf("打到止损 %g，-1R", round2(o.Signal.Stop))
		if o.Target {
			what = fmt.Sprintf("到达目标 %g，%+.2fR", round2(o.Signal.Target), o.R)
		}
		// times are bar closes, as in the signal line
		r.logf("[结果] %s 信号 (%s 收盘 @ %g) %s (%s 收盘)", sideText(o.Signal.Side),
			o.Signal.Time.Add(r.entryIv).Format("01-02 15:04"), o.Signal.Entry, what, o.At.Add(r.entryIv).Format("01-02 15:04"))
	}
	if s := u.Signal; s != nil {
		r.logf("[信号] %s %s @ %g (%s 收盘) | 区间 %g ~ %g | RSI %.1f | 参考止损 %g 目标 %g (盈亏比 %.2f) | %s",
			sideText(s.Side), r.symbol, s.Entry, s.Time.Add(r.entryIv).Format("01-02 15:04"), round2(s.ZoneLow), round2(s.ZoneHigh),
			s.RSI, round2(s.Stop), round2(s.Target), s.RR(), s.Structure)
	}
}

// status prints the structure and the pullback zone (at each structure close).
func (r *pullbackRun) status() {
	e := r.eng
	zone := "没有回抽区间"
	switch e.ZoneSide {
	case -1:
		zone = fmt.Sprintf("逢高做空区间 %g ~ %g", round2(e.ZoneLow), round2(e.ZoneHigh))
	case 1:
		zone = fmt.Sprintf("逢低做多区间 %g ~ %g", round2(e.ZoneLow), round2(e.ZoneHigh))
	}
	r.logf("[状态] %s | %s | ATR(%s) %.2f | RSI %.1f", e.TrendDesc, zone, r.structName, e.ATR, e.RSI)
}

func (r *pullbackRun) summary() {
	e := r.eng
	closed := e.Wins + e.Losses
	if e.Signals == 0 {
		r.logf("== 结构回抽: 没有信号")
		return
	}
	rate, avg := 0.0, 0.0
	if closed > 0 {
		rate, avg = float64(e.Wins)/float64(closed)*100, e.SumR/float64(closed)
	}
	r.logf("== 结构回抽统计: 信号 %d 个，到目标 %d、打止损 %d、未结束 %d；胜率 %.1f%%，平均 %+.2fR / 笔 (没算点差和手续费)",
		e.Signals, e.Wins, e.Losses, e.Open(), rate, avg)
}

// live seeds both intervals from REST and follows the trades.
func (r *pullbackRun) live(ctx context.Context, history int) error {
	client := binance.New(stream.RestURL, "", "")
	history = min(max(history, 50), 1500)
	sb, err := client.Klines(ctx, r.symbol, r.structName, history)
	if err != nil {
		return fmt.Errorf("klines: %w", err)
	}
	eb, err := client.Klines(ctx, r.symbol, intervalName(r.entryIv), 500)
	if err != nil {
		return fmt.Errorf("klines: %w", err)
	}
	now := time.Now()
	ss, es := data.NewSeries(r.structIv, 0), data.NewSeries(r.entryIv, 0)
	ss.Seed(sb, now)
	es.Seed(eb, now)
	for _, k := range ss.Closed() {
		r.structBar(k, false)
	}
	for _, k := range es.Closed() { // warms up the RSI; the structure is classified at each close
		r.entryBar(k, k.Close, false)
	}
	r.printSwings()
	r.status()

	s := &stream.AggTrades{
		Symbol:     r.symbol,
		NoBackfill: true,
		Logf: func(format string, a ...any) {
			r.logf("[行情] %s", fmt.Sprintf(format, a...))
		},
	}
	return s.Run(ctx, func(t data.Tick) error {
		for _, k := range ss.Update(t.Time, t.Price, t.Qty) {
			r.structBar(k, true)
		}
		for _, k := range es.Update(t.Time, t.Price, t.Qty) {
			r.entryBar(k, t.Price, true)
		}
		return nil
	})
}

func (r *pullbackRun) printSwings() {
	e := r.eng
	var parts []string
	hs, ls := e.Highs, e.Lows
	if len(hs) > 4 {
		hs = hs[len(hs)-4:]
	}
	if len(ls) > 4 {
		ls = ls[len(ls)-4:]
	}
	for _, s := range hs {
		parts = append(parts, fmt.Sprintf("H %g (%s)", s.Price, s.Time.Format("01-02 15:04")))
	}
	for _, s := range ls {
		parts = append(parts, fmt.Sprintf("L %g (%s)", s.Price, s.Time.Format("01-02 15:04")))
	}
	r.logf("最近的摆动点 (%s, UTC): %s", r.structName, strings.Join(parts, " | "))
}

// replay runs over the local 1-minute klines.
func (r *pullbackRun) replay(dir, fromS, toS string) error {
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
		return fmt.Errorf("%w (先用 go run . download -symbol %s 下载 1 分钟 K 线，或用 -data 指定目录)", err, r.symbol)
	}
	if len(minutes) == 0 {
		return fmt.Errorf("%s 里没有数据", dir)
	}
	if from.IsZero() {
		from = minutes[0].Time.Add(3 * 24 * time.Hour)
	}
	entry := minutes
	if r.entryIv != time.Minute {
		entry = data.Resample(minutes, r.entryIv)
	}
	structs := data.Resample(minutes, r.structIv)
	byClose := map[time.Time]data.Kline{}
	for _, k := range structs {
		byClose[k.Time.Add(r.structIv)] = k
	}
	r.logf("回放 %s ~ %s，%s 之后出信号 (时间都是 UTC)", entry[0].Time.Format("2006-01-02 15:04"),
		entry[len(entry)-1].Time.Format("2006-01-02 15:04"), from.Format("2006-01-02"))
	for _, k := range entry {
		end := k.Time.Add(r.entryIv)
		trade := !k.Time.Before(from)
		if sk, ok := byClose[end]; ok { // the structure bar closing now first
			r.structBar(sk, trade)
		}
		r.entryBar(k, k.Close, trade)
	}
	r.summary()
	return nil
}

func sideText(side int) string {
	if side < 0 {
		return "逢高做空"
	}
	return "逢低做多"
}

func round2(v float64) float64 { return float64(int64(v*100+0.5*sign(v))) / 100 }

func sign(v float64) float64 {
	if v < 0 {
		return -1
	}
	return 1
}

// intervalName is Binance's name of d ("1m", "5m", "1h", ...).
func intervalName(d time.Duration) string {
	switch {
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	default:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
}
