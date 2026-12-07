package binance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// The user data stream pushes the account's own events (position and balance
// changes, order updates) over a WebSocket. It is opened with a listen key
// from the REST API, which expires 60 minutes after its last keepalive.
//
// Since 2026-04-23 the futures WebSocket hosts are split by path: market data
// under /market, user data under /private. Mainnet documents
// <base>/ws?listenKey=...&events=ACCOUNT_UPDATE; the demo host answers that
// with 404 "Invalid request path" and takes <base>/ws/<listenKey> instead
// (all events, no filter). Run tries the documented form first and falls back.

// errListenKey is Binance's "this listenKey does not exist".
const errListenKey = -1125

// NewListenKey creates (or, if one is active, returns and extends) the
// account's listen key.
func (c *Client) NewListenKey(ctx context.Context) (string, error) {
	var r struct {
		ListenKey string `json:"listenKey"`
	}
	if err := c.do(ctx, http.MethodPost, "/fapi/v1/listenKey", nil, false, &r); err != nil {
		return "", err
	}
	if r.ListenKey == "" {
		return "", errors.New("binance: empty listenKey")
	}
	return r.ListenKey, nil
}

// KeepListenKey extends the account's listen key by 60 minutes.
func (c *Client) KeepListenKey(ctx context.Context) error {
	return c.do(ctx, http.MethodPut, "/fapi/v1/listenKey", nil, false, nil)
}

// PositionUpdate is one position of an ACCOUNT_UPDATE event: the position of
// Symbol after the event (Amount 0 when it is closed).
type PositionUpdate struct {
	Symbol     string
	Amount     float64 // positive long, negative short
	EntryPrice float64
	Side       string // position side: BOTH in one-way mode
}

// UserEvent is what UserStream delivers: Connected after every (re)connect,
// when events may have been missed, or an ACCOUNT_UPDATE.
type UserEvent struct {
	Connected bool

	Time      time.Time // transaction time of the account update
	Reason    string    // ORDER, FUNDING_FEE, ...
	Positions []PositionUpdate
}

// UserStream follows the account's user data stream.
type UserStream struct {
	Client *Client
	// WSBase is the private WebSocket base, e.g.
	// wss://fstream.binance.com/private.
	WSBase string
	// Events filters the pushed events; empty means ACCOUNT_UPDATE.
	Events []string
	Logf   func(format string, args ...any)

	// KeepAlive is the keepalive interval of the listen key (default 30m).
	KeepAlive time.Duration

	pathForm bool // the host wants /ws/<listenKey>
}

func (u *UserStream) logf(format string, args ...any) {
	if u.Logf != nil {
		u.Logf(format, args...)
	}
}

