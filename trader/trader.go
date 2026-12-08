// Package trader runs the swing breakout strategy on Binance USDⓈ-M futures for
// several symbols. K-lines are loaded from REST at start and then built from
// the live aggregated trades.
//
// Live, it trades the way the MetaTrader EA does, with orders resting on the
// exchange: a STOP_MARKET entry at each armed swing level, moved or cancelled
// as the levels change; once one fills, a reduce-only STOP_MARKET stop that is
// moved up as the trailing stop moves, and a reduce-only TAKE_PROFIT_MARKET
// when a take profit is configured (see orders.go). Without Live it
// simulates the same orders against the trade prices and sends nothing.
package trader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"goldline/binance"
	"goldline/data"
	"goldline/strategy"
	"goldline/stream"
)

const (
	symbolsPerStream   = 200 // symbols per WebSocket connection
	maxBackfillSymbols = 50  // above this, gaps in the trade streams are not backfilled
)

// Trader trades the symbols of Cfg.
type Trader struct {
	Cfg  Config
	Live bool
	Logf func(format string, args ...any)

	client *binance.Client

	foreignAlgo int // open conditional orders that are not the program's

	positions   map[string]binance.Position // the account's positions at the last poll
	positionLog time.Time                   // last time the positions were printed
	markets     map[string]*market
	dirty       bool // the state file needs saving

	started  bool      // start-up is done: orders may be placed
	lastPoll time.Time // last position sync (live)
	pollSoon bool      // a price crossed an order's trigger: sync positions now
	resting  bool      // inside the rest window

	barsClosed int // bars closed so far, all symbols (for the summary)

	// meanrev portfolio limits
	btcBlock strategy.Side // entries of this side are paused while BTC moves against them; 0: none
	lossDay  string        // UTC day of losses
	losses   int           // losing exits on lossDay
}

type market struct {
	symbol string
	info   binance.Symbol
	bars   *data.Series // trading interval
	trend  *data.Series // EMA interval
	swing  *strategy.Swing

	price    float64
	blocked  string    // why the symbol is not traded, empty when it is
	excluded string    // meanrev: why the symbol is never traded (e.g. a coarse price step)
	retryAt  time.Time // no order before this after a failed one

	// live: the program's orders on the exchange
	entry  [2]*order // STOP_MARKET entries, by sideIndex
	stop   *order    // reduce-only STOP_MARKET protecting the position
	tp     *order    // reduce-only TAKE_PROFIT_MARKET, when take_profit is set
	stopAt time.Time // last time the stop order was placed
	noSlot bool      // entries wanted but no room under max_algo_orders

	// last position update from the user data stream: its transaction time,
	// and when it was applied
	pushedTime, pushedAt time.Time
}

// order is a conditional order the program has on the exchange.
type order struct {
	ID      int64
	Trigger float64
	Qty     float64
	Pivot   time.Time // swing point of an entry
	Stop    float64   // stop of the position an entry opens, 0: stop_loss
	Target  float64   // take profit of the position an entry opens (meanrev), 0: take_profit
	Placed  time.Time
	// Limit marks a regular LIMIT order (meanrev entries and take profits):
	// Trigger is its price and ID its orderId; otherwise an algo order
	Limit bool
}

func sideIndex(s strategy.Side) int {
	if s == strategy.Sell {
		return 1
	}
	return 0
}

var bothSides = [2]strategy.Side{strategy.Buy, strategy.Sell}

// savedSymbol is what the state file keeps per symbol (live mode only).
type savedSymbol struct {
	Position *strategy.SwingPosition `json:"position,omitempty"`
	UsedHigh time.Time               `json:"used_high"`
	UsedLow  time.Time               `json:"used_low"`
}

var envVarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (t *Trader) logf(format string, args ...any) {
	if t.Logf != nil {
		t.Logf(format, args...)
	}
}

