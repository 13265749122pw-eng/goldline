package trader

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"goldline/binance"
	"goldline/data"
	"goldline/strategy"
)

// fakeExchange keeps algo orders and positions like Binance's REST API.
type fakeExchange struct {
	mu        sync.Mutex
	nextID    int64
	algos     map[int64]url.Values // open conditional orders
	limits    map[int64]url.Values // open limit orders
	rejectGTX bool                 // the next post-only limit would take: EXPIRED
	positions map[string][2]float64
	calls     []string // "PLACE BUY 47360.1 0.004", "CANCEL 3", "MARKET SELL 0.004"
	failPlace string   // error body for the next algo order
}

func newFake(t *testing.T) (*fakeExchange, *httptest.Server) {
	f := &fakeExchange{nextID: 1, algos: map[int64]url.Values{}, limits: map[int64]url.Values{}, positions: map[string][2]float64{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeExchange) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := io.ReadAll(r.Body)
	q, _ := url.ParseQuery(string(b))
	for k, v := range r.URL.Query() {
		q[k] = v
	}
	switch r.Method + " " + r.URL.Path {
	case "POST /fapi/v1/algoOrder":
		if f.failPlace != "" {
			w.WriteHeader(400)
			io.WriteString(w, f.failPlace)
			f.failPlace = ""
			return
		}
		id := f.nextID
		f.nextID++
		f.algos[id] = q
		ro := ""
		if q.Get("reduceOnly") == "true" {
			ro = " reduceOnly"
		}
		if q.Get("type") == "TAKE_PROFIT_MARKET" {
			ro += " TP"
		}
		f.calls = append(f.calls, fmt.Sprintf("PLACE %s %s %s%s", q.Get("side"), q.Get("triggerPrice"), q.Get("quantity"), ro))
		fmt.Fprintf(w, `{"algoId":%d,"clientAlgoId":%q,"algoStatus":"NEW","triggerPrice":%q,"quantity":%q}`, id, q.Get("clientAlgoId"), q.Get("triggerPrice"), q.Get("quantity"))
	case "DELETE /fapi/v1/algoOrder":
		id, _ := strconv.ParseInt(q.Get("algoId"), 10, 64)
		f.calls = append(f.calls, fmt.Sprintf("CANCEL %d", id))
		if _, ok := f.algos[id]; !ok {
			w.WriteHeader(400)
			io.WriteString(w, `{"code":-2011,"msg":"Unknown order sent."}`)
			return
		}
		delete(f.algos, id)
		io.WriteString(w, `{"code":"200"}`)
	case "GET /fapi/v1/openAlgoOrders":
		var parts []string
		for id, o := range f.algos {
			parts = append(parts, fmt.Sprintf(`{"algoId":%d,"clientAlgoId":%q,"symbol":%q,"side":%q,"orderType":%q,"algoStatus":"NEW","triggerPrice":%q,"quantity":%q,"reduceOnly":%v}`,
				id, o.Get("clientAlgoId"), o.Get("symbol"), o.Get("side"), orderType(o), o.Get("triggerPrice"), o.Get("quantity"), o.Get("reduceOnly") == "true"))
		}
		io.WriteString(w, "["+strings.Join(parts, ",")+"]")
	case "DELETE /fapi/v1/order":
		id, _ := strconv.ParseInt(q.Get("orderId"), 10, 64)
		f.calls = append(f.calls, fmt.Sprintf("CANCEL-LIMIT %d", id))
		if _, ok := f.limits[id]; !ok {
			w.WriteHeader(400)
			io.WriteString(w, `{"code":-2011,"msg":"Unknown order sent."}`)
			return
		}
		delete(f.limits, id)
		io.WriteString(w, `{"orderId":1}`)
	case "GET /fapi/v1/openOrders":
		var parts []string
		for id, o := range f.limits {
			parts = append(parts, fmt.Sprintf(`{"orderId":%d,"clientOrderId":%q,"symbol":%q,"side":%q,"type":"LIMIT","price":%q,"origQty":%q,"executedQty":"0","reduceOnly":%v}`,
				id, o.Get("newClientOrderId"), o.Get("symbol"), o.Get("side"), o.Get("price"), o.Get("quantity"), o.Get("reduceOnly") == "true"))
		}
		io.WriteString(w, "["+strings.Join(parts, ",")+"]")
	case "GET /fapi/v3/positionRisk":
		var parts []string
		for sym, p := range f.positions {
			parts = append(parts, fmt.Sprintf(`{"symbol":%q,"positionAmt":"%g","entryPrice":"%g"}`, sym, p[0], p[1]))
		}
		io.WriteString(w, "["+strings.Join(parts, ",")+"]")
	case "POST /fapi/v1/order":
		if q.Get("type") == "LIMIT" {
			id := f.nextID
			f.nextID++
			ro := ""
			if q.Get("reduceOnly") == "true" {
				ro = " reduceOnly"
			}
			f.calls = append(f.calls, fmt.Sprintf("LIMIT %s %s %s%s %s", q.Get("side"), q.Get("price"), q.Get("quantity"), ro, q.Get("timeInForce")))
			status := "NEW"
			if f.rejectGTX && q.Get("timeInForce") == "GTX" {
				status, f.rejectGTX = "EXPIRED", false
			} else {
				f.limits[id] = q
			}
			fmt.Fprintf(w, `{"orderId":%d,"clientOrderId":%q,"status":%q,"avgPrice":"0","executedQty":"0"}`, id, q.Get("newClientOrderId"), status)
			return
		}
		f.calls = append(f.calls, fmt.Sprintf("MARKET %s %s", q.Get("side"), q.Get("quantity")))
		delete(f.positions, q.Get("symbol"))
		fmt.Fprintf(w, `{"orderId":1,"status":"FILLED","avgPrice":"0","executedQty":%q}`, q.Get("quantity"))
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeExchange) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

// fill turns the entry order of side into a position, as Binance does when
// its trigger is touched.
func (f *fakeExchange) fill(t *testing.T, side string, price float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// the oldest matching order, so that the test does not depend on map order
	ids := make([]int64, 0, len(f.algos))
	for id := range f.algos {
		ids = append(ids, id)
	}
	for id := range f.limits {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		o, ok := f.algos[id]
		if !ok {
			o = f.limits[id]
		}
		if o.Get("side") == side && o.Get("reduceOnly") != "true" {
			qty, _ := strconv.ParseFloat(o.Get("quantity"), 64)
			if side == "SELL" {
				qty = -qty
			}
			f.positions[o.Get("symbol")] = [2]float64{qty, price}
			delete(f.algos, id)
			delete(f.limits, id)
			return
		}
	}
	t.Fatalf("no %s entry order to fill", side)
}

func orderType(o url.Values) string {
	if t := o.Get("type"); t != "" {
		return t
	}
	return "STOP_MARKET"
}

func testTrader(t *testing.T, srv *httptest.Server) (*Trader, *market, *[]string) {
	cfg := defaultConfig()
	cfg.Symbols = []string{"BTCUSDT"}
	cfg.OrderUSDT = 200
	cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
	cfg.TrailInterval = 0
	var logs []string
	tr := &Trader{Cfg: cfg, Live: true, started: true, client: binance.New(srv.URL, "k", "s"),
		Logf: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }}
	sw, _ := strategy.NewSwing(cfg.Params())
	sw.ATROK = true
	m := &market{symbol: "BTCUSDT", swing: sw, price: 46000,
		info: binance.Symbol{Symbol: "BTCUSDT", StepSize: "0.001", MinQty: 0.001, MinNotional: 50, TickSize: "0.1"},
		bars: data.NewSeries(30*time.Minute, 100), trend: data.NewSeries(time.Hour, 100)}
	tr.markets = map[string]*market{"BTCUSDT": m}
	return tr, m, &logs
}

var pivot = time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)

