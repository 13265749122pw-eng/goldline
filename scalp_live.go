package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"goldline/binance"
	"goldline/data"
	"goldline/scalp"
	"goldline/stream"
)

// The live side of the scalper, for every symbol of the config, each with its
// own signals, position and daily stop count. Without -live it simulates the
// fills against the trade prices and sends nothing. With -live, per entry:
//
//  1. a MARKET order of order_usdt / price;
//  2. from its average fill price, a reduce-only STOP_MARKET stop and a
//     reduce-only take profit (a LIMIT order, or TAKE_PROFIT_MARKET);
//  3. the positions are polled every 2 seconds (one request for all symbols):
//     once one is gone, the order that filled tells a stop from a take
//     profit, the other one is cancelled, and the result is read from the
//     account's trades;
//  4. after max_hold the position is closed by a reduce-only MARKET order.
//
// The stops and take profits stay on the exchange when the program stops; the
// state file lets the next start carry on with the positions.

const (
	codeUnknownOrder = -2011 // cancel: no longer open
	codeWouldTrigger = -2021 // the price is already past the trigger

	scalpSymbolsPerStream = 200 // symbols per WebSocket connection
	scalpMaxBackfill      = 50  // above this, gaps in the trade streams are not backfilled
)

type scalpPos struct {
	Side        int       `json:"side"`
	Qty         float64   `json:"qty"`
	Entry       float64   `json:"entry"`
	Stop        float64   `json:"stop"`
	Target      float64   `json:"target"`
	Opened      time.Time `json:"opened"`
	StopID      int64     `json:"stop_id,omitempty"`   // algo id of the STOP_MARKET
	TargetID    int64     `json:"target_id,omitempty"` // order id (limit) or algo id (market)
	TargetLimit bool      `json:"target_limit"`
}

// scalpState is the state file entry of a symbol.
type scalpState struct {
	Pos      *scalpPos `json:"position,omitempty"`
	Day      string    `json:"day"`
	SLToday  int       `json:"sl_today"`
	Halted   bool      `json:"halted"`
	LastExit time.Time `json:"last_exit"`
}

type scalpStateFile struct {
	Symbols map[string]scalpState `json:"symbols"`
	// the single-symbol format of the first version
	Symbol string `json:"symbol,omitempty"`
	scalpState
}

// scalpSym is one traded symbol.
type scalpSym struct {
	name    string
	info    binance.Symbol
	eng     *scalp.Engine
	ts, ss  *data.Series // trend and signal bars
	pos     *scalpPos
	price   float64   // last trade
	blocked string    // why no entry is made (a position that is not the program's)
	closeAt time.Time // time stop: no new close attempt before this
}

type scalpRun struct {
	cfg  scalp.Config
	live bool
	logf func(string, ...any)

	client         *binance.Client
	sigIv, trendIv time.Duration
	syms           map[string]*scalpSym
	names          []string // traded symbols, config order

	lastPoll, lastPosLog time.Time
	seq                  int // client id counter

	trades int
	net    float64 // live: realized PnL - commission (USDT); simulated: estimated
	wins   int
}

