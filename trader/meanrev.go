package trader

import (
	"context"
	"fmt"
	"strings"
	"time"

	"goldline/binance"
	"goldline/strategy"
)

// strategy: meanrev uses these order types:
//
//	entry        TAKE_PROFIT_MARKET at the band: a market order (taker) as
//	             soon as the price touches it, moved at every bar
//	take profit  post-only reduce-only LIMIT at the middle band, moved with it
//	stop         reduce-only STOP_MARKET, as in the other strategies
//	time stop /  market order at the bar close
//	range break
//
// The entries and the stop are conditional orders and count against their
// cap; the take profit is a regular order. On top of the strategy the trader
// keeps portfolio limits (gate): at most max_per_side positions plus resting
// entries per side, no entries against a sharp BTC move, and none after
// daily_max_losses losing exits in a UTC day.

func (t *Trader) meanRev() bool { return t.Cfg.Strategy == "meanrev" }

// gate drops the levels of m that the portfolio limits do not allow.
func (t *Trader) gate(m *market) {
	sw := m.swing
	drop := func(side strategy.Side) {
		if side == strategy.Buy {
			sw.BuyStop = strategy.Level{}
		} else {
			sw.SellStop = strategy.Level{}
		}
	}
	if m.excluded != "" || t.halted() {
		drop(strategy.Buy)
		drop(strategy.Sell)
		return
	}
	if t.btcBlock != 0 {
		drop(t.btcBlock)
	}
	for _, side := range bothSides {
		if t.sideCount(side, m) >= t.Cfg.MeanRev.MaxPerSide {
			drop(side)
		}
	}
}

// sideCount counts the positions of side and the entries of side resting on
// other symbols than except (live: the orders on the exchange, dry run: the
// armed levels).
func (t *Trader) sideCount(side strategy.Side, except *market) int {
	n := 0
	for _, o := range t.markets {
		if p := o.swing.Pos; p != nil {
			if p.Side == side {
				n++
			}
			continue
		}
		if o == except {
			continue
		}
		if t.Live {
			if o.entry[sideIndex(side)] != nil {
				n++
			}
		} else if (side == strategy.Buy && o.swing.BuyStop.Armed()) || (side == strategy.Sell && o.swing.SellStop.Armed()) {
			n++
		}
	}
	return n
}

// updateBTC follows btc_symbol: a move of btc_move over btc_bars closed bars,
// or within the current bar, pauses the entries against it on every symbol.
func (t *Trader) updateBTC(ctx context.Context, m *market) {
	mr := t.Cfg.MeanRev
	if !t.meanRev() || mr.BTCSymbol == "" || m.symbol != mr.BTCSymbol || mr.BTCMove <= 0 {
		return
	}
	bars := m.bars.Closed()
	n := len(bars)
	if n <= mr.BTCBars || m.price <= 0 {
		return
	}
	barMove := bars[n-1].Close/bars[n-1-mr.BTCBars].Close - 1
	tickMove := m.price/bars[n-1].Close - 1
	var block strategy.Side
	switch {
	case barMove <= -mr.BTCMove || tickMove <= -mr.BTCMove:
		block = strategy.Buy // falling: no buy limits under a falling knife
	case barMove >= mr.BTCMove || tickMove >= mr.BTCMove:
		block = strategy.Sell
	}
	if block == t.btcBlock {
		return
	}
	t.btcBlock = block
	if block == 0 {
		t.logf("%s 恢复平稳，下一根 K 线起恢复挂单", mr.BTCSymbol)
		return
	}
	dir := "急跌"
	if block == strategy.Sell {
		dir = "急涨"
	}
	t.logf("%s %s (%d 根 K 线 %+.2f%%，本根 %+.2f%%)，暂停所有品种的%s单", mr.BTCSymbol, dir, mr.BTCBars, barMove*100, tickMove*100, sideName(block))
	t.regate(ctx)
}

// regate applies the portfolio limits to every symbol at once.
func (t *Trader) regate(ctx context.Context) {
	for _, sym := range t.Cfg.Symbols {
		mk := t.markets[sym]
		t.gate(mk)
		if t.Live && t.started {
			t.syncEntries(ctx, mk)
		}
	}
}

func utcDay(at time.Time) string { return at.UTC().Format("2006-01-02") }

// halted reports whether daily_max_losses is reached today.
func (t *Trader) halted() bool {
	limit := t.Cfg.MeanRev.DailyMaxLosses
	return t.meanRev() && limit > 0 && t.lossDay == utcDay(time.Now()) && t.losses >= limit
}

// recordExit counts a losing exit towards daily_max_losses.
func (t *Trader) recordExit(ctx context.Context, pnl float64) {
	if !t.meanRev() || pnl >= 0 {
		return
	}
	if day := utcDay(time.Now()); day != t.lossDay {
		t.lossDay, t.losses = day, 0
	}
	t.losses++
	if t.halted() {
		t.logf("今天 (UTC) 已亏损平仓 %d 次，达到 daily_max_losses，到 UTC 0 点前不再开新仓 (已有持仓照常管理)", t.losses)
		t.regate(ctx)
	}
}

// cancelOrder cancels one of the program's orders, a limit or an algo
// order; one that is no longer open is not an error.
func (t *Trader) cancelOrder(ctx context.Context, m *market, o *order) error {
	err := t.cancelRaw(ctx, m, o)
	if binance.Code(err) == errUnknownOrder {
		return nil
	}
	return err
}

func (t *Trader) cancelRaw(ctx context.Context, m *market, o *order) error {
	if o.Limit {
		return t.client.CancelOrder(ctx, m.symbol, o.ID)
	}
	return t.client.CancelAlgo(ctx, o.ID)
}