func TestEntryOrdersFollowLevels(t *testing.T) {
	ex, srv := newFake(t)
	tr, m, _ := testTrader(t, srv)
	ctx := context.Background()

	m.swing.BuyStop = strategy.Level{Price: 47360.1, Pivot: pivot}
	m.swing.SellStop = strategy.Level{Price: 43681.8, Pivot: pivot}
	tr.syncEntries(ctx, m)
	if got := fmt.Sprint(ex.take()); got != "[PLACE BUY 47360.1 0.004 PLACE SELL 43681.8 0.004]" {
		t.Fatalf("calls %s", got)
	}

	tr.syncEntries(ctx, m) // unchanged levels: nothing to do
	if c := ex.take(); len(c) != 0 {
		t.Fatalf("calls %v", c)
	}

	// a new swing high moves the buy stop (cancel + place); the swing low is
	// gone, so the sell stop is cancelled
	m.swing.BuyStop = strategy.Level{Price: 46900, Pivot: pivot.Add(time.Hour)}
	m.swing.SellStop = strategy.Level{}
	tr.syncEntries(ctx, m)
	if got := fmt.Sprint(ex.take()); got != "[CANCEL 1 PLACE BUY 46900.0 0.004 CANCEL 2]" {
		t.Fatalf("calls %s", got)
	}

	// outside the ATR band orders are left alone, like the EA
	m.swing.ATROK = false
	m.swing.BuyStop = strategy.Level{}
	tr.syncEntries(ctx, m)
	if c := ex.take(); len(c) != 0 {
		t.Fatalf("calls %v", c)
	}

	// a level the price is already past is not placed
	m.swing.ATROK = true
	m.swing.BuyStop = strategy.Level{Price: 45000, Pivot: pivot}
	tr.syncEntries(ctx, m)
	if got := fmt.Sprint(ex.take()); got != "[CANCEL 3]" {
		t.Fatalf("calls %s", got)
	}
}

