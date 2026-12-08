package trader

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"goldline/binance"
	"goldline/strategy"
)

// Live order management, after the MetaTrader EA:
//
//	EA                                   here (Binance algo orders)
//	ORDER_TYPE_BUY_STOP / SELL_STOP      STOP_MARKET entry at the swing level
//	TRADE_ACTION_MODIFY (new swing)      cancel and place again
//	TRADE_ACTION_REMOVE (broken level)   cancel
//	sl attached to the pending order     reduce-only STOP_MARKET placed once the entry fills
//	TRADE_ACTION_SLTP (trailing)         place the new stop, then cancel the old one
//	(no take profit in the EA)           reduce-only TAKE_PROFIT_MARKET placed with the stop
//	OnDeinit: remove pending orders      on exit: cancel entries, keep stops and take profits
//
// Fills are pushed by the user data stream (ACCOUNT_UPDATE) and, as a safety
// net, also found by polling the positions (every 2 s, and right away when a
// trade crosses an order's trigger or the stream reconnects).

// Binance error codes.
const (
	errUnknownOrder     = -2011 // cancel: the order is no longer open
	errWouldTrigger     = -2021 // the price is already past the trigger
	errReduceOnlyReject = -2022 // nothing to reduce: the position is gone
)

// setupAccount checks the account, applies the leverage, restores the state
// file and takes over (or cancels) the program's orders left on the exchange.
func (t *Trader) setupAccount(ctx context.Context) error {
	hedge, err := t.client.HedgeMode(ctx)
	if err != nil {
		return fmt.Errorf("account: %w", err)
	}
	if hedge {
		return errors.New("账户是双向持仓模式，本程序只支持单向持仓: 在币安合约设置里改为单向持仓")
	}
	if t.Cfg.Leverage > 0 {
		for _, sym := range t.Cfg.Symbols {
			if err := t.client.SetLeverage(ctx, sym, t.Cfg.Leverage); err != nil {
				return fmt.Errorf("%s leverage: %w", sym, err)
			}
		}
		t.logf("杠杆已设为 %dx", t.Cfg.Leverage)
	}
	return t.setupAccountOrders(ctx)
}

// setupAccountOrders restores the state file and takes over (or cancels) the
// program's orders left on the exchange by a previous run.
func (t *Trader) setupAccountOrders(ctx context.Context) error {
	saved, err := t.loadState()
	if err != nil {
		return err
	}
	for sym, s := range saved {
		if m := t.markets[sym]; m != nil {
			m.swing.UsedHigh, m.swing.UsedLow = s.UsedHigh, s.UsedLow
			m.swing.Pos = s.Position
			if p := s.Position; p != nil && !t.meanRev() { // the take profit follows the current config
				p.Target = m.swing.TargetFor(p.Side, p.Entry)
			}
		}
	}

	// the program's orders from a previous run: keep the stop and the take
	// profit of a position it still manages, cancel the rest (entries are
	// placed again from the fresh bars)
	open, err := t.client.OpenAlgoOrders(ctx)
	if err != nil {
		return fmt.Errorf("open orders: %w", err)
	}
	t.countForeign(open)
	cancelled := 0
	for _, o := range open {
		m := t.markets[o.Symbol]
		if !t.ours(o) {
			continue
		}
		pos := m.swing.Pos
		closing := pos != nil && o.ReduceOnly && o.Side == orderSide(-pos.Side)
		if closing && o.OrderType == "TAKE_PROFIT_MARKET" {
			if _, trig := m.info.Price(pos.Target); m.tp == nil && pos.Target > 0 && trig == o.TriggerPrice {
				m.tp = &order{ID: o.AlgoID, Trigger: o.TriggerPrice, Qty: o.Quantity, Placed: time.Now()}
				continue
			}
		} else if closing && m.stop == nil {
			m.stop = &order{ID: o.AlgoID, Trigger: o.TriggerPrice, Qty: o.Quantity, Placed: time.Now()}
			if pos.Side == strategy.Buy { // the order may have trailed further than the saved state
				pos.Stop = math.Max(pos.Stop, o.TriggerPrice)
			} else {
				pos.Stop = math.Min(pos.Stop, o.TriggerPrice)
			}
			continue
		}
		if err := t.cancel(ctx, o.AlgoID); err != nil {
			return fmt.Errorf("cancel %s order %d: %w", o.Symbol, o.AlgoID, err)
		}
		cancelled++
	}
	if cancelled > 0 {
		t.logf("撤掉上次运行留下的 %d 张挂单，按最新 K 线重新挂", cancelled)
	}
	if t.meanRev() {
		return t.cancelOurLimits(ctx)
	}
	return nil
}

