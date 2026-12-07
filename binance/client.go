// Package binance is a minimal client for Binance USDⓈ-M futures: the public
// market data the trader needs, and market orders and positions on a one-way
// (not hedge mode) account.
package binance

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"goldline/data"
)

const DefaultBaseURL = "https://fapi.binance.com"

type Client struct {
	BaseURL   string
	APIKey    string
	APISecret string
	HTTP      *http.Client

	// Logf, when set, reports rate limit pauses.
	Logf func(format string, args ...any)

	mu         sync.Mutex
	timeOffset time.Duration // server time - local time
	lim        limiter
}

func New(baseURL, key, secret string) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"), APIKey: key, APISecret: secret,
		HTTP: &http.Client{Timeout: 15 * time.Second},
		lim:  defaultLimiter(),
	}
}

// APIError is an error response from Binance.
type APIError struct {
	Status int
	Code   int    `json:"code"`
	Msg    string `json:"msg"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("binance: HTTP %d code %d: %s", e.Status, e.Code, e.Msg)
}

// Code returns the Binance error code of err, or 0.
func Code(err error) int {
	var e *APIError
	if errors.As(err, &e) {
		return e.Code
	}
	return 0
}

func (c *Client) do(ctx context.Context, method, path string, q url.Values, signed bool, out any) error {
	if q == nil {
		q = url.Values{}
	}
	if err := c.wait(ctx, method, path); err != nil {
		return err
	}
	if signed {
		if c.APIKey == "" || c.APISecret == "" {
			return errors.New("binance: API key and secret are required")
		}
		c.mu.Lock()
		off := c.timeOffset
		c.mu.Unlock()
		q.Set("timestamp", strconv.FormatInt(time.Now().Add(off).UnixMilli(), 10))
		q.Set("recvWindow", "5000")
		mac := hmac.New(sha256.New, []byte(c.APISecret))
		mac.Write([]byte(q.Encode()))
		q.Set("signature", hex.EncodeToString(mac.Sum(nil)))
	}
	u := c.BaseURL + path
	var body io.Reader
	if method == http.MethodGet || method == http.MethodDelete {
		u += "?" + q.Encode()
	} else {
		body = strings.NewReader(q.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if c.APIKey != "" {
		req.Header.Set("X-MBX-APIKEY", c.APIKey)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	c.observe(resp)
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		e := &APIError{Status: resp.StatusCode}
		if json.Unmarshal(b, e) != nil || e.Msg == "" {
			e.Msg = strings.TrimSpace(string(b))
		}
		return e
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("binance %s: %w", path, err)
	}
	return nil
}

// SyncTime measures the offset of the local clock from the server's, used for
// signed requests (Binance rejects timestamps outside the recvWindow).
func (c *Client) SyncTime(ctx context.Context) (time.Duration, error) {
	var r struct {
		ServerTime int64 `json:"serverTime"`
	}
	start := time.Now()
	if err := c.do(ctx, http.MethodGet, "/fapi/v1/time", nil, false, &r); err != nil {
		return 0, err
	}
	local := start.Add(time.Since(start) / 2)
	off := time.UnixMilli(r.ServerTime).Sub(local)
	c.mu.Lock()
	c.timeOffset = off
	c.mu.Unlock()
	return off, nil
}

// Klines returns the latest limit klines of symbol (oldest first), including
// the one in progress.
func (c *Client) Klines(ctx context.Context, symbol, interval string, limit int) ([]data.Kline, error) {
	q := url.Values{}
	q.Set("symbol", symbol)
	q.Set("interval", interval)
	q.Set("limit", strconv.Itoa(limit))
	var raw [][]any
	if err := c.do(ctx, http.MethodGet, "/fapi/v1/klines", q, false, &raw); err != nil {
		return nil, err
	}
	out := make([]data.Kline, 0, len(raw))
	for _, r := range raw {
		if len(r) < 6 {
			continue
		}
		ms, _ := r[0].(float64)
		k := data.Kline{Time: time.UnixMilli(int64(ms)).UTC()}
		for i, dst := range []*float64{&k.Open, &k.High, &k.Low, &k.Close, &k.Volume} {
			s, _ := r[i+1].(string)
			v, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return nil, fmt.Errorf("binance klines %s: %w", symbol, err)
			}
			*dst = v
		}
		out = append(out, k)
	}
	return out, nil
}

// Symbol holds the trading rules of a contract.
type Symbol struct {
	Symbol       string
	Status       string // TRADING when open
	ContractType string // PERPETUAL, ...
	QuoteAsset   string
	StepSize     string // market order quantity step
	MinQty       float64
	MaxQty       float64
	MinNotional  float64
	TickSize     string // price step, e.g. "0.01"
}

// ExchangeInfo returns the trading rules of every futures symbol.
func (c *Client) ExchangeInfo(ctx context.Context) (map[string]Symbol, error) {
	var r struct {
		RateLimits []rateLimit `json:"rateLimits"`
		Symbols    []struct {
			Symbol       string           `json:"symbol"`
			Status       string           `json:"status"`
			ContractType string           `json:"contractType"`
			QuoteAsset   string           `json:"quoteAsset"`
			Filters      []map[string]any `json:"filters"`
		} `json:"symbols"`
	}
	if err := c.do(ctx, http.MethodGet, "/fapi/v1/exchangeInfo", nil, false, &r); err != nil {
		return nil, err
	}
	c.setLimits(r.RateLimits)
	out := map[string]Symbol{}
	for _, s := range r.Symbols {
		sym := Symbol{Symbol: s.Symbol, Status: s.Status, ContractType: s.ContractType, QuoteAsset: s.QuoteAsset}
		var lot, market map[string]any
		for _, f := range s.Filters {
			switch f["filterType"] {
			case "LOT_SIZE":
				lot = f
			case "MARKET_LOT_SIZE":
				market = f
			case "MIN_NOTIONAL":
				sym.MinNotional = num(f["notional"])
			case "PRICE_FILTER":
				sym.TickSize, _ = f["tickSize"].(string)
			}
		}
		if market == nil || num(market["stepSize"]) == 0 {
			market = lot
		}
		if market != nil {
			sym.StepSize, _ = market["stepSize"].(string)
			sym.MinQty = num(market["minQty"])
			sym.MaxQty = num(market["maxQty"])
		}
		out[s.Symbol] = sym
	}
	return out, nil
}

func num(v any) float64 {
	s, _ := v.(string)
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// Quantity converts an order value in USDT at price into a quantity rounded
// down to the step, as the string to send. It fails when the result is below
// the minimum quantity or notional.
func (s Symbol) Quantity(usdt, price float64) (string, float64, error) {
	if price <= 0 {
		return "", 0, fmt.Errorf("%s: bad price %v", s.Symbol, price)
	}
	qs, q := FloorToStep(usdt/price, s.StepSize)
	if s.MaxQty > 0 && q > s.MaxQty {
		qs, q = FloorToStep(s.MaxQty, s.StepSize)
	}
	if q <= 0 || q < s.MinQty {
		return "", 0, fmt.Errorf("%s: %.2f USDT at %g is %g, below the minimum quantity %g", s.Symbol, usdt, price, usdt/price, s.MinQty)
	}
	if s.MinNotional > 0 && q*price < s.MinNotional {
		return "", 0, fmt.Errorf("%s: order value %.2f USDT is below the minimum %g", s.Symbol, q*price, s.MinNotional)
	}
	return qs, q, nil
}

// FloorToStep rounds v down to a multiple of step (a decimal string like
// "0.001") and formats it with the step's decimals.
func FloorToStep(v float64, step string) (string, float64) {
	st, err := strconv.ParseFloat(step, 64)
	if err != nil || st <= 0 {
		return strconv.FormatFloat(v, 'f', -1, 64), v
	}
	decimals := 0
	if i := strings.IndexByte(step, '.'); i >= 0 {
		decimals = len(strings.TrimRight(step[i+1:], "0"))
	}
	n := math.Floor(v/st + 1e-9)
	q := n * st
	s := strconv.FormatFloat(q, 'f', decimals, 64)
	q, _ = strconv.ParseFloat(s, 64)
	return s, q
}

// Price rounds p to the nearest multiple of the tick size, as the string to
// send.
func (s Symbol) Price(p float64) (string, float64) {
	st, err := strconv.ParseFloat(s.TickSize, 64)
	if err != nil || st <= 0 {
		return strconv.FormatFloat(p, 'f', -1, 64), p
	}
	str, v := FloorToStep(math.Round(p/st)*st+st/2, s.TickSize) // round, then trim float noise
	return str, v
}

// HedgeMode reports whether the account uses hedge mode (dual side positions).
func (c *Client) HedgeMode(ctx context.Context) (bool, error) {
	var r struct {
		Dual bool `json:"dualSidePosition"`
	}
	err := c.do(ctx, http.MethodGet, "/fapi/v1/positionSide/dual", nil, true, &r)
	return r.Dual, err
}

func (c *Client) SetLeverage(ctx context.Context, symbol string, leverage int) error {
	q := url.Values{}
	q.Set("symbol", symbol)
	q.Set("leverage", strconv.Itoa(leverage))
	return c.do(ctx, http.MethodPost, "/fapi/v1/leverage", q, true, nil)
}

// Position is an open position; Amount is negative for a short.
type Position struct {
	Symbol        string
	Amount        float64
	EntryPrice    float64
	MarkPrice     float64
	UnrealizedPnL float64 // at the mark price, in USDT
}

// Positions returns the open (non-zero) positions by symbol.
func (c *Client) Positions(ctx context.Context) (map[string]Position, error) {
	var raw []struct {
		Symbol      string `json:"symbol"`
		PositionAmt string `json:"positionAmt"`
		EntryPrice  string `json:"entryPrice"`
		MarkPrice   string `json:"markPrice"`
		Unrealized  string `json:"unRealizedProfit"`
	}
	if err := c.do(ctx, http.MethodGet, "/fapi/v3/positionRisk", nil, true, &raw); err != nil {
		return nil, err
	}
	out := map[string]Position{}
	for _, r := range raw {
		amt, _ := strconv.ParseFloat(r.PositionAmt, 64)
		if amt == 0 {
			continue
		}
		entry, _ := strconv.ParseFloat(r.EntryPrice, 64)
		mark, _ := strconv.ParseFloat(r.MarkPrice, 64)
		pnl, _ := strconv.ParseFloat(r.Unrealized, 64)
		out[r.Symbol] = Position{Symbol: r.Symbol, Amount: amt, EntryPrice: entry, MarkPrice: mark, UnrealizedPnL: pnl}
	}
	return out, nil
}

// Order is the result of a market order.
type Order struct {
	OrderID       int64
	ClientOrderID string
	Status        string
	AvgPrice      float64
	ExecutedQty   float64
}

// MarketOrder sends a market order. side is "BUY" or "SELL"; reduceOnly orders
// can only shrink a position.
func (c *Client) MarketOrder(ctx context.Context, symbol, side, qty string, reduceOnly bool, clientID string) (Order, error) {
	q := url.Values{}
	q.Set("symbol", symbol)
	q.Set("side", side)
	q.Set("type", "MARKET")
	q.Set("quantity", qty)
	if reduceOnly {
		q.Set("reduceOnly", "true")
	}
	if clientID != "" {
		q.Set("newClientOrderId", clientID)
	}
	q.Set("newOrderRespType", "RESULT")
	var r struct {
		OrderID       int64  `json:"orderId"`
		ClientOrderID string `json:"clientOrderId"`
		Status        string `json:"status"`
		AvgPrice      string `json:"avgPrice"`
		ExecutedQty   string `json:"executedQty"`
	}
	if err := c.do(ctx, http.MethodPost, "/fapi/v1/order", q, true, &r); err != nil {
		return Order{}, err
	}
	o := Order{OrderID: r.OrderID, ClientOrderID: r.ClientOrderID, Status: r.Status}
	o.AvgPrice, _ = strconv.ParseFloat(r.AvgPrice, 64)
	o.ExecutedQty, _ = strconv.ParseFloat(r.ExecutedQty, 64)
	return o, nil
}