func TestFillStopTrailAndStopOut(t *testing.T) {
	ex, srv := newFake(t)
	tr, m, logs := testTrader(t, srv)
	ctx := context.Background()

	m.swing.BuyStop = strategy.Level{Price: 47360.1, Pivot: pivot}
	m.swing.SellStop = strategy.Level{Price: 43681.8, Pivot: pivot}
	tr.syncEntries(ctx, m)
	ex.take()

	// the buy stop triggers; the price crossing it asks for a position check
	m.price = 47365
	tr.liveTick(ctx, m)
	if !tr.pollSoon {
		t.Fatal("crossing the trigger must ask for a poll")
	}
	ex.fill(t, "BUY", 47370)
	if err := tr.syncPositions(ctx, false); err != nil {
		t.Fatal(err)
	}
	p := m.swing.Pos
	if p == nil || p.Side != strategy.Buy || p.Entry != 47370 || p.Qty != 0.004 || m.swing.UsedHigh != pivot {
		t.Fatalf("position %+v", p)
	}
	// the sell stop goes, a reduce-only stop 0.2% below the entry comes
	if got := fmt.Sprint(ex.take()); got != "[CANCEL 2 PLACE SELL 47275.3 0.004 reduceOnly]" {
		t.Fatalf("calls %s", got)
	}
	if m.entry[0] != nil || m.entry[1] != nil || m.stop == nil {
		t.Fatalf("entries %v stop %v", m.entry, m.stop)
	}

	// +0.05%: not trailing yet (trailing starts at 0.1%)
	m.price = 47394
	tr.liveTick(ctx, m)
	if c := ex.take(); len(c) != 0 {
		t.Fatalf("calls %v", c)
	}
	// +0.5%: the stop trails 0.1% behind: new stop first, then the old one goes
	m.price = 47607
	tr.liveTick(ctx, m)
	if got := fmt.Sprint(ex.take()); got != "[PLACE SELL 47559.4 0.004 reduceOnly CANCEL 3]" {
		t.Fatalf("calls %s", got)
	}
	// a small further gain is below trail_step: no request
	m.price = 47610
	tr.liveTick(ctx, m)
	if c := ex.take(); len(c) != 0 {
		t.Fatalf("calls %v", c)
	}

	// the stop fires on the exchange: the position is gone
	ex.mu.Lock()
	delete(ex.positions, "BTCUSDT")
	delete(ex.algos, m.stop.ID)
	ex.mu.Unlock()
	m.price = 47559
	tr.syncPositions(ctx, false)
	if m.swing.Pos != nil || m.stop != nil {
		t.Fatalf("pos %+v stop %+v", m.swing.Pos, m.stop)
	}
	if !strings.Contains(strings.Join(*logs, "\n"), "持仓已平") {
		t.Fatalf("logs %v", *logs)
	}

	// the used swing high is not placed again
	m.swing.OnBar(nil, nil)
	if m.swing.UsedHigh != pivot {
		t.Fatal("used pivot lost")
	}
}