// Run trades until ctx is done.
func (t *Trader) Run(ctx context.Context) error {
	cfg := t.Cfg
	if err := loadEnvFile(cfg.Binance.EnvFile); err != nil && cfg.Binance.EnvFile != "" {
		return err
	}
	for _, name := range []string{cfg.Binance.APIKeyEnv, cfg.Binance.APISecretEnv} {
		if !envVarName.MatchString(name) { // never print it: it may be the key itself
			return errors.New("binance.api_key_env / api_secret_env 应填环境变量的名字 (如 BINANCE_API_KEY)，不是 key 本身；key 和 secret 请写在 env_file (.env.local) 里")
		}
	}
	key, secret := os.Getenv(cfg.Binance.APIKeyEnv), os.Getenv(cfg.Binance.APISecretEnv)
	if t.Live && (key == "" || secret == "") {
		return fmt.Errorf("实盘需要 API key: 在 %s 里写 %s=... 和 %s=...，或设置同名环境变量",
			cfg.Binance.EnvFile, cfg.Binance.APIKeyEnv, cfg.Binance.APISecretEnv)
	}
	t.client = binance.New(cfg.Binance.REST, key, secret)
	t.client.Logf = t.logf
	ws := cfg.Binance.WS
	if ws == "" {
		ws = stream.MarketWS
	}
	t.logf("币安环境: %s  REST %s  WS %s", envName(t.client.BaseURL), t.client.BaseURL, ws)
	if envName(t.client.BaseURL) != envName(ws) {
		return fmt.Errorf("rest (%s) 和 ws (%s) 不是同一个币安环境", t.client.BaseURL, ws)
	}

	if off, err := t.client.SyncTime(ctx); err != nil {
		return fmt.Errorf("server time: %w", err)
	} else if off.Abs() > time.Second {
		t.logf("本机时钟与币安相差 %s，签名请求已自动校正", off.Round(time.Millisecond))
	}
	if err := t.setupMarkets(ctx); err != nil {
		return err
	}
	if t.Live {
		if err := t.setupAccount(ctx); err != nil {
			return err
		}
		// like the EA's OnDeinit: pending entries go, stops stay
		defer func() {
			c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			t.cancelAllEntries(c)
		}()
	} else {
		t.logf("模拟模式: 不会向币安下单 (加 -live 才会真实下单)")
	}

	// the streams start before the history is loaded, so no trade falls
	// between the two; trades queue up in the channel meanwhile
	ticks := make(chan data.Tick, 1<<18)
	streamErr := make(chan error, 1)
	symbols := t.Cfg.Symbols
	noBackfill := len(symbols) > maxBackfillSymbols
	if noBackfill {
		t.logf("品种较多 (%d 个)，断线重连时不用 REST 补回断线期间的逐笔 (避免超出币安频率限制)", len(symbols))
	}
	for i := 0; i < len(symbols); i += symbolsPerStream {
		chunk := symbols[i:min(i+symbolsPerStream, len(symbols))]
		n := i/symbolsPerStream + 1
		s := &stream.AggTrades{Symbols: chunk, WSBase: cfg.Binance.WS, RestBase: cfg.Binance.REST, NoBackfill: noBackfill,
			Logf: func(f string, a ...any) { t.logf(fmt.Sprintf("[stream %d] ", n)+f, a...) }}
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

	if err := t.loadHistory(ctx); err != nil {
		if ctx.Err() != nil {
			return nil // stopped during start-up
		}
		return err
	}
	t.resting = t.Cfg.resting(time.Now())
	t.started = true
	if t.Live {
		if err := t.syncPositions(ctx, true); err != nil {
			return fmt.Errorf("positions: %w", err)
		}
		for _, sym := range t.Cfg.Symbols {
			t.syncEntries(ctx, t.markets[sym])
		}
		for _, sym := range t.Cfg.Symbols {
			if m := t.markets[sym]; t.Cfg.BarLog == "all" || m.swing.Pos != nil || m.blocked != "" {
				t.logf("%s", t.status(m))
			}
		}
		if t.Cfg.BarLog == "summary" {
			t.logf("%s", t.summary())
		}
	}

	// fills are pushed by the user data stream; the position polling stays
	// as a safety net
	userEvents := make(chan binance.UserEvent, 1024)
	if t.Live {
		us := &binance.UserStream{Client: t.client, WSBase: cfg.userWS(), Logf: t.logf}
		go us.Run(ctx, func(ev binance.UserEvent) {
			select {
			case userEvents <- ev:
			case <-ctx.Done():
			}
		})
	}

	second := time.NewTicker(time.Second)
	defer second.Stop()
	orders := time.NewTicker(15 * time.Second)
	defer orders.Stop()
	defer t.save()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-streamErr:
			if ctx.Err() != nil {
				return nil
			}
			return err
		case tk := <-ticks:
			t.onTick(ctx, tk)
			if t.Live && t.pollSoon && time.Since(t.lastPoll) > 500*time.Millisecond {
				t.poll(ctx)
			}
		case ev := <-userEvents:
			t.onUserEvent(ctx, ev)
		case now := <-second.C:
			t.everySecond(ctx, now)
		case <-orders.C:
			if t.Live {
				if err := t.syncOrders(ctx); err != nil {
					t.logf("检查挂单失败: %v", err)
				}
			}
		}
	}
}

