// Package stream follows Binance USDⓈ-M futures market data in real time.
//
// AggTrades delivers every aggregated trade of one or more symbols exactly once
// and, per symbol, in order: aggregated trade IDs are consecutive per symbol,
// so a gap (a reconnect, a slow consumer, Binance's daily disconnect) is
// detected and filled from the REST API before the stream continues.
package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"goldline/data"
)

const (
	// MarketWS is the futures market-stream host. aggTrade is served under
	// /market: the legacy wss://fstream.binance.com/ws and /stream paths still
	// accept the connection but no longer send aggTrade events.
	MarketWS = "wss://fstream.binance.com/market"
	RestURL  = "https://fapi.binance.com"
)

// AggTrades streams the aggregated trades of one or more futures symbols over
// a single WebSocket connection.
type AggTrades struct {
	// Symbol is the symbol to follow; Symbols follows several. Either may be
	// used, or both.
	Symbol  string
	Symbols []string

	// LastID, when set before Run, makes the stream of Symbol start with the
	// trades after it (fetched from REST), e.g. to resume from a recording.
	// LastIDs does the same per symbol. Both are kept up to date while running.
	LastID  int64
	LastIDs map[string]int64

	// WSBase and RestBase override the endpoints (e.g. for the testnet);
	// empty means MarketWS and RestURL.
	WSBase   string
	RestBase string

	// NoBackfill skips the REST backfill of gaps: trades missed while
	// disconnected are lost. With hundreds of symbols the backfill after a
	// reconnect would cost more request weight than Binance allows.
	NoBackfill bool

	// Logf receives connection events; nil discards them.
	Logf func(format string, args ...any)

	symbols []string
	wsURL   string
	http    *http.Client
}

// Run connects and calls fn for every trade, in ID order per symbol, until ctx
// is done or fn returns an error. Calls are never concurrent. It reconnects by
// itself, with backoff, and backfills the trades missed while disconnected.
func (s *AggTrades) Run(ctx context.Context, fn func(data.Tick) error) error {
	if err := s.init(); err != nil {
		return err
	}
	backoff := time.Second
	for {
		started := time.Now()
		err := s.session(ctx, fn)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var stop handlerError
		if errors.As(err, &stop) {
			return stop.err
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second // it was up for a while: reconnect quickly
		}
		s.logf("disconnected: %v; reconnecting in %s", err, backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func (s *AggTrades) init() error {
	seen := map[string]bool{}
	s.symbols = nil
	for _, sym := range append([]string{s.Symbol}, s.Symbols...) {
		sym = strings.ToUpper(strings.TrimSpace(sym))
		if sym != "" && !seen[sym] {
			seen[sym] = true
			s.symbols = append(s.symbols, sym)
		}
	}
	if len(s.symbols) == 0 {
		return errors.New("stream: at least one symbol is required")
	}
	s.Symbol = strings.ToUpper(s.Symbol)

	ids := map[string]int64{}
	for k, v := range s.LastIDs {
		ids[strings.ToUpper(k)] = v
	}
	if s.Symbol != "" && s.LastID != 0 {
		ids[s.Symbol] = s.LastID
	}
	s.LastIDs = ids

	if s.http == nil {
		s.http = &http.Client{Timeout: 15 * time.Second}
	}
	if s.RestBase == "" {
		s.RestBase = RestURL
	}
	if s.wsURL == "" {
		base := s.WSBase
		if base == "" {
			base = MarketWS
		}
		base = strings.TrimRight(base, "/")
		if len(s.symbols) == 1 {
			s.wsURL = base + "/ws/" + strings.ToLower(s.symbols[0]) + "@aggTrade"
		} else {
			streams := make([]string, len(s.symbols))
			for i, sym := range s.symbols {
				streams[i] = strings.ToLower(sym) + "@aggTrade"
			}
			s.wsURL = base + "/stream?streams=" + strings.Join(streams, "/")
		}
	}
	return nil
}

// handlerError wraps an error returned by the caller's fn: it ends Run instead
// of causing a reconnect.
type handlerError struct{ err error }

func (e handlerError) Error() string { return e.err.Error() }

func (s *AggTrades) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

// session is one WebSocket connection, from dial to error.
func (s *AggTrades) session(ctx context.Context, fn func(data.Tick) error) error {
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	conn, _, err := dialer.DialContext(ctx, s.wsURL, nil)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()
	s.logf("connected %s", s.wsURL)

	// close the socket when ctx ends so the blocking read returns
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			conn.Close()
		case <-done:
		}
	}()

	// Binance pings every few minutes and drops a connection that stops
	// answering; gorilla answers the pings. A silent connection is treated as
	// dead after readTimeout.
	const readTimeout = 2 * time.Minute
	conn.SetPingHandler(func(appData string) error {
		conn.SetReadDeadline(time.Now().Add(readTimeout))
		return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(5*time.Second))
	})

	for {
		conn.SetReadDeadline(time.Now().Add(readTimeout))
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}

		t, err := parseEvent(msg)
		if err != nil {
			s.logf("skip message: %v", err)
			continue
		}
		if err := s.deliver(ctx, t, fn); err != nil {
			return err
		}
	}
}