func TestShortFillAndStopAlreadyCrossed(t *testing.T) {
	ex, srv := newFake(t)
	tr, m, _ := testTrader(t, srv)
	ctx := context.Background()
	m.swing.SellStop = strategy.Level{Price: 43681.8, Pivot: pivot}
	tr.syncEntries(ctx, m)
	ex.take()
	ex.fill(t, "SELL", 43680)
	// by the time the fill is seen the price has already run through the stop
	m.price = 43800
	tr.syncPositions(ctx, false)
	if got := fmt.Sprint(ex.take()); got != "[MARKET BUY 0.004]" {
		t.Fatalf("calls %s", got)
	}
	if m.swing.Pos != nil {
		t.Fatal("position must be closed at market")
	}
}

func TestCancelOfTriggeredEntryWaitsForPoll(t *testing.T) {
	ex, srv := newFake(t)
	tr, m, _ := testTrader(t, srv)
	ctx := context.Background()
	m.swing.BuyStop = strategy.Level{Price: 47360.1, Pivot: pivot}
	tr.syncEntries(ctx, m)
	ex.fill(t, "BUY", 47361) // triggered, not yet seen
	ex.take()

	m.swing.BuyStop = strategy.Level{Price: 46900, Pivot: pivot.Add(time.Hour)}
	tr.syncEntries(ctx, m)
	if got := fmt.Sprint(ex.take()); got != "[CANCEL 1]" {
		t.Fatalf("must not place a second entry: %s", got)
	}
	if !tr.pollSoon || m.entry[0] == nil {
		t.Fatal("the reference stays until the poll")
	}
	m.price = 47365
	tr.syncPositions(ctx, false)
	if m.swing.Pos == nil || m.swing.Pos.Entry != 47361 {
		t.Fatalf("fill not recognised: %+v", m.swing.Pos)
	}
}

func TestForeignPositionAndRestart(t *testing.T) {
	ex, srv := newFake(t)
	tr, m, _ := testTrader(t, srv)
	ctx := context.Background()

	// a position the program did not open: entries cancelled, symbol paused
	m.swing.BuyStop = strategy.Level{Price: 47360.1, Pivot: pivot}
	tr.syncEntries(ctx, m)
	ex.mu.Lock()
	ex.positions["BTCUSDT"] = [2]float64{-0.5, 46100}
	ex.mu.Unlock()
	ex.take()
	tr.syncPositions(ctx, false)
	if m.blocked == "" || m.entry[0] != nil {
		t.Fatalf("blocked %q entries %v", m.blocked, m.entry)
	}
	tr.syncEntries(ctx, m)
	if got := fmt.Sprint(ex.take()); got != "[CANCEL 1]" {
		t.Fatalf("calls %s", got)
	}
	ex.mu.Lock()
	delete(ex.positions, "BTCUSDT")
	ex.mu.Unlock()
	tr.syncPositions(ctx, false)
	if m.blocked != "" {
		t.Fatal("must resume once it is gone")
	}

	// restart with a saved long: its stop order is taken over, a leftover
	// entry is cancelled
	m.swing.Opened(strategy.Buy, 0.004, 47370, pivot, time.Now())
	m.swing.Pos.Stop = 47500
	tr.save()
	ex.mu.Lock()
	ex.positions["BTCUSDT"] = [2]float64{0.004, 47370}
	ex.algos[50] = url.Values{"symbol": {"BTCUSDT"}, "side": {"SELL"}, "triggerPrice": {"47559.4"}, "quantity": {"0.004"}, "reduceOnly": {"true"}, "clientAlgoId": {"gls-btcusdt-1"}}
	ex.algos[51] = url.Values{"symbol": {"BTCUSDT"}, "side": {"SELL"}, "triggerPrice": {"43000"}, "quantity": {"0.004"}, "clientAlgoId": {"gle-btcusdt-1"}}
	ex.algos[52] = url.Values{"symbol": {"BTCUSDT"}, "side": {"BUY"}, "triggerPrice": {"50000"}, "quantity": {"1"}, "clientAlgoId": {"manual"}}
	ex.mu.Unlock()

	tr2, m2, _ := testTrader(t, srv)
	tr2.Cfg.StateFile = tr.Cfg.StateFile
	tr2.started = false
	if err := tr2.setupAccountOrders(ctx); err != nil {
		t.Fatal(err)
	}
	m2.price = 47600
	if err := tr2.syncPositions(ctx, true); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(ex.take()); got != "[CANCEL 51]" {
		t.Fatalf("only the leftover entry goes, the manual order stays: %s", got)
	}
	if m2.stop == nil || m2.stop.ID != 50 || math.Abs(m2.swing.Pos.Stop-47559.4) > 1e-9 {
		t.Fatalf("stop %+v pos %+v", m2.stop, m2.swing.Pos)
	}
}

