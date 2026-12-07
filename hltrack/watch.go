package hltrack

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// Watch follows the address live: order placements, cancels and fills come
// from the public WebSocket (orderUpdates, userFills); position changes come
// from polling clearinghouseState on every dex every `poll`. It reconnects
// until ctx is done.
func Watch(ctx context.Context, c *Client, user string, poll time.Duration, logf func(string, ...any)) error {
	go pollPositions(ctx, c, user, poll, logf)
	for ctx.Err() == nil {
		err := watchWS(ctx, user, logf)
		if ctx.Err() != nil {
			return nil
		}
		logf("WebSocket 断开: %v，5 秒后重连", err)
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
	return nil
}

func watchWS(ctx context.Context, user string, logf func(string, ...any)) error {
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, WSURL, nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	for _, typ := range []string{"orderUpdates", "userFills"} {
		sub := map[string]any{"method": "subscribe", "subscription": map[string]string{"type": typ, "user": user}}
		if err := conn.WriteJSON(sub); err != nil {
			return err
		}
	}
	logf("已订阅 orderUpdates / userFills，等待新动作…")

	done := make(chan struct{})
	defer close(done)
	go func() { // the server drops idle connections after 60s
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				conn.Close()
				return
			case <-t.C:
				conn.WriteJSON(map[string]string{"method": "ping"})
			}
		}
	}()

	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		var env struct {
			Channel string          `json:"channel"`
			Data    json.RawMessage `json:"data"`
		}
		if json.Unmarshal(msg, &env) != nil {
			continue
		}
		switch env.Channel {
		case "orderUpdates":
			var ups []HistOrder
			if json.Unmarshal(env.Data, &ups) == nil {
				for _, u := range ups {
					logf("%s", describeUpdate(u))
				}
			}
		case "userFills":
			var d struct {
				IsSnapshot bool   `json:"isSnapshot"`
				Fills      []Fill `json:"fills"`
			}
			if json.Unmarshal(env.Data, &d) != nil {
				continue
			}
			if d.IsSnapshot {
				logf("历史成交快照 %d 笔 (已忽略，只显示新成交)", len(d.Fills))
				continue
			}
			for _, f := range d.Fills {
				logf("%s", describeFill(f, user))
			}
		}
	}
}

func describeUpdate(u HistOrder) string {
	var verb string
	switch u.Status {
	case "open":
		verb = "新挂单"
	case "canceled":
		verb = "撤单"
	case "filled":
		verb = "订单成交完毕"
	case "triggered":
		verb = "触发单已触发"
	default:
		verb = "订单状态: " + StatusCN(u.Status)
	}
	return fmt.Sprintf("[%s] %s (oid %d)", verb, describeOrder(u.Order), u.Order.Oid)
}

func describeFill(f Fill, user string) string {
	s := fmt.Sprintf("[成交] %-14s %s %g @ %g  名义 %.2f  %s",
		f.Coin, dirCN(f.Dir), float64(f.Sz), float64(f.Px), float64(f.Px*f.Sz), map[bool]string{true: "吃单", false: "挂单"}[f.Crossed])
	if f.ClosedPnl != 0 {
		s += fmt.Sprintf("  平仓盈亏 %.2f", float64(f.ClosedPnl))
	}
	if f.Liquidation != nil && strings.EqualFold(f.Liquidation.LiquidatedUser, user) {
		s += "  [被强平]"
	}
	return s
}

// pollPositions prints position changes on every dex.
func pollPositions(ctx context.Context, c *Client, user string, every time.Duration, logf func(string, ...any)) {
	dexs, err := c.PerpDexs(ctx)
	if err != nil {
		logf("查询 dex 列表失败: %v", err)
		dexs = []string{""}
	}
	var prev map[string]Position
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		cur := map[string]Position{}
		ok := true
		for _, dex := range dexs {
			st, err := c.State(ctx, user, dex)
			if err != nil {
				if ctx.Err() == nil {
					logf("查询持仓失败: %v", err)
				}
				ok = false
				break
			}
			for _, p := range st.AssetPositions {
				cur[p.Position.Coin] = p.Position
			}
		}
		if ok {
			if prev == nil {
				logf("当前持仓 %d 个", len(cur))
				for _, line := range posLines(cur) {
					logf("  %s", line)
				}
			} else {
				for _, line := range diffPositions(prev, cur) {
					logf("[仓位变化] %s", line)
				}
			}
			prev = cur
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func posLine(p Position) string {
	side := "多"
	if p.Szi < 0 {
		side = "空"
	}
	return fmt.Sprintf("%s %s %g 均价 %g 名义 %.2f %dx%s 未实现 %.2f",
		p.Coin, side, math.Abs(float64(p.Szi)), float64(p.EntryPx), float64(p.PositionValue),
		p.Leverage.Value, crossCN(p.Leverage.Type), float64(p.UnrealizedPnl))
}

func posLines(m map[string]Position) []string {
	var out []string
	for _, p := range m {
		out = append(out, posLine(p))
	}
	sort.Strings(out)
	return out
}

func diffPositions(prev, cur map[string]Position) []string {
	var out []string
	for coin, p := range cur {
		q, had := prev[coin]
		switch {
		case !had:
			out = append(out, "开仓 "+posLine(p))
		case q.Szi != p.Szi:
			out = append(out, fmt.Sprintf("%s 仓位 %g → %g | %s", coin, float64(q.Szi), float64(p.Szi), posLine(p)))
		case q.Leverage != p.Leverage:
			out = append(out, fmt.Sprintf("%s 杠杆 %dx → %dx", coin, q.Leverage.Value, p.Leverage.Value))
		}
	}
	for coin, q := range prev {
		if _, ok := cur[coin]; !ok {
			out = append(out, fmt.Sprintf("平仓 %s (原 %g @ %g)", coin, float64(q.Szi), float64(q.EntryPx)))
		}
	}
	sort.Strings(out)
	return out
}