func (r *scalpRun) run(ctx context.Context) error {
	cfg := r.cfg
	var err error
	if r.sigIv, err = data.ParseInterval(cfg.Interval); err != nil {
		return err
	}
	if r.trendIv, err = data.ParseInterval(cfg.TrendInterval); err != nil {
		return err
	}
	if err := scalp.LoadEnvFile(cfg.Binance.EnvFile); err != nil && cfg.Binance.EnvFile != "" {
		return err
	}
	for _, name := range []string{cfg.Binance.APIKeyEnv, cfg.Binance.APISecretEnv} {
		if !scalp.EnvVarName.MatchString(name) { // never print it: it may be the key itself
			return errors.New("binance.api_key_env / api_secret_env 应填环境变量的名字 (如 BINANCE_API_KEY)，不是 key 本身")
		}
	}
	key, secret := os.Getenv(cfg.Binance.APIKeyEnv), os.Getenv(cfg.Binance.APISecretEnv)
	if r.live && (key == "" || secret == "") {
		return fmt.Errorf("实盘需要 API key: 在 %s 里写 %s=... 和 %s=...", cfg.Binance.EnvFile, cfg.Binance.APIKeyEnv, cfg.Binance.APISecretEnv)
	}
	r.client = binance.New(cfg.Binance.REST, key, secret)
	r.client.Logf = r.logf
	ws := cfg.Binance.WS
	if ws == "" {
		ws = stream.MarketWS
	}
	if scalpEnv(r.client.BaseURL) != scalpEnv(ws) {
		return fmt.Errorf("rest (%s) 和 ws (%s) 不是同一个币安环境", r.client.BaseURL, ws)
	}
	mode := "模拟 (不下单，加 -live 才真实下单)"
	if r.live {
		mode = "实盘下单"
	}
	r.logf("RSI 剥头皮 (grid1.mq5) %s | 币安%s REST %s | %s", mode, scalpEnv(ws), r.client.BaseURL, scalpParamsLine(cfg))

	if _, err := r.client.SyncTime(ctx); err != nil {
		return fmt.Errorf("server time: %w", err)
	}
	infos, err := r.client.ExchangeInfo(ctx)
	if err != nil {
		return fmt.Errorf("exchangeInfo: %w", err)
	}
	r.syms = map[string]*scalpSym{}
	for _, name := range cfg.Symbols {
		info, ok := infos[name]
		if !ok || info.Status != "TRADING" {
			r.logf("跳过 %s: 币安上没有这个合约，或者现在不能交易 (状态 %q)", name, info.Status)
			continue
		}
		eng, err := scalp.New(cfg.Params())
		if err != nil {
			return err
		}
		r.syms[name] = &scalpSym{name: name, info: info, eng: eng,
			ts: data.NewSeries(r.trendIv, 1000), ss: data.NewSeries(r.sigIv, 2000)}
		r.names = append(r.names, name)
	}
	if len(r.names) == 0 {
		return errors.New("没有可交易的品种")
	}

	if r.live {
		hedge, err := r.client.HedgeMode(ctx)
		if err != nil {
			return fmt.Errorf("持仓模式: %w", err)
		}
		if hedge {
			return errors.New("账户是双向持仓模式，本程序只支持单向持仓 (在币安合约设置里改成单向持仓)")
		}
		if cfg.Leverage > 0 {
			failed := 0
			for _, name := range r.names {
				if err := r.client.SetLeverage(ctx, name, cfg.Leverage); err != nil {
					r.logf("%s 设置杠杆 %dx 失败: %v", name, cfg.Leverage, err)
					failed++
				}
			}
			r.logf("杠杆已设为 %dx (%d 个品种，失败 %d 个)", cfg.Leverage, len(r.names), failed)
		}
	}

	// the streams start before the history is loaded, so that no trade falls
	// between the two; trades queue up in the channel meanwhile
	ticks := make(chan data.Tick, 1<<18)
	streamErr := make(chan error, 1)
	noBackfill := len(r.names) > scalpMaxBackfill
	for i := 0; i < len(r.names); i += scalpSymbolsPerStream {
		chunk := r.names[i:min(i+scalpSymbolsPerStream, len(r.names))]
		n := i/scalpSymbolsPerStream + 1
		s := &stream.AggTrades{Symbols: chunk, WSBase: cfg.Binance.WS, RestBase: cfg.Binance.REST, NoBackfill: noBackfill,
			Logf: func(f string, a ...any) { r.logf(fmt.Sprintf("[行情 %d] ", n)+f, a...) }}
		go func() {
			err := s.Run(ctx, func(tk data.Tick) error {
				select {
				case ticks <- tk:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			select {
			case streamErr <- err:
			default:
			}
		}()
	}

	if err := r.loadHistory(ctx); err != nil {
		return err
	}
	if r.live {
		if err := r.restore(ctx); err != nil {
			return err
		}
	}
	r.positionLog(time.Now())

	defer r.shutdown()
	second := time.NewTicker(time.Second)
	defer second.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-streamErr:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		case tk := <-ticks:
			s := r.syms[tk.Symbol]
			if s == nil {
				continue
			}
			s.price = tk.Price
			for _, k := range s.ts.Update(tk.Time, tk.Price, tk.Qty) {
				s.eng.TrendBar(k)
			}
			for _, k := range s.ss.Update(tk.Time, tk.Price, tk.Qty) {
				r.onBar(ctx, s, k)
			}
			if !r.live {
				r.simExits(s, tk.Time)
			}
		case now := <-second.C:
			// close the bars of intervals without trades, a little late so
			// that their last trades can still arrive
			for _, name := range r.names {
				s := r.syms[name]
				for _, k := range s.ts.Roll(now.Add(-3 * time.Second)) {
					s.eng.TrendBar(k)
				}
				for _, k := range s.ss.Roll(now.Add(-3 * time.Second)) {
					r.onBar(ctx, s, k)
				}
			}
			r.everySecond(ctx, now)
		}
	}
}

// loadHistory seeds every symbol from REST: the trend bars, then the signal
// bars (warm-up only). A symbol whose order value is below its minimum is
// dropped.
func (r *scalpRun) loadHistory(ctx context.Context) error {
	r.logf("加载 %d 个品种的历史 K 线 (%s × %d 根, %s × 500 根)...", len(r.names), r.cfg.Interval, r.cfg.History, r.cfg.TrendInterval)
	var keep []string
	for i, name := range r.names {
		s := r.syms[name]
		now := time.Now()
		tb, err := r.client.Klines(ctx, name, r.cfg.TrendInterval, 500)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			r.logf("跳过 %s: 历史 K 线: %v", name, err)
			delete(r.syms, name)
			continue
		}
		sb, err := r.client.Klines(ctx, name, r.cfg.Interval, r.cfg.History)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			r.logf("跳过 %s: 历史 K 线: %v", name, err)
			delete(r.syms, name)
			continue
		}
		s.ts.Seed(tb, now)
		s.ss.Seed(sb, now)
		for _, k := range s.ts.Closed() {
			s.eng.TrendBar(k)
		}
		for _, k := range s.ss.Closed() {
			s.eng.Bar(k, k.Time.Add(r.sigIv), false)
		}
		if cur, ok := s.ss.Current(); ok {
			s.price = cur.Close
		} else if n := len(s.ss.Closed()); n > 0 {
			s.price = s.ss.Closed()[n-1].Close
		}
		qs, _, err := s.info.Quantity(r.cfg.OrderUSDT, s.price)
		if err != nil {
			r.logf("跳过 %s: %v", name, err)
			delete(r.syms, name)
			continue
		}
		keep = append(keep, name)
		if len(r.names) <= 10 {
			r.logf("%s 现价 %g，每单 %.0f USDT = %s (数量步长 %s)", name, s.price, r.cfg.OrderUSDT, qs, s.info.StepSize)
		} else if (i+1)%20 == 0 {
			r.logf("  已加载 %d / %d", i+1, len(r.names))
		}
	}
	r.names = keep
	if len(keep) == 0 {
		return errors.New("没有可交易的品种")
	}
	r.logf("开始交易 %d 个品种: %s", len(keep), strings.Join(keep, ", "))
	return nil
}

