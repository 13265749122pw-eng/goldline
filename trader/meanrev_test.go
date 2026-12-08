package trader

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"goldline/data"
	"goldline/strategy"
)

func meanRevTrader(t *testing.T) (*fakeExchange, *Trader, *market, *[]string) {
	ex, srv := newFake(t)
	tr, m, logs := testTrader(t, srv)
	tr.Cfg.Strategy = "meanrev"
	tr.Cfg.MeanRev.BTCSymbol = "" // no BTC filter in these tests
	m.swing, _ = strategy.NewSwing(tr.Cfg.Params())
	m.swing.ATROK = true
	return ex, tr, m, logs
}

func TestMeanRevTouchEntriesFillAndExits(t *testing.T) {
	ex, tr, m, logs := meanRevTrader(t)
	ctx := context.Background()

	m.swing.BuyStop = strategy.Level{Price: 45800, Pivot: pivot, Stop: 45500, Target: 46100}
	m.swing.SellStop = strategy.Level{Price: 46300, Pivot: pivot, Stop: 46600, Target: 46100}
	tr.syncEntries(ctx, m)
	if got := fmt.Sprint(ex.take()); got != "[PLACE BUY 45800.0 0.004 TP PLACE SELL 46300.0 0.004 TP]" {
		t.Fatalf("calls %s", got)
	}
	// the entries are conditional orders and use the cap
	if free := tr.slotsFree(); free != tr.Cfg.MaxAlgoOrders-2 {
		t.Errorf("slots free %d", free)
	}
	// only the stop and the target changed: the order stays, the fill uses them
	m.swing.BuyStop.Stop, m.swing.BuyStop.Target = 45400, 46050
	tr.syncEntries(ctx, m)
	if c := ex.take(); len(c) != 0 || m.entry[0].Stop != 45400 || m.entry[0].Target != 46050 {
		t.Fatalf("calls %v entry %+v", c, m.entry[0])
	}
	// the band moves: cancel and place again
	m.swing.BuyStop.Price = 45750
	tr.syncEntries(ctx, m)
	if got := fmt.Sprint(ex.take()); got != "[CANCEL 1 PLACE BUY 45750.0 0.004 TP]" {
		t.Fatalf("calls %s", got)
	}

	// the price touches the buy level: it fills in full at market, the sell
	// entry goes, a stop (algo) and a take profit (post-only reduce-only limit
	// at the target) are placed
	m.price = 45750
	tr.liveTick(ctx, m)
	if !tr.pollSoon {
		t.Error("a price at a buy level must ask for a poll")
	}
	ex.fill(t, "BUY", 45752)
	if err := tr.syncPositions(ctx, false); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(ex.take()); got != "[CANCEL 2 PLACE SELL 45400.0 0.004 reduceOnly LIMIT SELL 46050.0 0.004 reduceOnly GTX]" {
		t.Fatalf("calls %s", got)
	}
	pos := m.swing.Pos
	if pos == nil || pos.Qty != 0.004 || pos.Stop != 45400 || pos.Target != 46050 || m.entry[0] != nil || m.entry[1] != nil ||
		m.tp == nil || !m.tp.Limit || m.stop == nil || m.stop.Limit {
		t.Fatalf("pos %+v entries %+v tp %+v stop %+v", pos, m.entry, m.tp, m.stop)
	}
	if free := tr.slotsFree(); free != tr.Cfg.MaxAlgoOrders-1 {
		t.Errorf("slots free %d with one stop", free)
	}

	// the middle band moves down: the take profit follows (cancel first)
	pos.Target = 46000
	tr.placeTP(ctx, m)
	if got := fmt.Sprint(ex.take()); got != "[CANCEL-LIMIT 5 LIMIT SELL 46000.0 0.004 reduceOnly GTX]" {
		t.Fatalf("calls %s", got)
	}
	tr.placeTP(ctx, m) // unchanged
	if c := ex.take(); len(c) != 0 {
		t.Fatalf("calls %v", c)
	}

	// time stop at the bar close: market close, stop and take profit cancelled
	m.swing.BuyStop, m.swing.SellStop = strategy.Level{}, strategy.Level{}
	m.swing.ExitNow = "时间止损: 持有 12 根 K 线未回到中轨"
	m.price = 45700
	tr.onBar(ctx, m)
	if got := fmt.Sprint(ex.take()); got != "[MARKET SELL 0.004 CANCEL 4 CANCEL-LIMIT 6]" {
		t.Fatalf("calls %s", got)
	}
	if m.swing.Pos != nil || m.tp != nil || m.stop != nil {
		t.Fatalf("pos %+v", m.swing.Pos)
	}
	if tr.losses != 1 || !strings.Contains(strings.Join(*logs, "\n"), "时间止损") {
		t.Errorf("losses %d logs %v", tr.losses, *logs)
	}
}