func (t *Trader) everySecond(ctx context.Context, now time.Time) {
	// close the bars of intervals without trades, a little after their end
	// so that their last trades can still arrive
	for _, sym := range t.Cfg.Symbols {
		m := t.markets[sym]
		m.trend.Roll(now.Add(-3 * time.Second))
		if len(m.bars.Roll(now.Add(-3*time.Second))) > 0 {
			t.onBar(ctx, m)
		}
	}
	if t.Live {
		if r := t.Cfg.resting(now); r != t.resting { // entering or leaving the rest window
			t.resting = r
			if r {
				t.logf("进入休市时段，撤掉所有入场挂单")
			}
			for _, sym := range t.Cfg.Symbols {
				t.syncEntries(ctx, t.markets[sym])
			}
		}
		if t.pollSoon || now.Sub(t.lastPoll) >= 2*time.Second {
			t.poll(ctx)
		}
		for _, m := range t.markets { // a stop or take profit that could not be placed
			if m.swing.Pos != nil && m.swing.ExitNow != "" && now.After(m.retryAt) {
				t.marketClose(ctx, m, m.swing.ExitNow)
				continue
			}
			if m.swing.Pos != nil && m.stop == nil && now.After(m.retryAt) {
				t.placeStop(ctx, m)
			}
			if p := m.swing.Pos; p != nil && p.Target > 0 && m.tp == nil && now.After(m.retryAt) {
				t.placeTP(ctx, m)
			}
		}
	}
	if t.Cfg.PositionLog > 0 && t.started && now.Sub(t.positionLog) >= t.Cfg.PositionLog {
		t.positionLog = now
		if s := t.positionLine(); s != "" {
			t.logf("%s", s)
		}
	}
	if t.dirty {
		t.save()
	}
}

// positionLine is one line with the account's positions and their unrealized
// PnL: live from the last position poll (Binance's figures, at the mark
// price, every position of the account), in the dry run the simulated
// positions at the last trade price. Empty when there is none.
func (t *Trader) positionLine() string {
	type row struct {
		sym, side string
		pnl       float64
		foreign   bool
	}
	var rows []row
	if t.Live {
		for sym, p := range t.positions {
			side := strategy.Buy
			if p.Amount < 0 {
				side = strategy.Sell
			}
			m := t.markets[sym]
			rows = append(rows, row{sym, sideName(side), p.UnrealizedPnL, m == nil || m.swing.Pos == nil})
		}
	} else {
		for sym, m := range t.markets {
			if p := m.swing.Pos; p != nil && m.price > 0 {
				rows = append(rows, row{sym, sideName(p.Side), (m.price - p.Entry) * p.Qty * float64(p.Side), false})
			}
		}
	}
	if len(rows) == 0 {
		return ""
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].pnl > rows[j].pnl })
	total := 0.0
	parts := make([]string, len(rows))
	for i, r := range rows {
		total += r.pnl
		parts[i] = fmt.Sprintf("%s %s %+.2f", r.sym, r.side, r.pnl)
		if r.foreign {
			parts[i] += " (程序未管理)"
		}
	}
	what := "持仓"
	if !t.Live {
		what = "[模拟] 持仓"
	}
	return fmt.Sprintf("%s %d 个，浮动盈亏合计 %+.2f USDT | %s", what, len(rows), total, strings.Join(parts, " | "))
}