func (r *scalpRun) onBar(ctx context.Context, s *scalpSym, k data.Kline) {
	sig := s.eng.Bar(k, k.Time.Add(r.sigIv), true)
	if r.cfg.BarLog {
		r.logf("%s", r.statusLine(s))
	}
	if sig == nil {
		return
	}
	last := s.eng.Last
	r.logf("[信号] %s %s: RSI %.1f → %.1f 回穿, 收盘 %g %s EMA%d %g",
		longShortOpen(sig.Side), s.name, last.PrevRSI, last.RSI, sig.Price,
		map[bool]string{true: "低于", false: "高于"}[sig.Side > 0], r.cfg.EMAPeriod, last.EMA)
	if s.blocked != "" {
		r.logf("%s 不开仓: %s", s.name, s.blocked)
		return
	}
	if n := r.openPositions(); r.cfg.MaxPositions > 0 && n >= r.cfg.MaxPositions {
		r.logf("%s 不开仓: 已有 %d 个持仓 (max_positions %d)", s.name, n, r.cfg.MaxPositions)
		return
	}
	r.enter(ctx, s, sig)
}

func (r *scalpRun) openPositions() int {
	n := 0
	for _, name := range r.names {
		if r.syms[name].pos != nil {
			n++
		}
	}
	return n
}