func TestMeanRevCrossedLevels(t *testing.T) {
	ex, tr, m, _ := meanRevTrader(t)
	ctx := context.Background()

	// a buy level above the price would fire at once: not placed
	m.swing.BuyStop = strategy.Level{Price: 46010, Pivot: pivot, Stop: 45500, Target: 46100}
	tr.syncEntries(ctx, m)
	if c := ex.take(); len(c) != 0 || m.entry[0] != nil {
		t.Fatalf("calls %v", c)
	}

	// no room under the cap for the entries and the stop a fill needs
	tr.Cfg.MaxAlgoOrders = 2
	m.swing.BuyStop.Price = 45800
	m.swing.SellStop = strategy.Level{Price: 46300, Pivot: pivot, Stop: 46600, Target: 46100}
	tr.syncEntries(ctx, m)
	if c := ex.take(); len(c) != 0 || !m.noSlot {
		t.Fatalf("calls %v noSlot %v", c, m.noSlot)
	}
	tr.Cfg.MaxAlgoOrders = 100

	// a position whose take profit is already reached closes at market
	m.swing.BuyStop, m.swing.SellStop = strategy.Level{}, strategy.Level{}
	m.swing.OpenedAt(strategy.Buy, 0.004, 45800, strategy.Level{Stop: 45500, Target: 45990}, time.Now())
	ex.mu.Lock()
	ex.positions["BTCUSDT"] = [2]float64{0.004, 45800}
	ex.mu.Unlock()
	tr.placeTP(ctx, m)
	if got := fmt.Sprint(ex.take()); got != "[MARKET SELL 0.004]" || m.swing.Pos != nil {
		t.Fatalf("calls %s pos %+v", got, m.swing.Pos)
	}
	if tr.losses != 0 {
		t.Errorf("a profit counted as a loss")
	}
}

func TestMeanRevRestartCancelsLeftoverLimits(t *testing.T) {
	ex, tr, _, logs := meanRevTrader(t)
	ex.mu.Lock()
	ex.limits[70] = url.Values{"symbol": {"BTCUSDT"}, "side": {"BUY"}, "price": {"45000"}, "quantity": {"0.004"}, "newClientOrderId": {"gle-btcusdt-1"}}
	ex.limits[71] = url.Values{"symbol": {"BTCUSDT"}, "side": {"SELL"}, "price": {"47000"}, "quantity": {"0.004"}, "newClientOrderId": {"manual-1"}}
	ex.mu.Unlock()
	if err := tr.setupAccountOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(ex.take()); got != "[CANCEL-LIMIT 70]" {
		t.Fatalf("calls %s (the manual order must stay)", got)
	}
	if !strings.Contains(strings.Join(*logs, "\n"), "1 张限价单") {
		t.Errorf("logs %v", *logs)
	}
}