func TestConfigAndRestWindow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.yaml")
	os.WriteFile(path, []byte("symbols: [xauusdt, BTCUSDT]\norder_usdt: 50\nshort: false\ntrail_interval: 5s\nrest: {start: \"22:00\", end: \"01:30\"}\n"), 0o644)
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Symbols[0] != "XAUUSDT" || c.OrderUSDT != 50 || c.Short || !c.Long || c.Interval != "30m" || c.EMA.Period != 50 ||
		c.TrailInterval != 5*time.Second || c.TrailStep != 0.0002 {
		t.Fatalf("config %+v", c)
	}
	at := func(h, m int) time.Time { return time.Date(2026, 12, 6, h, m, 0, 0, time.UTC) }
	for _, x := range []struct {
		t    time.Time
		want bool
	}{{at(21, 59), false}, {at(22, 0), true}, {at(0, 30), true}, {at(1, 30), false}, {at(12, 0), false}} {
		if got := c.resting(x.t); got != x.want {
			t.Errorf("resting(%s) = %v", x.t.Format("15:04"), got)
		}
	}

	os.WriteFile(path, []byte("symbols: [XAUUSDT]\ninterval: 7m\n"), 0o644)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("7m is not a Binance interval")
	}
}

func TestClientID(t *testing.T) {
	for _, sym := range []string{"BTCUSDT", "币安人生USDT", "1000000MOGUSDTXXXXXXXXXXXX"} {
		id := clientID("gle", sym)
		if len(id) > 36 || !regexp.MustCompile(`^[.A-Z:/a-z0-9_-]+$`).MatchString(id) || !strings.HasPrefix(id, "gle-") {
			t.Errorf("clientID(%q) = %q", sym, id)
		}
	}
}

// take profit 1%, stop 0.5%, no trailing: 200 USDT → +2 / -1 USDT
func TestTakeProfitFixedStop(t *testing.T) {
	ex, srv := newFake(t)
	tr, m, logs := testTrader(t, srv)
	ctx := context.Background()
	tr.Cfg.StopLoss, tr.Cfg.TakeProfit, tr.Cfg.TrailingMult = 0.005, 0.01, 0
	m.swing, _ = strategy.NewSwing(tr.Cfg.Params())
	m.swing.ATROK = true

	m.swing.BuyStop = strategy.Level{Price: 47360.1, Pivot: pivot}
	tr.syncEntries(ctx, m)
	ex.take()
	m.price = 47365
	ex.fill(t, "BUY", 47400)
	if err := tr.syncPositions(ctx, false); err != nil {
		t.Fatal(err)
	}
	// stop 0.5% below, take profit 1% above, both reduce-only
	if got := fmt.Sprint(ex.take()); got != "[PLACE SELL 47163.0 0.004 reduceOnly PLACE SELL 47874.0 0.004 reduceOnly TP]" {
		t.Fatalf("calls %s", got)
	}
	if m.stop == nil || m.tp == nil {
		t.Fatalf("stop %v tp %v", m.stop, m.tp)
	}

	// +0.9%: no trailing, nothing to send
	m.price = 47830
	tr.liveTick(ctx, m)
	if c := ex.take(); len(c) != 0 || tr.pollSoon {
		t.Fatalf("calls %v poll %v", c, tr.pollSoon)
	}
	// the take profit fires: the position is gone, the stop is cancelled
	m.price = 47875
	tr.liveTick(ctx, m)
	if !tr.pollSoon {
		t.Fatal("crossing the take profit must ask for a poll")
	}
	ex.mu.Lock()
	delete(ex.positions, "BTCUSDT")
	delete(ex.algos, m.tp.ID)
	ex.mu.Unlock()
	tr.syncPositions(ctx, false)
	// the stop is cancelled; the fired take profit is already gone (-2011, fine)
	if got := fmt.Sprint(ex.take()); got != "[CANCEL 2 CANCEL 3]" {
		t.Fatalf("calls %s", got)
	}
	if m.swing.Pos != nil || m.stop != nil || m.tp != nil {
		t.Fatalf("pos %+v stop %+v tp %+v", m.swing.Pos, m.stop, m.tp)
	}
	if all := strings.Join(*logs, "\n"); !strings.Contains(all, "盈亏约 +1.90 USDT") {
		t.Fatalf("logs %s", all)
	}

	// restart with a saved position: both orders are taken over
	m.swing.Opened(strategy.Buy, 0.004, 47400, pivot, time.Now())
	tr.save()
	ex.mu.Lock()
	ex.positions["BTCUSDT"] = [2]float64{0.004, 47400}
	ex.algos[60] = url.Values{"symbol": {"BTCUSDT"}, "side": {"SELL"}, "type": {"STOP_MARKET"}, "triggerPrice": {"47163.0"}, "quantity": {"0.004"}, "reduceOnly": {"true"}, "clientAlgoId": {"gls-btcusdt-1"}}
	ex.algos[61] = url.Values{"symbol": {"BTCUSDT"}, "side": {"SELL"}, "type": {"TAKE_PROFIT_MARKET"}, "triggerPrice": {"47874.0"}, "quantity": {"0.004"}, "reduceOnly": {"true"}, "clientAlgoId": {"glt-btcusdt-1"}}
	ex.mu.Unlock()
	tr2, m2, _ := testTrader(t, srv)
	tr2.Cfg = tr.Cfg
	m2.swing, _ = strategy.NewSwing(tr.Cfg.Params())
	if err := tr2.setupAccountOrders(ctx); err != nil {
		t.Fatal(err)
	}
	m2.price = 47500
	tr2.syncPositions(ctx, true)
	if c := ex.take(); len(c) != 0 {
		t.Fatalf("calls %v", c)
	}
	if m2.stop == nil || m2.stop.ID != 60 || m2.tp == nil || m2.tp.ID != 61 {
		t.Fatalf("stop %+v tp %+v", m2.stop, m2.tp)
	}
}