func (r *scalpRun) statusLine(s *scalpSym) string {
	st := s.eng.Last
	trend := map[int]string{1: "向上", -1: "向下", 0: "走平"}[st.Trend]
	state := "可以开仓"
	switch {
	case s.pos != nil:
		p := s.pos
		state = fmt.Sprintf("持%s %g @ %g (止损 %g 止盈 %g, 已持 %s)", longShort(p.Side), p.Qty, p.Entry, p.Stop, p.Target,
			time.Since(p.Opened).Round(time.Second))
	case s.blocked != "":
		state = s.blocked
	case st.Block != "":
		state = st.Block
	}
	return fmt.Sprintf("[%s 收盘] %s %g | RSI %.1f | EMA%d %.6g | %s趋势 %s | ATR %.3f%% | ADX %.1f +DI %.1f -DI %.1f | 今日止损 %d | %s",
		r.cfg.Interval, s.name, st.Close, st.RSI, r.cfg.EMAPeriod, st.EMA, r.cfg.TrendInterval, trend,
		st.ATRFrac*100, st.ADX, st.PDI, st.NDI, st.SLToday, state)
}

// levels are the stop and target of an entry at price, on the tick size.
func (r *scalpRun) levels(s *scalpSym, side int, price float64) (stop, target float64) {
	stop, target = s.eng.Levels(side, price)
	_, stop = s.info.Price(stop)
	_, target = s.info.Price(target)
	return
}

// enter opens the position of signal sig.
func (r *scalpRun) enter(ctx context.Context, s *scalpSym, sig *scalp.Signal) {
	price := s.price
	if price <= 0 {
		price = sig.Price
	}
	qtyStr, qty, err := s.info.Quantity(r.cfg.OrderUSDT, price)
	if err != nil {
		r.logf("%s 不开仓: %v", s.name, err)
		return
	}
	if !r.live {
		stop, target := r.levels(s, sig.Side, price)
		r.open(s, &scalpPos{Side: sig.Side, Qty: qty, Entry: price, Stop: stop, Target: target, Opened: time.Now(),
			TargetLimit: r.cfg.TPOrder == "limit"}, "[模拟] ")
		return
	}

	o, err := r.client.MarketOrder(ctx, s.name, scalpSide(sig.Side), qtyStr, false, r.cid("e"))
	if err != nil {
		r.logf("%s 开仓失败: %v", s.name, err)
		return
	}
	entry, filled := o.AvgPrice, o.ExecutedQty
	if entry <= 0 {
		entry = price
	}
	if filled <= 0 {
		filled = qty
	}
	stop, target := r.levels(s, sig.Side, entry)
	r.open(s, &scalpPos{Side: sig.Side, Qty: filled, Entry: entry, Stop: stop, Target: target, Opened: time.Now(),
		TargetLimit: r.cfg.TPOrder == "limit"}, "")
	r.protect(ctx, s)
}

func (r *scalpRun) open(s *scalpSym, p *scalpPos, tag string) {
	s.pos = p
	s.eng.Opened(scalp.Position{Side: p.Side, Entry: p.Entry, Qty: p.Qty, Stop: p.Stop, Target: p.Target, Opened: p.Opened})
	r.logf("%s[开仓] %s %s %g @ %g (约 %.0f USDT) | 止损 %g (亏约 %.2f) 止盈 %g (赚约 %.2f) | 最长持仓到 %s | 持仓 %d 个",
		tag, longShortOpen(p.Side), s.name, p.Qty, p.Entry, p.Qty*p.Entry,
		p.Stop, math.Abs(p.Stop-p.Entry)*p.Qty, p.Target, math.Abs(p.Target-p.Entry)*p.Qty,
		p.Opened.Add(r.cfg.MaxHold).Local().Format("15:04:05"), r.openPositions())
	r.save()
}