// Run connects and calls fn for every account update until ctx is done. It
// reconnects by itself, with a new listen key when the old one expired, and
// calls fn with Connected after each connect.
func (u *UserStream) Run(ctx context.Context, fn func(UserEvent)) error {
	backoff := time.Second
	for {
		started := time.Now()
		err := u.session(ctx, fn)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		u.logf("账户推送断开: %v; %s 后重连", err, backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

// URL is the WebSocket URL of listenKey.
func (u *UserStream) URL(listenKey string) string {
	if u.pathForm {
		return strings.TrimRight(u.WSBase, "/") + "/ws/" + listenKey
	}
	events := u.Events
	if len(events) == 0 {
		events = []string{"ACCOUNT_UPDATE"}
	}
	q := url.Values{}
	q.Set("listenKey", listenKey)
	q.Set("events", strings.Join(events, "/"))
	// keep the "/" between events readable, as in Binance's examples
	return strings.TrimRight(u.WSBase, "/") + "/ws?" + strings.ReplaceAll(q.Encode(), "%2F", "/")
}

func (u *UserStream) session(ctx context.Context, fn func(UserEvent)) error {
	key, err := u.Client.NewListenKey(ctx)
	if err != nil {
		return fmt.Errorf("listenKey: %w", err)
	}
	conn, err := u.dial(ctx, key)
	if err != nil {
		return err
	}
	defer conn.Close()

	done := make(chan struct{})
	defer close(done)
	go u.keepAlive(ctx, conn, done)

	// the private stream is silent while nothing happens; Binance pings it
	// every few minutes, so a much longer silence means a dead connection
	const readTimeout = 10 * time.Minute
	conn.SetPingHandler(func(appData string) error {
		conn.SetReadDeadline(time.Now().Add(readTimeout))
		return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(5*time.Second))
	})
	form := "?listenKey="
	if u.pathForm {
		form = "/<listenKey>"
	}
	u.logf("账户推送已连接 (%s/ws%s)", strings.TrimRight(u.WSBase, "/"), form)
	fn(UserEvent{Connected: true})

	for {
		conn.SetReadDeadline(time.Now().Add(readTimeout))
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}
		ev, kind, err := ParseUserEvent(msg)
		switch {
		case err != nil:
			u.logf("账户推送: 无法解析的消息: %v", err)
		case kind == "listenKeyExpired":
			return errors.New("listenKey 已过期")
		case kind == "ACCOUNT_UPDATE":
			fn(ev)
		}
	}
}

func (u *UserStream) dial(ctx context.Context, key string) (*websocket.Conn, error) {
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	conn, resp, err := dialer.DialContext(ctx, u.URL(key), nil)
	if err == nil {
		return conn, nil
	}
	if resp != nil && resp.StatusCode == http.StatusNotFound && !u.pathForm {
		u.pathForm = true
		u.logf("账户推送: 该环境不支持 ?listenKey= 形式，改用 /ws/<listenKey>")
		return u.dial(ctx, key)
	}
	// the URL holds the listen key: keep it out of the log
	msg := strings.ReplaceAll(err.Error(), key, "<listenKey>")
	if resp != nil {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		msg += fmt.Sprintf(" (HTTP %d %s)", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil, fmt.Errorf("dial: %s", msg)
}

// keepAlive extends the listen key until done; when Binance no longer knows
// the key the connection is closed, so that the session starts over.
func (u *UserStream) keepAlive(ctx context.Context, conn *websocket.Conn, done chan struct{}) {
	every := u.KeepAlive
	if every <= 0 {
		every = 30 * time.Minute
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			conn.Close()
			return
		case <-done:
			return
		case <-tick.C:
			err := u.Client.KeepListenKey(ctx)
			if Code(err) == errListenKey {
				u.logf("listenKey 已失效，重新连接账户推送")
				conn.Close()
				return
			}
			if err != nil {
				u.logf("listenKey 续期失败: %v", err)
			}
		}
	}
}

// ParseUserEvent decodes a user data stream message (raw, or wrapped in a
// combined-stream envelope). kind is its event type ("e"); only
// ACCOUNT_UPDATE is decoded into ev.
func ParseUserEvent(msg []byte) (ev UserEvent, kind string, err error) {
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(msg, &env); err != nil {
		return ev, "", err
	}
	if len(env.Data) > 0 {
		msg = env.Data
	}
	var raw struct {
		Event string `json:"e"`
		// "E" must be declared: keys match case-insensitively, so without it
		// the number "E" would be decoded into Event.
		EventTime int64 `json:"E"`
		Time      int64 `json:"T"`
		Account   struct {
			Reason string `json:"m"`
			P      []struct {
				Symbol string `json:"s"`
				Amount string `json:"pa"`
				Entry  string `json:"ep"`
				Side   string `json:"ps"`
			} `json:"P"`
		} `json:"a"`
	}
	if err := json.Unmarshal(msg, &raw); err != nil {
		return ev, "", err
	}
	if raw.Event != "ACCOUNT_UPDATE" {
		return ev, raw.Event, nil
	}
	ev.Time = time.UnixMilli(raw.Time).UTC()
	ev.Reason = raw.Account.Reason
	for _, p := range raw.Account.P {
		amt, err := strconv.ParseFloat(p.Amount, 64)
		if err != nil {
			return ev, raw.Event, fmt.Errorf("%s pa %q: %w", p.Symbol, p.Amount, err)
		}
		entry, _ := strconv.ParseFloat(p.Entry, 64)
		ev.Positions = append(ev.Positions, PositionUpdate{Symbol: p.Symbol, Amount: amt, EntryPrice: entry, Side: p.Side})
	}
	return ev, raw.Event, nil
}