func (t *Trader) poll(ctx context.Context) {
	if err := t.syncPositions(ctx, false); err != nil {
		t.logf("检查持仓失败: %v", err)
	}
}

func (t *Trader) setupMarkets(ctx context.Context) error {
	infos, err := t.client.ExchangeInfo(ctx)
	if err != nil {
		return fmt.Errorf("exchange info: %w", err)
	}
	if t.Cfg.AllSymbols {
		skip := map[string]bool{}
		for _, s := range t.Cfg.ExcludeSymbols {
			skip[s] = true
		}
		var all []string
		for sym, info := range infos {
			if info.Status == "TRADING" && strings.HasSuffix(info.ContractType, "PERPETUAL") &&
				info.QuoteAsset == "USDT" && !skip[sym] {
				all = append(all, sym)
			}
		}
		sort.Strings(all)
		t.Cfg.Symbols = all
		t.logf("监控全部 USDT 永续合约: %d 个 (排除 %d 个)", len(all), len(skip))
	}
	main, trend := t.Cfg.intervals()
	t.markets = map[string]*market{}
	for _, sym := range t.Cfg.Symbols {
		info, ok := infos[sym]
		switch {
		case !ok:
			return fmt.Errorf("%s: 币安 U 本位合约里没有这个交易对", sym)
		case info.Status != "TRADING":
			return fmt.Errorf("%s: 状态是 %s，不可交易", sym, info.Status)
		// gold and other traditional assets are TRADIFI_PERPETUAL
		case !strings.HasSuffix(info.ContractType, "PERPETUAL") || info.QuoteAsset != "USDT":
			return fmt.Errorf("%s: 不是 USDT 永续合约 (%s %s)", sym, info.ContractType, info.QuoteAsset)
		}
		sw, err := strategy.NewSwing(t.Cfg.Params())
		if err != nil {
			return err
		}
		t.markets[sym] = &market{
			symbol: sym, info: info, swing: sw,
			bars:  data.NewSeries(main, t.Cfg.History),
			trend: data.NewSeries(trend, t.Cfg.History),
		}
	}
	return nil
}

func (t *Trader) loadHistory(ctx context.Context) error {
	// fetch concurrently, then apply in config order
	type result struct {
		bars, trend []data.Kline
		err         error
	}
	results := make([]result, len(t.Cfg.Symbols))
	sem := make(chan struct{}, 20) // the client keeps the request weight within the limit
	var wg sync.WaitGroup
	for i, sym := range t.Cfg.Symbols {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r := &results[i]
			if r.bars, r.err = t.client.Klines(ctx, sym, t.Cfg.Interval, t.Cfg.History); r.err != nil {
				r.err = fmt.Errorf("%s klines: %w", sym, r.err)
				return
			}
			if r.trend, r.err = t.client.Klines(ctx, sym, t.Cfg.EMA.Interval, t.Cfg.History); r.err != nil {
				r.err = fmt.Errorf("%s klines: %w", sym, r.err)
			}
		}()
	}
	started := time.Now()
	if len(t.Cfg.Symbols) > 50 {
		t.logf("拉取 %d 个品种的历史 K 线…", len(t.Cfg.Symbols))
	}
	wg.Wait()
	if len(t.Cfg.Symbols) > 50 {
		t.logf("历史 K 线拉取完成，用时 %s", time.Since(started).Round(time.Second))
	}

	now := time.Now()
	for i, sym := range t.Cfg.Symbols {
		r := results[i]
		if r.err != nil {
			return r.err
		}
		m := t.markets[sym]
		m.bars.Seed(r.bars, now)
		m.trend.Seed(r.trend, now)
		if cur, ok := m.bars.Current(); ok {
			m.price = cur.Close
		} else if n := len(m.bars.Closed()); n > 0 {
			m.price = m.bars.Closed()[n-1].Close
		}
		if _, _, err := m.info.Quantity(t.Cfg.OrderUSDT, m.price); err != nil {
			t.logf("警告: %v —— 这个品种按当前价格下不了单，请调大 order_usdt", err)
		}
		if tick, _ := strconv.ParseFloat(m.info.TickSize, 64); t.meanRev() && t.Cfg.MeanRev.MaxTickPct > 0 && m.price > 0 &&
			tick/m.price > t.Cfg.MeanRev.MaxTickPct {
			m.excluded = fmt.Sprintf("价格跳动 %s 是价格的 %.3f%%，超过 max_tick_pct %.3f%%", m.info.TickSize, tick/m.price*100, t.Cfg.MeanRev.MaxTickPct*100)
			t.logf("%s 不交易: %s", sym, m.excluded)
		}
		t.onBar(ctx, m)
	}
	return nil
}