// protect places whichever of the stop and the take profit is missing. A stop
// the price is already past closes the position at once.
func (r *scalpRun) protect(ctx context.Context, s *scalpSym) {
	p := s.pos
	if p == nil {
		return
	}
	exit := scalpSide(-p.Side)
	qtyStr, _ := binance.FloorToStep(p.Qty, s.info.StepSize)
	if p.StopID == 0 {
		stopStr, _ := s.info.Price(p.Stop)
		a, err := r.client.StopMarket(ctx, s.name, exit, qtyStr, stopStr, true, r.cid("s"))
		switch {
		case binance.Code(err) == codeWouldTrigger:
			r.logf("%s 价格已越过止损 %s，立即市价平仓", s.name, stopStr)
			r.closeNow(ctx, s, scalp.ExitStop)
			return
		case err != nil:
			r.logf("%s 挂止损失败: %v —— 为安全起见立即市价平仓", s.name, err)
			r.closeNow(ctx, s, scalp.ExitOther)
			return
		}
		p.StopID = a.AlgoID
		r.logf("%s 止损单已挂: STOP_MARKET %s %s 触发价 %s (只减仓)", s.name, exit, qtyStr, stopStr)
	}
	if p.TargetID == 0 {
		tpStr, _ := s.info.Price(p.Target)
		if p.TargetLimit {
			o, err := r.client.LimitOrder(ctx, s.name, exit, qtyStr, tpStr, true, false, r.cid("t"))
			if err != nil {
				r.logf("%s 挂止盈失败: %v (止损单还在，下次检查时重试)", s.name, err)
			} else {
				p.TargetID = o.OrderID
				r.logf("%s 止盈单已挂: LIMIT %s %s @ %s (只减仓)", s.name, exit, qtyStr, tpStr)
			}
		} else {
			a, err := r.client.TakeProfitMarket(ctx, s.name, exit, qtyStr, tpStr, true, r.cid("t"))
			switch {
			case binance.Code(err) == codeWouldTrigger:
				r.logf("%s 价格已越过止盈 %s，立即市价平仓", s.name, tpStr)
				r.closeNow(ctx, s, scalp.ExitTarget)
				return
			case err != nil:
				r.logf("%s 挂止盈失败: %v (止损单还在，下次检查时重试)", s.name, err)
			default:
				p.TargetID = a.AlgoID
				r.logf("%s 止盈单已挂: TAKE_PROFIT_MARKET %s %s 触发价 %s (只减仓)", s.name, exit, qtyStr, tpStr)
			}
		}
	}
	r.save()
}

func (r *scalpRun) everySecond(ctx context.Context, now time.Time) {
	for _, name := range r.names {
		s := r.syms[name]
		if s.pos != nil && s.eng.Expired(now) && !now.Before(s.closeAt) {
			r.logf("%s 持仓已满 %s，平仓", s.name, r.cfg.MaxHold)
			if r.live {
				r.closeNow(ctx, s, scalp.ExitTimeout)
			} else {
				r.simClose(s, scalp.ExitTimeout, s.price, now)
			}
		}
	}
	if r.cfg.PositionLog > 0 && now.Sub(r.lastPosLog) >= r.cfg.PositionLog {
		r.positionLog(now)
	}
	if !r.live {
		return
	}
	every := 15 * time.Second
	if r.openPositions() > 0 {
		every = 2 * time.Second
	}
	if now.Sub(r.lastPoll) >= every {
		r.poll(ctx)
	}
}

// positionLog prints the open positions with their PnL at the last price.
func (r *scalpRun) positionLog(now time.Time) {
	r.lastPosLog = now
	var parts []string
	total := 0.0
	for _, name := range r.names {
		s := r.syms[name]
		if p := s.pos; p != nil {
			pnl := float64(p.Side) * (s.price - p.Entry) * p.Qty
			total += pnl
			parts = append(parts, fmt.Sprintf("%s %s %g @ %g 现价 %g 浮盈 %+.2f", name, longShort(p.Side), p.Qty, p.Entry, s.price, pnl))
		}
	}
	tag := ""
	if !r.live {
		tag = "[模拟] "
	}
	if len(parts) == 0 {
		r.logf("%s[持仓] 无 (%d 个品种) | 本次运行 %d 笔 净 %+.2f USDT", tag, len(r.names), r.trades, r.net)
		return
	}
	r.logf("%s[持仓] %d 个，浮盈合计 %+.2f | %s | 本次运行 %d 笔 净 %+.2f USDT", tag, len(parts), total,
		strings.Join(parts, " | "), r.trades, r.net)
}

// poll follows the positions on the exchange.
func (r *scalpRun) poll(ctx context.Context) {
	r.lastPoll = time.Now()
	ps, err := r.client.Positions(ctx)
	if err != nil {
		r.logf("查询持仓失败: %v", err)
		return
	}
	for _, name := range r.names {
		s := r.syms[name]
		amt := ps[name].Amount
		p := s.pos
		switch {
		case p == nil && amt != 0:
			if s.blocked == "" {
				s.blocked = fmt.Sprintf("账户里有 %s 仓位 %g，不是本程序开的，不开新仓", name, amt)
				r.logf("%s", s.blocked)
			}
		case p == nil:
			if s.blocked != "" {
				r.logf("%s 的外部仓位已没有，恢复开仓", name)
				s.blocked = ""
			}
		case amt == 0:
			r.resolve(ctx, s, 0)
		case (amt > 0) != (p.Side > 0):
			r.logf("警告: %s 持仓变成了 %g，与程序记录的%s单不符；不再管理，请手动处理", name, amt, longShort(p.Side))
			s.blocked = "持仓方向与程序记录不符"
			s.pos = nil
			s.eng.Closed(scalp.ExitOther, time.Now())
			r.save()
		case math.Abs(amt) < p.Qty-1e-12:
			r.logf("%s 止盈单部分成交: 持仓 %g → %g", name, p.Qty, math.Abs(amt))
			p.Qty = math.Abs(amt)
			r.save()
		}
		if s.pos != nil && (s.pos.StopID == 0 || s.pos.TargetID == 0) {
			r.protect(ctx, s)
		}
	}
}