// a fill pushed by the user data stream is applied at once; a REST answer
// right after it, which may lag behind, does not undo it
func TestPushedFill(t *testing.T) {
	ex, srv := newFake(t)
	tr, m, logs := testTrader(t, srv)
	ctx := context.Background()

	m.swing.BuyStop = strategy.Level{Price: 47360.1, Pivot: pivot}
	tr.syncEntries(ctx, m)
	ex.take()
	m.price = 47372
	at := time.Now().UTC()
	tr.onUserEvent(ctx, binance.UserEvent{Time: at, Positions: []binance.PositionUpdate{
		{Symbol: "BTCUSDT", Amount: 0.004, EntryPrice: 47370, Side: "BOTH"},
		{Symbol: "ETHUSDT", Amount: 1, EntryPrice: 2000, Side: "BOTH"}, // not traded: ignored
	}})
	if p := m.swing.Pos; p == nil || p.Entry != 47370 || p.Qty != 0.004 {
		t.Fatalf("position %+v logs %v", p, *logs)
	}
	if got := fmt.Sprint(ex.take()); got != "[PLACE SELL 47275.3 0.004 reduceOnly]" {
		t.Fatalf("calls %s", got)
	}
	if !strings.Contains(strings.Join(*logs, "\n"), "挂单成交 (推送)") {
		t.Fatalf("logs %v", *logs)
	}

	// the fake exchange has no position yet (REST lagging): ignored
	if err := tr.syncPositions(ctx, false); err != nil {
		t.Fatal(err)
	}
	if m.swing.Pos == nil || m.stop == nil {
		t.Fatal("a lagging REST answer closed the pushed position")
	}

	// an older update arriving late is ignored
	tr.onUserEvent(ctx, binance.UserEvent{Time: at.Add(-time.Second), Positions: []binance.PositionUpdate{
		{Symbol: "BTCUSDT", Amount: 0, Side: "BOTH"}}})
	if m.swing.Pos == nil {
		t.Fatal("stale update applied")
	}

	// the stop fires: pushed as a closed position
	stopID := m.stop.ID
	tr.onUserEvent(ctx, binance.UserEvent{Time: at.Add(time.Second), Positions: []binance.PositionUpdate{
		{Symbol: "BTCUSDT", Amount: 0, Side: "BOTH"}}})
	if m.swing.Pos != nil || m.stop != nil {
		t.Fatalf("pos %+v stop %+v", m.swing.Pos, m.stop)
	}
	if got := fmt.Sprint(ex.take()); got != fmt.Sprintf("[CANCEL %d]", stopID) {
		t.Fatalf("calls %s", got)
	}

	// a reconnect asks for a poll
	tr.onUserEvent(ctx, binance.UserEvent{Connected: true})
	if !tr.pollSoon {
		t.Fatal("reconnect must ask for a poll")
	}
}