func (t *Trader) onTick(ctx context.Context, tk data.Tick) {
	m := t.markets[tk.Symbol]
	if m == nil {
		return
	}
	m.price = tk.Price
	m.trend.Update(tk.Time, tk.Price, tk.Qty)
	if len(m.bars.Update(tk.Time, tk.Price, tk.Qty)) > 0 {
		t.onBar(ctx, m)
	}
	t.updateBTC(ctx, m)
	if t.Live {
		t.liveTick(ctx, m)
	} else {
		t.simulate(m, tk.Time)
	}
}

// onBar re-evaluates the strategy on a closed bar and, live, moves the entry
// orders to the new levels.
func (t *Trader) onBar(ctx context.Context, m *market) {
	m.swing.OnBar(m.bars.Closed(), m.trend.Closed())
	if t.meanRev() {
		t.updateBTC(ctx, m)
		t.gate(m)
	}
	if t.Live && t.started {
		// a fill not yet seen must not be followed by a second entry
		if time.Since(t.lastPoll) > time.Second {
			t.poll(ctx)
		}
		if t.meanRev() && m.swing.Pos != nil {
			if m.swing.ExitNow != "" {
				t.marketClose(ctx, m, m.swing.ExitNow)
			} else {
				t.placeTP(ctx, m) // the take profit follows the middle band
			}
		}
		t.syncEntries(ctx, m)
	}
	if t.Live && !t.started {
		return // the status is printed once the first orders are placed
	}
	if t.Cfg.BarLog == "all" || m.swing.Pos != nil {
		t.logf("%s", t.status(m))
	}
	t.barsClosed++
	if t.Cfg.BarLog == "summary" && t.barsClosed%len(t.Cfg.Symbols) == 0 {
		t.logf("%s", t.summary())
	}
}

// summary is one line about every symbol, for bar_log: summary.
func (t *Trader) summary() string {
	var long, short, pos, atrOff, blocked, noSlot, ranging int
	for _, m := range t.markets {
		if t.Live {
			if m.entry[0] != nil {
				long++
			}
			if m.entry[1] != nil {
				short++
			}
		} else {
			if m.swing.BuyStop.Armed() {
				long++
			}
			if m.swing.SellStop.Armed() {
				short++
			}
		}
		if m.swing.Pos != nil {
			pos++
		}
		if !m.swing.ATROK {
			atrOff++
		}
		if m.blocked != "" {
			blocked++
		}
		if m.swing.MR.Range {
			ranging++
		}
		if t.Live && m.noSlot && !m.holdsSlots() {
			noSlot++
		}
	}
	what := "价位"
	if t.Live {
		what = "挂单"
	}
	s := fmt.Sprintf("%s 收盘汇总 (%d 个品种): %s 多 %d / 空 %d，持仓 %d，ATR 不在区间 %d，暂停 %d",
		t.Cfg.Interval, len(t.markets), what, long, short, pos, atrOff, blocked)
	if t.meanRev() {
		s += fmt.Sprintf("，震荡中 %d", ranging)
		if t.btcBlock != 0 {
			s += fmt.Sprintf("，BTC 异动暂停%s单", sideName(t.btcBlock))
		}
		if t.halted() {
			s += "，今日亏损次数已满停止开仓"
		}
	}
	if t.Live {
		s += fmt.Sprintf("，条件单名额剩 %d/%d", max(t.slotsFree(), 0), t.Cfg.MaxAlgoOrders)
		if noSlot > 0 {
			s += fmt.Sprintf("，%d 个品种有价位但名额不足未挂", noSlot)
		}
	}
	return s
}