// closeNow closes the position by a reduce-only market order and settles it.
func (r *scalpRun) closeNow(ctx context.Context, s *scalpSym, kind scalp.ExitKind) {
	p := s.pos
	if p == nil {
		return
	}
	ps, err := r.client.Positions(ctx)
	if err != nil {
		r.logf("%s 平仓前查询持仓失败: %v", s.name, err)
		s.closeAt = time.Now().Add(5 * time.Second)
		return
	}
	if amt := ps[s.name].Amount; amt != 0 {
		qtyStr, _ := binance.FloorToStep(math.Abs(amt), s.info.StepSize)
		if _, err := r.client.MarketOrder(ctx, s.name, scalpSide(-p.Side), qtyStr, true, r.cid("c")); err != nil {
			r.logf("%s 市价平仓失败: %v (5 秒后重试)", s.name, err)
			s.closeAt = time.Now().Add(5 * time.Second)
			return
		}
	}
	r.resolve(ctx, s, kind)
}

func algoDone(status string) bool {
	return status != "NEW" && status != "CANCELED" && status != "CANCELLED"
}

// resolve settles a position that is gone: why it closed (unless kind says
// it), cancelling the order left over, and the result from the trades.
func (r *scalpRun) resolve(ctx context.Context, s *scalpSym, kind scalp.ExitKind) {
	p := s.pos
	stopDone, targetDone := false, false
	if p.StopID != 0 {
		if a, err := r.client.GetAlgo(ctx, p.StopID); err == nil {
			stopDone = algoDone(a.Status)
		}
	}
	if p.TargetID != 0 {
		if p.TargetLimit {
			if o, err := r.client.GetOrder(ctx, s.name, p.TargetID); err == nil {
				targetDone = o.Status == "FILLED"
			}
		} else if a, err := r.client.GetAlgo(ctx, p.TargetID); err == nil {
			targetDone = algoDone(a.Status)
		}
	}
	if kind == 0 {
		switch {
		case stopDone:
			kind = scalp.ExitStop
		case targetDone:
			kind = scalp.ExitTarget
		default:
			kind = scalp.ExitOther
		}
	}
	// cancel what is left; -2011 means it is no longer open
	if p.StopID != 0 && !stopDone {
		if err := r.client.CancelAlgo(ctx, p.StopID); err != nil && binance.Code(err) != codeUnknownOrder {
			r.logf("%s 撤止损单失败: %v", s.name, err)
		}
	}
	if p.TargetID != 0 && !targetDone {
		var err error
		if p.TargetLimit {
			err = r.client.CancelOrder(ctx, s.name, p.TargetID)
		} else {
			err = r.client.CancelAlgo(ctx, p.TargetID)
		}
		if err != nil && binance.Code(err) != codeUnknownOrder {
			r.logf("%s 撤止盈单失败: %v", s.name, err)
		}
	}

	// the result: every trade of the symbol since the entry (entry commission included)
	var pnl, fee, exitQty, exitValue float64
	other := map[string]float64{}
	fills, err := r.client.UserTrades(ctx, s.name, p.Opened.Add(-10*time.Second))
	if err != nil {
		r.logf("%s 读取成交记录失败: %v", s.name, err)
	}
	for _, f := range fills {
		pnl += f.RealizedPnL
		if f.Asset == "USDT" || f.Asset == "" {
			fee += f.Commission
		} else {
			other[f.Asset] += f.Commission
		}
		if f.Side == scalpSide(-p.Side) {
			exitQty += f.Qty
			exitValue += f.Qty * f.Price
		}
	}
	exit := 0.0
	if exitQty > 0 {
		exit = exitValue / exitQty
	}
	extra := ""
	for a, v := range other {
		extra += fmt.Sprintf(" + %g %s", v, a)
	}
	net := pnl - fee
	r.trades++
	r.net += net
	if net > 0 {
		r.wins++
	}
	s.pos = nil
	s.closeAt = time.Time{}
	s.eng.Closed(kind, time.Now())
	r.logf("[平仓] %s %s: %s %g @ %g → %g | 已实现盈亏 %+.4f 手续费 %.4f%s 净 %+.4f USDT (按币安成交记录) | 持仓 %d 个 | 本次运行 %d 笔 净 %+.4f",
		s.name, kind, longShort(p.Side), p.Qty, p.Entry, exit, pnl, fee, extra, net, r.openPositions(), r.trades, r.net)
	r.save()
}