func TestUserWS(t *testing.T) {
	c := defaultConfig()
	for ws, want := range map[string]string{
		"":                                       "wss://fstream.binance.com/private",
		"wss://fstream.binancefuture.com/market": "wss://fstream.binancefuture.com/private",
		"wss://example.com/":                     "wss://example.com/private",
	} {
		c.Binance.WS = ws
		if got := c.userWS(); got != want {
			t.Errorf("%q: %s", ws, got)
		}
	}
	c.Binance.UserWS = "wss://x/private"
	if c.userWS() != "wss://x/private" {
		t.Error("user_ws ignored")
	}
}

// the account's conditional orders are capped: a flat symbol places entries
// only while two places are free, so a fill always has room for its stop
// and take profit
func TestAlgoOrderCap(t *testing.T) {
	ex, srv := newFake(t)
	tr, a, logs := testTrader(t, srv)
	ctx := context.Background()
	tr.Cfg.MaxAlgoOrders = 5
	tr.Cfg.TakeProfit = 0.01
	newMarket := func(sym string) *market {
		sw, _ := strategy.NewSwing(tr.Cfg.Params())
		sw.ATROK = true
		m := &market{symbol: sym, swing: sw, price: 46000, info: a.info,
			bars: data.NewSeries(30*time.Minute, 100), trend: data.NewSeries(time.Hour, 100)}
		m.info.Symbol = sym
		tr.markets[sym] = m
		return m
	}
	a.swing, _ = strategy.NewSwing(tr.Cfg.Params())
	a.swing.ATROK = true
	b, c := newMarket("ETHUSDT"), newMarket("SOLUSDT")
	tr.Cfg.Symbols = []string{"BTCUSDT", "ETHUSDT", "SOLUSDT"}

	// one order placed by hand: 5 - 1 = 4 places, room for two symbols
	ex.mu.Lock()
	ex.algos[90] = url.Values{"symbol": {"BTCUSDT"}, "side": {"BUY"}, "triggerPrice": {"50000"}, "quantity": {"1"}, "clientAlgoId": {"manual"}}
	ex.mu.Unlock()
	if err := tr.syncOrders(ctx); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*market{a, b, c} {
		m.swing.BuyStop = strategy.Level{Price: 47360.1, Pivot: pivot}
		tr.syncEntries(ctx, m)
	}
	if a.entry[0] == nil || b.entry[0] == nil || c.entry[0] != nil || !c.noSlot {
		t.Fatalf("entries a %v b %v c %v", a.entry, b.entry, c.entry)
	}
	if s := tr.summary(); !strings.Contains(s, "名额剩 0/5") || !strings.Contains(s, "1 个品种有价位但名额不足") {
		t.Fatalf("summary %s", s)
	}

	// a fills: its stop and take profit fit in its two places
	a.price = 47372
	ex.fill(t, "BUY", 47370)
	ex.take()
	if err := tr.syncPositions(ctx, false); err != nil {
		t.Fatal(err)
	}
	if a.stop == nil || a.tp == nil {
		t.Fatalf("stop %v tp %v logs %v", a.stop, a.tp, *logs)
	}

	// b's level goes away: its place goes to c on the next bar
	b.swing.BuyStop = strategy.Level{}
	tr.syncEntries(ctx, b)
	tr.syncEntries(ctx, c)
	if b.entry[0] != nil || c.entry[0] == nil || c.noSlot {
		t.Fatalf("b %v c %v", b.entry, c.entry)
	}
}

func TestPositionLine(t *testing.T) {
	_, srv := newFake(t)
	tr, m, _ := testTrader(t, srv)
	if tr.positionLine() != "" {
		t.Fatal("no positions: no line")
	}
	m.swing.Opened(strategy.Buy, 0.004, 47370, pivot, time.Now())
	tr.positions = map[string]binance.Position{
		"BTCUSDT": {Symbol: "BTCUSDT", Amount: 0.004, UnrealizedPnL: -1.2},
		"STXUSDT": {Symbol: "STXUSDT", Amount: 4786, UnrealizedPnL: 7.614},
	}
	got := tr.positionLine()
	want := "持仓 2 个，浮动盈亏合计 +6.41 USDT | STXUSDT 多 +7.61 (程序未管理) | BTCUSDT 多 -1.20"
	if got != want {
		t.Fatalf("%s", got)
	}
}