// Binance caps the open conditional orders of the whole account
// (max_algo_orders). Each symbol that has orders keeps room for two: its two
// entries while flat, its stop and take profit once one fills (the other
// entry is cancelled first). A flat symbol only places entries while two
// places are free, so a fill always finds room for its stop.
const slotsPerSymbol = 2

func (m *market) holdsSlots() bool {
	return m.swing.Pos != nil || m.entry[0] != nil || m.entry[1] != nil || m.stop != nil || m.tp != nil
}

// slotsFree is the room left for conditional orders.
func (t *Trader) slotsFree() int {
	used := t.foreignAlgo
	for _, m := range t.markets {
		if t.meanRev() { // the entries and the stop (the take profit is a limit)
			for _, o := range m.entry {
				if o != nil && !o.Limit {
					used++
				}
			}
			if m.swing.Pos != nil || m.stop != nil {
				used++
			}
			continue
		}
		if m.holdsSlots() {
			used += slotsPerSymbol
		}
	}
	return t.Cfg.MaxAlgoOrders - used
}

// ours reports whether o is one of the program's orders.
func (t *Trader) ours(o binance.AlgoOrder) bool {
	if t.markets[o.Symbol] == nil {
		return false
	}
	for _, k := range []string{"e-", "s-", "t-"} {
		if strings.HasPrefix(o.ClientAlgoID, t.prefix()+k) {
			return true
		}
	}
	return false
}

// countForeign counts the open conditional orders that are not the
// program's (placed by hand, or by another program): they use up the cap too.
func (t *Trader) countForeign(open []binance.AlgoOrder) {
	n := 0
	for _, o := range open {
		if !t.ours(o) {
			n++
		}
	}
	if n != t.foreignAlgo && n > 0 {
		t.logf("账户里有 %d 张不是本程序的条件单，占用条件单名额 (上限 %d)", n, t.Cfg.MaxAlgoOrders)
	}
	t.foreignAlgo = n
}

// cancel cancels an algo order; one that is no longer open is not an error.
func (t *Trader) cancel(ctx context.Context, id int64) error {
	err := t.client.CancelAlgo(ctx, id)
	if binance.Code(err) == errUnknownOrder {
		return nil
	}
	return err
}

// syncEntries makes the entry orders on the exchange match the strategy's
// armed levels.
func (t *Trader) syncEntries(ctx context.Context, m *market) {
	if !t.Live || !t.started {
		return
	}
	m.noSlot = false
	var want [2]strategy.Level
	switch {
	case m.blocked != "" || m.swing.Pos != nil || t.Cfg.resting(time.Now()):
		// no entries
	case t.meanRev():
		if m.swing.ATROK { // levels already gated by the portfolio limits
			want = [2]strategy.Level{m.swing.BuyStop, m.swing.SellStop}
		}
		// room for the entries not placed yet, plus the stop a fill needs
		need := 1
		for i, w := range want {
			if w.Armed() && m.entry[i] == nil {
				need++
			}
		}
		if need > 1 && t.slotsFree() < need {
			m.noSlot = true
			want = [2]strategy.Level{}
		}
	case !m.swing.ATROK:
		return // like the EA: outside the ATR band orders are left as they are
	default:
		want = [2]strategy.Level{m.swing.BuyStop, m.swing.SellStop}
		if (want[0].Armed() || want[1].Armed()) && !m.holdsSlots() && t.slotsFree() < slotsPerSymbol {
			m.noSlot = true // no room under the cap: try again next bar
			return
		}
	}
	for i, side := range bothSides {
		t.syncEntry(ctx, m, side, want[i])
	}
}