// simExits closes the simulated position when a trade reaches its stop or
// take profit.
func (r *scalpRun) simExits(s *scalpSym, at time.Time) {
	p := s.pos
	if p == nil {
		return
	}
	switch {
	case (p.Side > 0 && s.price <= p.Stop) || (p.Side < 0 && s.price >= p.Stop):
		r.simClose(s, scalp.ExitStop, p.Stop, at)
	case (p.Side > 0 && s.price >= p.Target) || (p.Side < 0 && s.price <= p.Target):
		r.simClose(s, scalp.ExitTarget, p.Target, at)
	}
}

func (r *scalpRun) simClose(s *scalpSym, kind scalp.ExitKind, price float64, at time.Time) {
	p := s.pos
	fee := r.cfg.Fees.Taker
	if kind == scalp.ExitTarget && p.TargetLimit {
		fee = r.cfg.Fees.Maker
	}
	gross := float64(p.Side) * (price - p.Entry) * p.Qty
	fees := p.Entry*p.Qty*r.cfg.Fees.Taker + price*p.Qty*fee
	net := gross - fees
	r.trades++
	r.net += net
	if net > 0 {
		r.wins++
	}
	s.pos = nil
	s.eng.Closed(kind, at)
	r.logf("[模拟] [平仓] %s %s: %s %g @ %g → %g | 盈亏 %+.4f 手续费 %.4f 净 %+.4f USDT (按配置费率估算) | 持仓 %d 个 | 本次运行 %d 笔 净 %+.4f",
		s.name, kind, longShort(p.Side), p.Qty, p.Entry, price, gross, fees, net, r.openPositions(), r.trades, r.net)
}

// restore picks up the state file and checks it against the account.
func (r *scalpRun) restore(ctx context.Context) error {
	var f scalpStateFile
	b, err := os.ReadFile(r.cfg.StateFile)
	switch {
	case os.IsNotExist(err):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(b, &f); err != nil {
			return fmt.Errorf("%s: %w", r.cfg.StateFile, err)
		}
		if f.Symbols == nil && f.Symbol != "" { // the single-symbol format
			f.Symbols = map[string]scalpState{f.Symbol: f.scalpState}
		}
	}
	for name := range f.Symbols {
		if r.syms[name] == nil && f.Symbols[name].Pos != nil {
			r.logf("警告: 状态文件里有 %s 的持仓，但它不在这次的品种里，不管理它 (它的止损止盈单还在币安上)", name)
		}
	}

	ps, err := r.client.Positions(ctx)
	if err != nil {
		return fmt.Errorf("positions: %w", err)
	}
	r.lastPoll = time.Now()
	for _, name := range r.names {
		s := r.syms[name]
		st := f.Symbols[name]
		e := s.eng
		if st.Day != "" && st.Day == e.Day {
			e.SLToday, e.Halted = st.SLToday, st.Halted
		}
		e.LastExit = st.LastExit
		amt := ps[name].Amount
		switch p := st.Pos; {
		case p != nil && amt != 0 && (amt > 0) == (p.Side > 0):
			p.Qty = math.Abs(amt)
			s.pos = p
			e.Opened(scalp.Position{Side: p.Side, Entry: p.Entry, Qty: p.Qty, Stop: p.Stop, Target: p.Target, Opened: p.Opened})
			r.logf("%s 接着管理上次的%s单 %g @ %g (开于 %s)", name, longShort(p.Side), p.Qty, p.Entry, p.Opened.Local().Format("01-02 15:04:05"))
			r.checkOrders(ctx, s)
			r.protect(ctx, s)
		case p != nil && amt == 0:
			s.pos = p
			e.Opened(scalp.Position{Side: p.Side, Entry: p.Entry, Qty: p.Qty, Stop: p.Stop, Target: p.Target, Opened: p.Opened})
			r.logf("%s 上次的%s单在程序停止期间已平仓，结算", name, longShort(p.Side))
			r.resolve(ctx, s, 0)
		case amt != 0:
			s.blocked = fmt.Sprintf("账户里有 %s 仓位 %g，不是本程序开的，不开新仓", name, amt)
			r.logf("%s", s.blocked)
		}
		if e.SLToday > 0 || e.Halted {
			r.logf("%s 今天 (%s) 已连续止损 %d 次%s", name, e.Day, e.SLToday, map[bool]string{true: "，今天停止开仓", false: ""}[e.Halted])
		}
	}
	r.save()
	return nil
}