// the portfolio limits, in the dry run
func TestMeanRevGate(t *testing.T) {
	cfg := defaultConfig()
	cfg.Strategy = "meanrev"
	cfg.Symbols = []string{"BTCUSDT", "ETHUSDT", "SOLUSDT", "XRPUSDT"}
	cfg.MeanRev.MaxPerSide, cfg.MeanRev.BTCMove, cfg.MeanRev.BTCBars, cfg.MeanRev.DailyMaxLosses = 2, 0.005, 3, 2
	var logs []string
	tr := &Trader{Cfg: cfg, markets: map[string]*market{},
		Logf: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }}
	for _, sym := range cfg.Symbols {
		sw, _ := strategy.NewSwing(cfg.Params())
		tr.markets[sym] = &market{symbol: sym, swing: sw, bars: data.NewSeries(5*time.Minute, 100), trend: data.NewSeries(time.Hour, 100)}
	}
	arm := func(m *market) {
		m.swing.BuyStop = strategy.Level{Price: 99, Stop: 98, Target: 100}
		m.swing.SellStop = strategy.Level{Price: 101, Stop: 102, Target: 100}
	}
	armed := func() string {
		var out []string
		for _, sym := range cfg.Symbols {
			sw := tr.markets[sym].swing
			out = append(out, fmt.Sprintf("%v%v", sw.BuyStop.Armed(), sw.SellStop.Armed()))
		}
		return strings.Join(out, " ")
	}
	for _, sym := range cfg.Symbols {
		m := tr.markets[sym]
		arm(m)
		tr.gate(m)
	}
	if got := armed(); got != "truetrue truetrue falsefalse falsefalse" {
		t.Fatalf("max_per_side 2: %s", got)
	}

	// BTC falls 1% over three bars: no buy anywhere
	btc := tr.markets["BTCUSDT"]
	btc.bars.Seed([]data.Kline{{Time: pivot, Close: 100}, {Time: pivot.Add(5 * time.Minute), Close: 100},
		{Time: pivot.Add(10 * time.Minute), Close: 99.5}, {Time: pivot.Add(15 * time.Minute), Close: 99}}, pivot.Add(time.Hour))
	btc.price = 99
	tr.updateBTC(context.Background(), btc)
	if tr.btcBlock != strategy.Buy || armed() != "falsetrue falsetrue falsefalse falsefalse" {
		t.Fatalf("btc block %v: %s", tr.btcBlock, armed())
	}
	// a sharp drop within the current bar also counts, a calm BTC lifts it
	btc.bars.Seed([]data.Kline{{Time: pivot, Close: 100}, {Time: pivot.Add(5 * time.Minute), Close: 100},
		{Time: pivot.Add(10 * time.Minute), Close: 100}, {Time: pivot.Add(15 * time.Minute), Close: 100}}, pivot.Add(time.Hour))
	btc.price = 100.1
	tr.updateBTC(context.Background(), btc)
	if tr.btcBlock != 0 {
		t.Fatalf("still blocked")
	}
	btc.price = 99.4
	tr.updateBTC(context.Background(), btc)
	if tr.btcBlock != strategy.Buy {
		t.Fatalf("intrabar drop not seen")
	}
	tr.btcBlock = 0

	// two losing exits today: no more entries
	tr.recordExit(context.Background(), 5)
	tr.recordExit(context.Background(), -3)
	if tr.halted() {
		t.Fatal("halted after one loss")
	}
	tr.recordExit(context.Background(), -4)
	if !tr.halted() || armed() != "falsefalse falsefalse falsefalse falsefalse" {
		t.Fatalf("halted %v: %s", tr.halted(), armed())
	}
	if !strings.Contains(strings.Join(logs, "\n"), "daily_max_losses") {
		t.Errorf("logs %v", logs)
	}
	tr.lossDay = "2000-01-01" // a new day
	if tr.halted() {
		t.Error("halted on a new day")
	}

	// a coarse price step excludes the symbol
	tr.markets["XRPUSDT"].excluded = "价格跳动太大"
	arm(tr.markets["XRPUSDT"])
	tr.gate(tr.markets["XRPUSDT"])
	if s := tr.markets["XRPUSDT"].swing; s.BuyStop.Armed() || s.SellStop.Armed() {
		t.Error("excluded symbol armed")
	}
}

func TestLoadMeanRevConfig(t *testing.T) {
	c, err := LoadConfig("../config/meanrev.yaml")
	if err != nil {
		t.Fatal(err)
	}
	p := c.Params()
	if c.Strategy != "meanrev" || p.Mode != "meanrev" || c.OrderPrefix != "mr" || c.MeanRev.MaxPerSide < 1 ||
		p.MeanRev.BBPeriod != 20 || p.MeanRev.StopATR <= 0 || c.StateFile != "var/meanrev-state.json" {
		t.Errorf("config %+v params %+v", c.MeanRev, p.MeanRev)
	}
	c.MeanRev.BTCSymbol = "NOPEUSDT"
	if err := c.validate(); err == nil {
		t.Error("btc_symbol outside symbols accepted")
	}
}