func TestEntryUSDT(t *testing.T) {
	tr := &Trader{Cfg: defaultConfig()}
	tr.Cfg.OrderUSDT, tr.Cfg.StopLoss = 1000, 0.002
	for _, c := range []struct{ risk, price, stop, want float64 }{
		{0, 100, 99, 1000},     // no risk_usdt: order_usdt
		{5, 100, 99, 500},      // 5 / 1%
		{5, 100, 101, 500},     // a short's stop
		{5, 100, 99.9, 1000},   // 5000, capped at order_usdt
		{1, 100, 0, 500},       // no stop: stop_loss 0.2%
		{5, 100, 99.999, 1000}, // tiny stop: capped
	} {
		tr.Cfg.RiskUSDT = c.risk
		if got := tr.entryUSDT(c.price, c.stop); math.Abs(got-c.want) > 1e-6 {
			t.Errorf("risk %g price %g stop %g: %g, want %g", c.risk, c.price, c.stop, got, c.want)
		}
	}
}

func TestChanEntryRiskAndStructuralStop(t *testing.T) {
	ex, srv := newFake(t)
	tr, m, logs := testTrader(t, srv)
	tr.Cfg.OrderUSDT, tr.Cfg.RiskUSDT, tr.Cfg.OrderPrefix = 1000, 5, "gc"
	ctx := context.Background()

	// stop 1% below the trigger: 500 USDT
	m.swing.BuyStop = strategy.Level{Price: 47000, Pivot: pivot, Stop: 46530}
	tr.syncEntries(ctx, m)
	if got := fmt.Sprint(ex.take()); got != "[PLACE BUY 47000.0 0.010]" {
		t.Fatalf("calls %s logs %v", got, *logs)
	}
	for _, o := range ex.algos {
		if !strings.HasPrefix(o.Get("clientAlgoId"), "gce-") {
			t.Errorf("client id %q", o.Get("clientAlgoId"))
		}
	}
	// same trigger, wider stop: placed again with the smaller size
	m.swing.BuyStop.Stop = 46060 // 2% → 250 USDT
	tr.syncEntries(ctx, m)
	if got := fmt.Sprint(ex.take()); !strings.HasPrefix(got, "[CANCEL") || !strings.HasSuffix(got, "PLACE BUY 47000.0 0.005]") {
		t.Fatalf("calls %s", got)
	}

	// filled: the position gets the structural stop, not stop_loss
	m.price = 47020
	tr.onUserEvent(ctx, binance.UserEvent{Time: time.Now().UTC(), Positions: []binance.PositionUpdate{
		{Symbol: "BTCUSDT", Amount: 0.005, EntryPrice: 47010, Side: "BOTH"}}})
	if p := m.swing.Pos; p == nil || p.Stop != 46060 || p.Initial != 46060 {
		t.Fatalf("position %+v logs %v", m.swing.Pos, *logs)
	}
	if got := fmt.Sprint(ex.take()); got != "[PLACE SELL 46060.0 0.005 reduceOnly]" {
		t.Fatalf("calls %s", got)
	}
	if o := ex.algos[m.stop.ID]; !strings.HasPrefix(o.Get("clientAlgoId"), "gcs-") {
		t.Errorf("stop client id %q", o.Get("clientAlgoId"))
	}
	// another instance's orders are not ours
	if tr.ours(binance.AlgoOrder{Symbol: "BTCUSDT", ClientAlgoID: "gls-btcusdt-1"}) ||
		!tr.ours(binance.AlgoOrder{Symbol: "BTCUSDT", ClientAlgoID: "gcs-btcusdt-1"}) {
		t.Error("ours does not follow order_prefix")
	}
}

func TestLoadChanConfig(t *testing.T) {
	c, err := LoadConfig("../config/chan.yaml")
	if err != nil {
		t.Fatal(err)
	}
	p := c.Params()
	if c.Strategy != "chan" || p.Mode != "chan" || c.OrderPrefix != "gc" ||
		p.Chan.MinGap != 4 || !p.Chan.Trend || c.StateFile == "var/swing-state.json" {
		t.Errorf("config %+v params %+v", c, p)
	}
	s, err := LoadConfig("../config/swing.yaml")
	if err != nil || s.Params().Mode != "swing" || s.OrderPrefix != "gl" {
		t.Errorf("swing config: %v %+v", err, s.Params())
	}
}