func (t *Trader) status(m *market) string {
	sw := m.swing
	var b strings.Builder
	fmt.Fprintf(&b, "%-10s %s 收盘 %-10g", m.symbol, t.Cfg.Interval, m.lastClose())
	ok := "✓"
	if !sw.ATROK {
		ok = "✗"
	}
	fmt.Fprintf(&b, " ATR %.3f%%%s", sw.ATRPct*100, ok)
	arrow := map[int]string{1: "↑", -1: "↓", 0: "→"}[sw.Dir]
	if t.Cfg.Strategy == "chan" {
		if n := len(sw.Chan.Centres); n > 0 {
			c := sw.Chan.Centres[n-1]
			fmt.Fprintf(&b, " 中枢 %.6g~%.6g", c.ZD, c.ZG)
		}
		if t.Cfg.Chan.Trend {
			fmt.Fprintf(&b, " %s中枢%s", t.Cfg.EMA.Interval, arrow)
		}
	} else if t.meanRev() {
		mr := sw.MR
		fmt.Fprintf(&b, " 带 %.6g/%.6g/%.6g ADX %.1f ER %.2f %sADX %.1f", mr.Lower, mr.Mid, mr.Upper, mr.ADX, mr.ER, t.Cfg.EMA.Interval, mr.HTFADX)
		if mr.Range {
			b.WriteString(" 震荡✓")
		} else if mr.Why != "" {
			fmt.Fprintf(&b, " (%s)", mr.Why)
		}
	} else if t.Cfg.EMA.Enabled {
		fmt.Fprintf(&b, " EMA%d(%s) %s", t.Cfg.EMA.Period, t.Cfg.EMA.Interval, map[int]string{1: "↑", -1: "↓", 0: "→"}[sw.Dir])
	}
	if t.Live {
		show := func(o *order) string {
			if o == nil {
				return "-"
			}
			return fmt.Sprintf("%g", o.Trigger)
		}
		fmt.Fprintf(&b, "  挂单 多@%s 空@%s", show(m.entry[0]), show(m.entry[1]))
	} else {
		show := func(l strategy.Level) string {
			if !l.Armed() {
				return "-"
			}
			p, _ := m.info.Price(l.Price) // as it would be sent
			return p
		}
		fmt.Fprintf(&b, "  多@%s 空@%s", show(sw.BuyStop), show(sw.SellStop))
	}
	if p := sw.Pos; p != nil {
		fmt.Fprintf(&b, "  持仓 %s %g @ %g 止损 %.6g", sideName(p.Side), p.Qty, p.Entry, p.Stop)
		if p.Target > 0 {
			fmt.Fprintf(&b, " 止盈 %.6g", p.Target)
		}
	}
	if m.blocked != "" {
		b.WriteString("  [暂停: " + m.blocked + "]")
	}
	if m.excluded != "" {
		b.WriteString("  [不交易: " + m.excluded + "]")
	}
	return b.String()
}

func (m *market) lastClose() float64 {
	c := m.bars.Closed()
	if len(c) == 0 {
		return 0
	}
	return c[len(c)-1].Close
}

// simulate plays the stop orders against the trade price (dry run).
func (t *Trader) simulate(m *market, at time.Time) {
	sw := m.swing
	stopBefore := 0.0
	if sw.Pos != nil {
		stopBefore = sw.Pos.Stop
	}
	sig, ok := sw.OnPrice(m.price, !t.Cfg.resting(at))
	if sw.Pos != nil && sw.Pos.Stop != stopBefore {
		t.dirty = true
	}
	if !ok {
		return
	}
	if t.meanRev() && !(sig.Close && sig.Price == m.price) { // limit fills at the order's price, on the tick grid
		_, sig.Price = m.info.Price(sig.Price)
	}
	if sig.Close {
		pos := sw.Pos
		pnl := (sig.Price - pos.Entry) * pos.Qty * float64(pos.Side)
		sw.Closed()
		t.logf("[模拟] %s 平%s %g @ %g，%s，盈亏约 %+.2f USDT (未计手续费)", m.symbol, sideName(pos.Side), pos.Qty, sig.Price, sig.Reason, pnl)
		t.recordExit(context.Background(), pnl)
		return
	}
	_, qty, err := m.info.Quantity(t.entryUSDT(sig.Price, sig.Stop), sig.Price)
	if err != nil {
		t.logf("%s 跳过开仓 (%s): %v", m.symbol, sig.Reason, err)
		sw.Skip(sig.Side)
		return
	}
	sw.OpenedAt(sig.Side, qty, sig.Price, strategy.Level{Pivot: sig.Pivot, Stop: sig.Stop, Target: sig.Target}, time.Now())
	tp := ""
	if sw.Pos.Target > 0 {
		tp = fmt.Sprintf(" 止盈 %.6g", sw.Pos.Target)
	}
	t.logf("[模拟] %s 开%s %g @ %g (约 %.2f USDT)，%s，止损 %.6g%s", m.symbol, sideName(sig.Side), qty, sig.Price, qty*sig.Price, sig.Reason, sw.Pos.Stop, tp)
}