func (t *Trader) syncEntry(ctx context.Context, m *market, side strategy.Side, want strategy.Level) {
	if t.meanRev() {
		t.syncTouchEntry(ctx, m, side, want)
		return
	}
	i := sideIndex(side)
	cur := m.entry[i]
	if !want.Armed() {
		if cur != nil {
			t.cancelEntry(ctx, m, side, "价位取消")
		}
		return
	}
	trigStr, trig := m.info.Price(want.Price)
	if cur != nil && cur.Trigger == trig && cur.Stop == want.Stop {
		return
	}
	// a buy stop must be above the price, a sell stop below it
	if (side == strategy.Buy && trig <= m.price) || (side == strategy.Sell && trig >= m.price) {
		if cur != nil {
			t.cancelEntry(ctx, m, side, "价格已越过新价位")
		}
		return
	}
	qtyStr, qty, err := m.info.Quantity(t.entryUSDT(trig, want.Stop), trig)
	if err != nil {
		t.logf("%s 不挂%s单: %v", m.symbol, sideName(side), err)
		if cur != nil {
			t.cancelEntry(ctx, m, side, "下单量不足")
		}
		return
	}
	if cur != nil {
		if !t.cancelEntry(ctx, m, side, "") {
			return // gone (maybe filled) or not cancelled: look again next bar
		}
	}
	o, err := t.client.StopMarket(ctx, m.symbol, orderSide(side), qtyStr, trigStr, false, t.cid("e", m.symbol))
	if err != nil {
		if binance.Code(err) == errWouldTrigger {
			t.logf("%s %s单 %s 已被价格越过，不挂", m.symbol, sideName(side), trigStr)
		} else {
			t.logf("%s 挂%s单失败 (%s @ %s): %v", m.symbol, sideName(side), qtyStr, trigStr, err)
		}
		return
	}
	m.entry[i] = &order{ID: o.AlgoID, Trigger: trig, Qty: qty, Pivot: want.Pivot, Stop: want.Stop, Placed: time.Now()}
	verb := "挂"
	if cur != nil {
		verb = "改"
	}
	t.logf("%s %s%s单 %s STOP_MARKET 触发价 %s 数量 %s (约 %.2f USDT)", m.symbol, verb, sideName(side), orderSide(side), trigStr, qtyStr, qty*trig)
}

// cancelEntry cancels the entry order of side. It reports whether the order
// is known to be gone without having filled; when Binance no longer has it
// (it may just have triggered) the positions are checked first.
func (t *Trader) cancelEntry(ctx context.Context, m *market, side strategy.Side, why string) bool {
	i := sideIndex(side)
	o := m.entry[i]
	if o == nil {
		return true
	}
	err := t.cancelRaw(ctx, m, o)
	switch {
	case binance.Code(err) == errUnknownOrder:
		t.pollSoon = true // keep the reference: the poll tells a fill from a cancel
		return false
	case err != nil:
		t.logf("%s 撤%s单失败: %v", m.symbol, sideName(side), err)
		return false
	}
	m.entry[i] = nil
	if why != "" {
		t.logf("%s 撤%s单 (触发价 %g): %s", m.symbol, sideName(side), o.Trigger, why)
	}
	return true
}

func (t *Trader) cancelEntries(ctx context.Context, m *market, why string) {
	for _, side := range bothSides {
		if m.entry[sideIndex(side)] != nil {
			t.cancelEntry(ctx, m, side, why)
		}
	}
}

func (t *Trader) cancelAllEntries(ctx context.Context) {
	n := 0
	for _, m := range t.markets {
		for _, side := range bothSides {
			if o := m.entry[sideIndex(side)]; o != nil && t.cancelOrder(ctx, m, o) == nil {
				m.entry[sideIndex(side)] = nil
				n++
			}
		}
	}
	if n > 0 {
		t.logf("退出: 撤掉 %d 张入场挂单，止损/止盈单保留在交易所", n)
	}
}

// syncPositions compares the exchange's positions with what the program
// holds: a new position on a side with an entry order is that order's fill, a
// vanished one was stopped out (or closed by hand). A position the program did
// not open is left alone and its symbol paused until it is gone, since a
// one-way account holds a single position per symbol.
func (t *Trader) syncPositions(ctx context.Context, startup bool) error {
	asked := time.Now()
	positions, err := t.client.Positions(ctx)
	t.lastPoll, t.pollSoon = time.Now(), false
	if err != nil {
		return err
	}
	t.positions = positions
	for _, sym := range t.Cfg.Symbols {
		m := t.markets[sym]
		// a pushed update shortly before (or while) the request went out is
		// at least as recent as the REST answer, which may lag behind it
		if !m.pushedAt.IsZero() && m.pushedAt.After(asked.Add(-pushGrace)) {
			continue
		}
		ex, has := positions[sym]
		t.syncSymbol(ctx, m, ex, has, startup, "查询")
	}
	return nil
}