// syncTouchEntry makes the entry of side match want: a TAKE_PROFIT_MARKET
// conditional order at the level, i.e. a market order (taker) sent as soon as
// the price touches it (a buy from above, a sell from below). It fills in full
// at once, where a resting limit was often only partly filled.
func (t *Trader) syncTouchEntry(ctx context.Context, m *market, side strategy.Side, want strategy.Level) {
	i := sideIndex(side)
	cur := m.entry[i]
	if !want.Armed() {
		if cur != nil {
			t.cancelEntry(ctx, m, side, "价位取消")
		}
		return
	}
	trigStr, trig := m.info.Price(want.Price)
	if cur != nil && cur.Trigger == trig {
		cur.Stop, cur.Target = want.Stop, want.Target // applied at the fill, the order stays
		return
	}
	// a buy must trigger below the price and a sell above it, or it fires at once
	if float64(side)*(m.price-trig) <= 0 {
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
	if cur != nil && !t.cancelEntry(ctx, m, side, "") {
		return // gone (maybe filled) or not cancelled: look again next bar
	}
	o, err := t.client.TakeProfitMarket(ctx, m.symbol, orderSide(side), qtyStr, trigStr, false, t.cid("e", m.symbol))
	if err != nil {
		if binance.Code(err) == errWouldTrigger {
			t.logf("%s %s单 %s 已被价格越过，不挂", m.symbol, sideName(side), trigStr)
		} else {
			t.logf("%s 挂%s单失败 (%s @ %s): %v", m.symbol, sideName(side), qtyStr, trigStr, err)
		}
		return
	}
	m.entry[i] = &order{ID: o.AlgoID, Trigger: trig, Qty: qty, Pivot: want.Pivot, Stop: want.Stop, Target: want.Target, Placed: time.Now()}
	verb := "挂"
	if cur != nil {
		verb = "改"
	}
	t.logf("%s %s%s单 %s TAKE_PROFIT_MARKET 触到即市价成交 触发价 %s 数量 %s (约 %.2f USDT)，成交后止损 %.6g 止盈(中轨) %.6g",
		m.symbol, verb, sideName(side), orderSide(side), trigStr, qtyStr, qty*trig, want.Stop, want.Target)
}

// placeLimitTP puts the take profit as a post-only reduce-only limit at the
// position's target, replacing the previous one when the target or the
// quantity changed. A price already past the target closes at market.
func (t *Trader) placeLimitTP(ctx context.Context, m *market) {
	pos := m.swing.Pos
	if pos == nil || pos.Target <= 0 || time.Now().Before(m.retryAt) {
		return
	}
	priceStr, price := m.info.Price(pos.Target)
	if old := m.tp; old != nil && old.Trigger == price && old.Qty == pos.Qty {
		return
	}
	if m.price > 0 && float64(pos.Side)*(m.price-price) >= 0 {
		t.marketClose(ctx, m, fmt.Sprintf("价格 %g 已到止盈 %s", m.price, priceStr))
		return
	}
	old := m.tp
	if old != nil { // first cancel: two reduce-only limits could together exceed the position
		if err := t.cancelOrder(ctx, m, old); err != nil {
			t.logf("%s 撤旧止盈单失败，5 秒后重试: %v", m.symbol, err)
			m.retryAt = time.Now().Add(5 * time.Second)
			return
		}
		m.tp = nil
	}
	qtyStr, _ := binance.FloorToStep(pos.Qty, m.info.StepSize)
	o, err := t.client.LimitOrder(ctx, m.symbol, orderSide(-pos.Side), qtyStr, priceStr, true, true, t.cid("t", m.symbol))
	switch {
	case binance.IsPostOnlyReject(err):
		t.marketClose(ctx, m, "止盈价已被越过")
		return
	case binance.Code(err) == errReduceOnlyReject:
		t.pollSoon = true // the position is gone
		return
	case err != nil:
		t.logf("%s 挂止盈单失败，5 秒后重试: %v", m.symbol, err)
		m.retryAt = time.Now().Add(5 * time.Second)
		return
	}
	m.tp = &order{ID: o.OrderID, Trigger: price, Qty: pos.Qty, Placed: time.Now(), Limit: true}
	if old == nil {
		t.logf("%s 挂止盈单 %s LIMIT 只做maker 价格 %s 数量 %s (只减仓)", m.symbol, orderSide(-pos.Side), priceStr, qtyStr)
	} else if old.Trigger != price {
		t.logf("%s 止盈跟随中轨 %g → %s", m.symbol, old.Trigger, priceStr)
	}
}

// cancelOurLimits cancels the program's limit orders left by a previous run
// (take profits, and the limit entries of earlier versions; they are placed
// again from the fresh bars).
func (t *Trader) cancelOurLimits(ctx context.Context) error {
	open, err := t.client.OpenOrders(ctx)
	if err != nil {
		return fmt.Errorf("open orders: %w", err)
	}
	n := 0
	for _, o := range open {
		if t.markets[o.Symbol] == nil || !(strings.HasPrefix(o.ClientOrderID, t.prefix()+"e-") || strings.HasPrefix(o.ClientOrderID, t.prefix()+"t-")) {
			continue
		}
		err := t.client.CancelOrder(ctx, o.Symbol, o.OrderID)
		if err != nil && binance.Code(err) != errUnknownOrder {
			return fmt.Errorf("cancel %s order %d: %w", o.Symbol, o.OrderID, err)
		}
		n++
	}
	if n > 0 {
		t.logf("撤掉上次运行留下的 %d 张限价单，按最新 K 线重新挂", n)
	}
	return nil
}