func (s *AggTrades) setLast(symbol string, id int64) {
	s.LastIDs[symbol] = id
	if symbol == s.Symbol {
		s.LastID = id
	}
}

// deliver passes t on, after backfilling any trades of its symbol between the
// last delivered one and t.
func (s *AggTrades) deliver(ctx context.Context, t data.Tick, fn func(data.Tick) error) error {
	last := s.LastIDs[t.Symbol]
	if last != 0 && t.ID <= last {
		return nil // already delivered (e.g. by the backfill)
	}
	if last != 0 && t.ID > last+1 && !s.NoBackfill {
		s.logf("%s gap: %d trades missed (%d..%d), backfilling", t.Symbol, t.ID-last-1, last+1, t.ID-1)
		if err := s.backfill(ctx, t.Symbol, t.ID, fn); err != nil {
			return err
		}
	}
	if err := fn(t); err != nil {
		return handlerError{err}
	}
	s.setLast(t.Symbol, t.ID)
	return nil
}

// backfill fetches the trades of symbol after its last ID and before upTo.
func (s *AggTrades) backfill(ctx context.Context, symbol string, upTo int64, fn func(data.Tick) error) error {
	for s.LastIDs[symbol]+1 < upTo {
		last := s.LastIDs[symbol]
		ticks, err := s.fetch(ctx, symbol, last+1)
		if err != nil {
			return fmt.Errorf("backfill %s: %w", symbol, err)
		}
		if len(ticks) == 0 {
			return fmt.Errorf("backfill %s: no trades after %d", symbol, last)
		}
		for _, t := range ticks {
			if t.ID >= upTo {
				return nil
			}
			if t.ID <= s.LastIDs[symbol] {
				continue
			}
			if err := fn(t); err != nil {
				return handlerError{err}
			}
			s.setLast(symbol, t.ID)
		}
	}
	return nil
}

func (s *AggTrades) fetch(ctx context.Context, symbol string, fromID int64) ([]data.Tick, error) {
	q := url.Values{}
	q.Set("symbol", symbol)
	q.Set("fromId", strconv.FormatInt(fromID, 10))
	q.Set("limit", "1000")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.RestBase+"/fapi/v1/aggTrades?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var raw []aggTrade
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	out := make([]data.Tick, 0, len(raw))
	for _, r := range raw {
		r.Symbol = symbol // the REST payload has no "s"
		t, err := r.tick()
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// aggTrade is the payload shared by the WebSocket event and the REST response.
type aggTrade struct {
	Event string `json:"e"`
	// EventTime must be declared: encoding/json matches keys case-insensitively,
	// so without it the number "E" would be decoded into Event ("e").
	EventTime int64  `json:"E"`
	Symbol    string `json:"s"`
	ID        int64  `json:"a"`
	Price     string `json:"p"`
	Qty       string `json:"q"`
	FirstID   int64  `json:"f"`
	LastID    int64  `json:"l"`
	Time      int64  `json:"T"` // trade time, ms
	Maker     bool   `json:"m"` // buyer is the maker
}

func (a aggTrade) tick() (data.Tick, error) {
	price, err := strconv.ParseFloat(a.Price, 64)
	if err != nil {
		return data.Tick{}, fmt.Errorf("price %q: %w", a.Price, err)
	}
	qty, err := strconv.ParseFloat(a.Qty, 64)
	if err != nil {
		return data.Tick{}, fmt.Errorf("quantity %q: %w", a.Qty, err)
	}
	return data.Tick{
		Symbol: strings.ToUpper(a.Symbol),
		ID:     a.ID, Time: time.UnixMilli(a.Time).UTC(), Price: price, Qty: qty,
		BuyerMaker: a.Maker, FirstID: a.FirstID, LastID: a.LastID,
	}, nil
}

// parseEvent decodes a raw event or a combined-stream message
// ({"stream": "...", "data": {...}}).
func parseEvent(msg []byte) (data.Tick, error) {
	var env struct {
		Stream string          `json:"stream"`
		Data   json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(msg, &env); err != nil {
		return data.Tick{}, err
	}
	if len(env.Data) > 0 {
		msg = env.Data
	}
	var a aggTrade
	if err := json.Unmarshal(msg, &a); err != nil {
		return data.Tick{}, err
	}
	if a.Event != "aggTrade" {
		return data.Tick{}, fmt.Errorf("unexpected event %q", a.Event)
	}
	if a.Symbol == "" {
		return data.Tick{}, errors.New("aggTrade without symbol")
	}
	return a.tick()
}