func (t *Trader) loadState() (map[string]savedSymbol, error) {
	out := map[string]savedSymbol{}
	b, err := os.ReadFile(t.Cfg.StateFile)
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("%s: %w", t.Cfg.StateFile, err)
	}
	return out, nil
}

// save writes the state file (live mode only), atomically.
func (t *Trader) save() {
	t.dirty = false
	if !t.Live || t.Cfg.StateFile == "" {
		return
	}
	out := map[string]savedSymbol{}
	for sym, m := range t.markets {
		out[sym] = savedSymbol{Position: m.swing.Pos, UsedHigh: m.swing.UsedHigh, UsedLow: m.swing.UsedLow}
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	path := t.Cfg.StateFile
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.logf("保存状态失败: %v", err)
		return
	}
	if err := os.WriteFile(path+".tmp", b, 0o644); err == nil {
		err = os.Rename(path+".tmp", path)
		if err != nil {
			t.logf("保存状态失败: %v", err)
		}
	} else {
		t.logf("保存状态失败: %v", err)
	}
}

// envName tells the demo/testnet hosts (*.binancefuture.com,
// demo-fapi.binance.com) from the main ones.
func envName(host string) string {
	if strings.Contains(host, "binancefuture.com") || strings.Contains(host, "demo-") {
		return "demo/testnet"
	}
	return "主网"
}

func orderSide(s strategy.Side) string {
	if s == strategy.Sell {
		return "SELL"
	}
	return "BUY"
}

func sideName(s strategy.Side) string {
	if s == strategy.Sell {
		return "空"
	}
	return "多"
}

// entryUSDT is the value of an entry at price whose position gets stop (0:
// stop_loss from the price): order_usdt, or with risk_usdt the value whose
// stop loses risk_usdt, at most order_usdt.
func (t *Trader) entryUSDT(price, stop float64) float64 {
	if t.Cfg.RiskUSDT <= 0 || price <= 0 {
		return t.Cfg.OrderUSDT
	}
	dist := t.Cfg.StopLoss
	if stop > 0 && stop != price {
		dist = math.Abs(price-stop) / price
	}
	return math.Min(t.Cfg.OrderUSDT, t.Cfg.RiskUSDT/dist)
}

// cid is the client id of a new order of kind "e" (entry), "s" (stop), "t"
// (take profit) or "c" (market close).
func (t *Trader) cid(kind, symbol string) string {
	return clientID(t.prefix()+kind, symbol)
}

func (t *Trader) prefix() string {
	if t.Cfg.OrderPrefix == "" {
		return "gl"
	}
	return t.Cfg.OrderPrefix
}

// clientID makes a clientAlgoId / clientOrderId: kind is "gle" for entries,
// "gls" for stops, "glt" for take profits and "glc" for market closes, so the program recognises its
// own orders after a restart.
func clientID(kind, symbol string) string {
	// Binance allows only [.A-Z:/a-z0-9_-] (some symbols are Chinese) and 36 characters
	var b strings.Builder
	for _, r := range strings.ToLower(symbol) {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	sym := b.String()
	if len(sym) > 16 {
		sym = sym[:16]
	}
	return fmt.Sprintf("%s-%s-%d", kind, sym, time.Now().UnixMilli())
}