// pushGrace is how long a pushed position update takes precedence over the
// REST positions.
const pushGrace = 3 * time.Second

// onUserEvent applies an event of the user data stream.
func (t *Trader) onUserEvent(ctx context.Context, ev binance.UserEvent) {
	if ev.Connected {
		t.pollSoon = true // events may have been missed while disconnected
		return
	}
	for _, p := range ev.Positions {
		m := t.markets[p.Symbol]
		if m == nil || p.Side != "BOTH" {
			continue
		}
		if ev.Time.Before(m.pushedTime) {
			continue // older than an update already applied
		}
		m.pushedTime, m.pushedAt = ev.Time, time.Now()
		ex := binance.Position{Symbol: p.Symbol, Amount: p.Amount, EntryPrice: p.EntryPrice}
		t.syncSymbol(ctx, m, ex, p.Amount != 0, false, "推送")
	}
}

// syncSymbol compares the exchange's position of m (has: there is one) with
// what the program holds. via names the source, for the log.
func (t *Trader) syncSymbol(ctx context.Context, m *market, ex binance.Position, has, startup bool, via string) {
	sym := m.symbol
	exSide := strategy.Buy
	if ex.Amount < 0 {
		exSide = strategy.Sell
	}
	if pos := m.swing.Pos; pos != nil && has && pos.Side != exSide {
		t.onClosed(ctx, m, "持仓方向与交易所不符")
	}
	pos := m.swing.Pos
	switch {
	case has && pos != nil:
		if q := math.Abs(ex.Amount); q != pos.Qty {
			t.logf("%s 持仓数量 %g → %g (以交易所为准，%s)", sym, pos.Qty, q, via)
			pos.Qty = q
			t.dirty = true
			t.placeStop(ctx, m)
			t.placeTP(ctx, m)
		}
		if startup {
			t.logf("%s 接管持仓: %s %g @ %g, 止损 %.6g", sym, sideName(pos.Side), pos.Qty, pos.Entry, pos.Stop)
			if m.stop == nil {
				t.placeStop(ctx, m)
			}
			if m.tp == nil {
				t.placeTP(ctx, m)
			}
		}
		m.blocked = ""

	case has: // a position without a record
		if o := m.entry[sideIndex(exSide)]; o != nil {
			m.entry[sideIndex(exSide)] = nil
			m.swing.OpenedAt(exSide, math.Abs(ex.Amount), ex.EntryPrice, strategy.Level{Pivot: o.Pivot, Stop: o.Stop, Target: o.Target}, time.Now())
			t.dirty = true
			t.logf("%s 挂单成交 (%s): 开%s %g @ %g (触发价 %g)", sym, via, sideName(exSide), math.Abs(ex.Amount), ex.EntryPrice, o.Trigger)
			t.cancelEntries(ctx, m, "已有持仓")
			t.placeStop(ctx, m)
			t.placeTP(ctx, m)
			return
		}
		reason := fmt.Sprintf("交易所上有不是本程序开的持仓 %g @ %g", ex.Amount, ex.EntryPrice)
		if m.blocked != reason {
			t.logf("%s %s: 不会动它，也暂停这个品种的交易，直到它被平掉", sym, reason)
			m.blocked = reason
			t.cancelEntries(ctx, m, "暂停")
		}

	case pos != nil:
		t.onClosed(ctx, m, "止损/止盈单成交或被手动平仓，"+via)

	case m.blocked != "":
		t.logf("%s 外部持仓已平，恢复交易 (下一根 K 线挂单)", sym)
		m.blocked = ""
	}
}

// onClosed forgets the position and its stop and take-profit orders.
func (t *Trader) onClosed(ctx context.Context, m *market, why string) {
	pos := m.swing.Pos
	exit := m.price
	for _, o := range []*order{m.stop, m.tp} { // the order that probably fired
		if o != nil && math.Abs(m.price-o.Trigger) < 0.005*m.price {
			exit = o.Trigger
		}
	}
	pnl := (exit - pos.Entry) * pos.Qty * float64(pos.Side)
	t.logf("%s 持仓已平 (%s): %s %g，开仓 %g，约 %g 平出，盈亏约 %+.2f USDT (未计手续费，以交易所为准)",
		m.symbol, why, sideName(pos.Side), pos.Qty, pos.Entry, exit, pnl)
	defer t.recordExit(ctx, pnl)
	if m.stop != nil {
		if err := t.cancel(ctx, m.stop.ID); err != nil {
			t.logf("%s 撤止损单失败: %v", m.symbol, err)
		}
		m.stop = nil
	}
	if m.tp != nil {
		if err := t.cancelOrder(ctx, m, m.tp); err != nil {
			t.logf("%s 撤止盈单失败: %v", m.symbol, err)
		}
		m.tp = nil
	}
	m.swing.Closed()
	t.dirty = true
}