// checkOrders forgets the stop / take profit of a resumed position that are
// no longer open, so that protect places them again.
func (r *scalpRun) checkOrders(ctx context.Context, s *scalpSym) {
	p := s.pos
	if p.StopID != 0 {
		if a, err := r.client.GetAlgo(ctx, p.StopID); err != nil || a.Status != "NEW" {
			r.logf("%s 止损单已不在 (状态 %q)，重新挂", s.name, a.Status)
			p.StopID = 0
		}
	}
	if p.TargetID != 0 {
		open := false
		if p.TargetLimit {
			o, err := r.client.GetOrder(ctx, s.name, p.TargetID)
			open = err == nil && (o.Status == "NEW" || o.Status == "PARTIALLY_FILLED")
		} else {
			a, err := r.client.GetAlgo(ctx, p.TargetID)
			open = err == nil && a.Status == "NEW"
		}
		if !open {
			r.logf("%s 止盈单已不在，重新挂", s.name)
			p.TargetID = 0
		}
	}
}

// save writes the state of every symbol (live only). Entries of symbols that
// are not traded this time are kept.
func (r *scalpRun) save() {
	if !r.live {
		return
	}
	f := scalpStateFile{Symbols: map[string]scalpState{}}
	if b, err := os.ReadFile(r.cfg.StateFile); err == nil {
		var old scalpStateFile
		if json.Unmarshal(b, &old) == nil {
			for k, v := range old.Symbols {
				f.Symbols[k] = v
			}
		}
	}
	for _, name := range r.names {
		s := r.syms[name]
		e := s.eng
		f.Symbols[name] = scalpState{Pos: s.pos, Day: e.Day, SLToday: e.SLToday, Halted: e.Halted, LastExit: e.LastExit}
	}
	b, _ := json.MarshalIndent(f, "", "  ")
	path := r.cfg.StateFile
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.logf("保存状态失败: %v", err)
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		r.logf("保存状态失败: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		r.logf("保存状态失败: %v", err)
	}
}

func (r *scalpRun) shutdown() {
	r.save()
	var open []string
	for _, name := range r.names {
		if p := r.syms[name].pos; p != nil {
			open = append(open, fmt.Sprintf("%s %s %g @ %g", name, longShort(p.Side), p.Qty, p.Entry))
		}
	}
	sort.Strings(open)
	if len(open) > 0 {
		if r.live {
			r.logf("退出: %d 个持仓的止损和止盈单留在币安上，下次启动会接着管理: %s", len(open), strings.Join(open, " | "))
		} else {
			r.logf("退出: 模拟持仓不再跟踪: %s", strings.Join(open, " | "))
		}
	}
	rate := 0.0
	if r.trades > 0 {
		rate = float64(r.wins) / float64(r.trades) * 100
	}
	r.logf("== 本次运行: %d 笔，净赚 %d 笔 (%.1f%%)，净 %+.4f USDT", r.trades, r.wins, rate, r.net)
}

// cid is a client order id: prefix, kind, time and a counter (orders of
// several symbols can be sent in the same millisecond).
func (r *scalpRun) cid(kind string) string {
	r.seq++
	return fmt.Sprintf("%s%s-%s%d", r.cfg.OrderPrefix, kind, strconv.FormatInt(time.Now().UnixMilli(), 36), r.seq%1000)
}

func scalpSide(side int) string {
	if side > 0 {
		return "BUY"
	}
	return "SELL"
}

func longShortOpen(side int) string {
	if side > 0 {
		return "做多"
	}
	return "做空"
}

func scalpEnv(host string) string {
	if strings.Contains(host, "binancefuture.com") || strings.Contains(host, "demo-") {
		return " demo/testnet"
	}
	return "主网"
}