// placeStop puts the stop order of the position at its current stop price,
// replacing the previous one only once the new one is in place.
func (t *Trader) placeStop(ctx context.Context, m *market) {
	pos := m.swing.Pos
	if pos == nil {
		return
	}
	trigStr, trig := m.info.Price(pos.Stop)
	if (pos.Side == strategy.Buy && m.price > 0 && m.price <= trig) || (pos.Side == strategy.Sell && m.price >= trig) {
		t.marketClose(ctx, m, fmt.Sprintf("价格 %g 已越过止损 %s", m.price, trigStr))
		return
	}
	qtyStr, _ := binance.FloorToStep(pos.Qty, m.info.StepSize)
	o, err := t.client.StopMarket(ctx, m.symbol, orderSide(-pos.Side), qtyStr, trigStr, true, t.cid("s", m.symbol))
	if err != nil {
		if binance.Code(err) == errWouldTrigger {
			t.marketClose(ctx, m, "止损价已被越过")
			return
		}
		t.logf("%s 挂止损单失败，5 秒后重试: %v", m.symbol, err)
		m.retryAt = time.Now().Add(5 * time.Second)
		return
	}
	old := m.stop
	m.stop = &order{ID: o.AlgoID, Trigger: trig, Qty: pos.Qty, Placed: time.Now()}
	m.stopAt = time.Now()
	if old == nil {
		t.logf("%s 挂止损单 %s STOP_MARKET 触发价 %s 数量 %s (只减仓)", m.symbol, orderSide(-pos.Side), trigStr, qtyStr)
		return
	}
	if old.Trigger != trig {
		t.logf("%s 追踪止损 %g → %s", m.symbol, old.Trigger, trigStr)
	}
	if err := t.cancel(ctx, old.ID); err != nil {
		t.logf("%s 撤旧止损单失败 (两张止损单都只减仓，不会多平): %v", m.symbol, err)
	}
}

// placeTP puts the take-profit order of the position at its target, replacing
// the previous one only once the new one is in place. Nothing when the config
// has no take profit.
func (t *Trader) placeTP(ctx context.Context, m *market) {
	if t.meanRev() {
		t.placeLimitTP(ctx, m)
		return
	}
	pos := m.swing.Pos
	if pos == nil || pos.Target <= 0 {
		return
	}
	trigStr, trig := m.info.Price(pos.Target)
	if m.price > 0 && float64(pos.Side)*(m.price-trig) >= 0 {
		t.marketClose(ctx, m, fmt.Sprintf("价格 %g 已到止盈 %s", m.price, trigStr))
		return
	}
	qtyStr, _ := binance.FloorToStep(pos.Qty, m.info.StepSize)
	o, err := t.client.TakeProfitMarket(ctx, m.symbol, orderSide(-pos.Side), qtyStr, trigStr, true, t.cid("t", m.symbol))
	if err != nil {
		if binance.Code(err) == errWouldTrigger {
			t.marketClose(ctx, m, "止盈价已被越过")
			return
		}
		t.logf("%s 挂止盈单失败，5 秒后重试: %v", m.symbol, err)
		m.retryAt = time.Now().Add(5 * time.Second)
		return
	}
	old := m.tp
	m.tp = &order{ID: o.AlgoID, Trigger: trig, Qty: pos.Qty, Placed: time.Now()}
	if old == nil {
		t.logf("%s 挂止盈单 %s TAKE_PROFIT_MARKET 触发价 %s 数量 %s (只减仓)", m.symbol, orderSide(-pos.Side), trigStr, qtyStr)
		return
	}
	if err := t.cancel(ctx, old.ID); err != nil {
		t.logf("%s 撤旧止盈单失败 (都只减仓，不会多平): %v", m.symbol, err)
	}
}

// marketClose closes the position at market, when its stop can no longer be
// placed because the price is already past it.
func (t *Trader) marketClose(ctx context.Context, m *market, why string) {
	pos := m.swing.Pos
	if time.Now().Before(m.retryAt) {
		return
	}
	qtyStr, _ := binance.FloorToStep(pos.Qty, m.info.StepSize)
	o, err := t.client.MarketOrder(ctx, m.symbol, orderSide(-pos.Side), qtyStr, true, t.cid("c", m.symbol))
	switch {
	case binance.Code(err) == errReduceOnlyReject:
		t.onClosed(ctx, m, "交易所上已没有持仓")
		return
	case err != nil:
		t.logf("%s 市价平仓失败，3 秒后重试 (%s): %v", m.symbol, why, err)
		m.retryAt = time.Now().Add(3 * time.Second)
		return
	}
	if o.AvgPrice > 0 {
		m.price = o.AvgPrice
	}
	t.onClosed(ctx, m, "市价平仓: "+why)
}

// liveTick trails the stop with the trade price and asks for a position check
// when the price crosses one of the program's triggers.
func (t *Trader) liveTick(ctx context.Context, m *market) {
	if m.blocked != "" {
		return
	}
	pos := m.swing.Pos
	if pos == nil {
		for _, side := range bothSides {
			o := m.entry[sideIndex(side)]
			if o == nil {
				continue
			}
			dir := float64(side) // a stop entry fills when the price reaches it from below (buy)
			if o.Limit || t.meanRev() {
				dir = -dir // a limit or meanrev buy from above
			}
			if dir*(m.price-o.Trigger) >= 0 {
				t.pollSoon = true
			}
		}
		return
	}
	if m.swing.ExitNow != "" {
		return // closed at market (everySecond retries)
	}
	if _, crossed := m.swing.OnPrice(m.price, false); crossed {
		t.pollSoon = true // the stop or take-profit order should be firing
		return
	}
	if m.stop == nil || time.Since(m.stopAt) < t.Cfg.TrailInterval {
		return
	}
	step := t.Cfg.TrailStep * m.price
	if (pos.Side == strategy.Buy && pos.Stop-m.stop.Trigger >= step) ||
		(pos.Side == strategy.Sell && m.stop.Trigger-pos.Stop >= step) {
		t.dirty = true
		t.placeStop(ctx, m)
	}
}

// syncOrders notices orders that left the exchange without the program: an
// entry cancelled by hand (it is forgotten) or a stop or take profit that is
// gone while the position is still open (it is placed again).
func (t *Trader) syncOrders(ctx context.Context) error {
	snapshot := time.Now()
	open, err := t.client.OpenAlgoOrders(ctx)
	if err != nil {
		return err
	}
	isOpenAlgo := map[int64]bool{}
	for _, o := range open {
		isOpenAlgo[o.AlgoID] = true
	}
	isOpenLimit := map[int64]bool{}
	if t.meanRev() {
		limits, err := t.client.OpenOrders(ctx)
		if err != nil {
			return err
		}
		for _, o := range limits {
			isOpenLimit[o.OrderID] = true
		}
	}
	isOpen := func(o *order) bool {
		if o.Limit {
			return isOpenLimit[o.ID]
		}
		return isOpenAlgo[o.ID]
	}
	t.countForeign(open)
	// fills first, so that a triggered entry is not taken for a cancelled one
	if err := t.syncPositions(ctx, false); err != nil {
		return err
	}
	for _, m := range t.markets {
		for _, side := range bothSides {
			if o := m.entry[sideIndex(side)]; o != nil && o.Placed.Before(snapshot) && !isOpen(o) {
				t.logf("%s %s单 (触发价 %g) 已不在交易所 (被手动撤销或触发后未成交)", m.symbol, sideName(side), o.Trigger)
				m.entry[sideIndex(side)] = nil
			}
		}
		if o := m.stop; o != nil && m.swing.Pos != nil && o.Placed.Before(snapshot) && !isOpen(o) {
			t.logf("%s 止损单已不在交易所，重新挂", m.symbol)
			m.stop = nil
			t.placeStop(ctx, m)
		}
		if o := m.tp; o != nil && m.swing.Pos != nil && o.Placed.Before(snapshot) && !isOpen(o) {
			t.logf("%s 止盈单已不在交易所，重新挂", m.symbol)
			m.tp = nil
			t.placeTP(ctx, m)
		}
	}
	return nil
}
