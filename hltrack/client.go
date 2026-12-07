// Package hltrack reads a Hyperliquid address's public trading data (positions,
// open orders, fills, order history) through the read-only info API and the
// public WebSocket, so that its trading habits can be studied. It never signs
// anything and cannot place or cancel orders.
package hltrack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	InfoURL = "https://api.hyperliquid.xyz/info"
	WSURL   = "wss://api.hyperliquid.xyz/ws"
)

// Client is a minimal client for the public info endpoint.
type Client struct {
	URL  string
	HTTP *http.Client
}

func NewClient() *Client {
	return &Client{URL: InfoURL, HTTP: &http.Client{Timeout: 20 * time.Second}}
}

// Info POSTs req to the info endpoint and decodes the reply into out.
func (c *Client) Info(ctx context.Context, req, out any) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("info %s: HTTP %d: %s", body, resp.StatusCode, bytes.TrimSpace(b))
	}
	return json.Unmarshal(b, out)
}

// Num is a decimal string in the API, parsed as float64 (fine for statistics).
type Num float64

func (n *Num) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*n = 0
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return err
	}
	*n = Num(f)
	return nil
}

// Fill is one execution (userFills / userFillsByTime / WS userFills).
type Fill struct {
	Coin          string  `json:"coin"`
	Px            Num     `json:"px"`
	Sz            Num     `json:"sz"`
	Side          string  `json:"side"` // B buy, A sell
	Time          int64   `json:"time"`
	StartPosition Num     `json:"startPosition"`
	Dir           string  `json:"dir"` // Open Long, Close Short, Long > Short ...
	ClosedPnl     Num     `json:"closedPnl"`
	Oid           int64   `json:"oid"`
	Crossed       bool    `json:"crossed"` // true: taker
	Fee           Num     `json:"fee"`
	Tid           int64   `json:"tid"`
	TwapID        *int64  `json:"twapId"`
	Cloid         *string `json:"cloid"`
	Liquidation   *struct {
		LiquidatedUser string `json:"liquidatedUser"`
		Method         string `json:"method"`
	} `json:"liquidation,omitempty"`
}

// SignedSz is the fill's size, positive for a buy.
func (f Fill) SignedSz() float64 {
	if f.Side == "B" {
		return float64(f.Sz)
	}
	return -float64(f.Sz)
}

// Order is an order as frontendOpenOrders and historicalOrders describe it.
type Order struct {
	Coin             string  `json:"coin"`
	Side             string  `json:"side"`
	LimitPx          Num     `json:"limitPx"`
	Sz               Num     `json:"sz"`
	Oid              int64   `json:"oid"`
	Timestamp        int64   `json:"timestamp"`
	TriggerCondition string  `json:"triggerCondition"`
	IsTrigger        bool    `json:"isTrigger"`
	TriggerPx        Num     `json:"triggerPx"`
	IsPositionTpsl   bool    `json:"isPositionTpsl"`
	ReduceOnly       bool    `json:"reduceOnly"`
	OrderType        string  `json:"orderType"` // Limit, Market, Stop Market, Take Profit Limit ...
	OrigSz           Num     `json:"origSz"`
	Tif              string  `json:"tif"` // Gtc, Ioc, Alo, FrontendMarket, LiquidationMarket
	Cloid            *string `json:"cloid"`
}

// HistOrder is one status change of an order (historicalOrders, WS orderUpdates).
type HistOrder struct {
	Order           Order  `json:"order"`
	Status          string `json:"status"`
	StatusTimestamp int64  `json:"statusTimestamp"`
}

type Position struct {
	Coin     string `json:"coin"`
	Szi      Num    `json:"szi"`
	EntryPx  Num    `json:"entryPx"`
	Leverage struct {
		Type  string `json:"type"`
		Value int    `json:"value"`
	} `json:"leverage"`
	PositionValue  Num `json:"positionValue"`
	UnrealizedPnl  Num `json:"unrealizedPnl"`
	LiquidationPx  Num `json:"liquidationPx"`
	MarginUsed     Num `json:"marginUsed"`
	ReturnOnEquity Num `json:"returnOnEquity"`
}

type ClearinghouseState struct {
	MarginSummary struct {
		AccountValue    Num `json:"accountValue"`
		TotalNtlPos     Num `json:"totalNtlPos"`
		TotalMarginUsed Num `json:"totalMarginUsed"`
	} `json:"marginSummary"`
	Withdrawable   Num `json:"withdrawable"`
	AssetPositions []struct {
		Position Position `json:"position"`
	} `json:"assetPositions"`
	Time int64 `json:"time"`
}

type Leverage struct {
	Type  string `json:"type"`
	Value int    `json:"value"`
}

// PerpDexs lists the perp dexs: "" is the main one, the others are HIP-3
// builder dexs whose coins are named "dex:COIN" (e.g. xyz:GOLD).
func (c *Client) PerpDexs(ctx context.Context) ([]string, error) {
	var raw []*struct {
		Name string `json:"name"`
	}
	if err := c.Info(ctx, map[string]string{"type": "perpDexs"}, &raw); err != nil {
		return nil, err
	}
	var out []string
	for _, d := range raw {
		if d == nil {
			out = append(out, "")
		} else {
			out = append(out, d.Name)
		}
	}
	return out, nil
}

func (c *Client) State(ctx context.Context, user, dex string) (*ClearinghouseState, error) {
	var s ClearinghouseState
	err := c.Info(ctx, map[string]string{"type": "clearinghouseState", "user": user, "dex": dex}, &s)
	return &s, err
}

func (c *Client) OpenOrders(ctx context.Context, user, dex string) ([]Order, error) {
	var o []Order
	err := c.Info(ctx, map[string]string{"type": "frontendOpenOrders", "user": user, "dex": dex}, &o)
	return o, err
}

// Fills returns the address's fills since start (ms), oldest first, paging
// through userFillsByTime (2000 per page; the API keeps the latest 10000).
func (c *Client) Fills(ctx context.Context, user string, start int64) ([]Fill, error) {
	var all []Fill
	seen := map[int64]bool{}
	for {
		var page []Fill
		req := map[string]any{"type": "userFillsByTime", "user": user, "startTime": start, "aggregateByTime": false}
		if err := c.Info(ctx, req, &page); err != nil {
			return nil, err
		}
		n := 0
		for _, f := range page {
			if seen[f.Tid] {
				continue
			}
			seen[f.Tid] = true
			all = append(all, f)
			n++
			if f.Time > start {
				start = f.Time
			}
		}
		if len(page) < 2000 || n == 0 {
			break
		}
	}
	sortFills(all)
	return all, nil
}

// HistoricalOrders returns the latest (at most 2000) order status changes.
func (c *Client) HistoricalOrders(ctx context.Context, user string) ([]HistOrder, error) {
	var o []HistOrder
	err := c.Info(ctx, map[string]string{"type": "historicalOrders", "user": user}, &o)
	return o, err
}

func (c *Client) Leverage(ctx context.Context, user, coin string) (Leverage, error) {
	var r struct {
		Leverage Leverage `json:"leverage"`
	}
	err := c.Info(ctx, map[string]string{"type": "activeAssetData", "user": user, "coin": coin}, &r)
	return r.Leverage, err
}

// LedgerEntry is a deposit, withdrawal or transfer (userNonFundingLedgerUpdates).
type LedgerEntry struct {
	Time  int64 `json:"time"`
	Delta struct {
		Type        string `json:"type"`
		Usdc        Num    `json:"usdc"`
		Amount      Num    `json:"amount"`
		User        string `json:"user"`
		Destination string `json:"destination"`
	} `json:"delta"`
}

func (c *Client) Ledger(ctx context.Context, user string) ([]LedgerEntry, error) {
	var l []LedgerEntry
	err := c.Info(ctx, map[string]any{"type": "userNonFundingLedgerUpdates", "user": user, "startTime": 0}, &l)
	return l, err
}

// Portfolio returns the all-time PnL and traded volume.
func (c *Client) Portfolio(ctx context.Context, user string) (pnl, vlm, accountValue float64, err error) {
	var raw [][2]json.RawMessage
	if err = c.Info(ctx, map[string]string{"type": "portfolio", "user": user}, &raw); err != nil {
		return
	}
	for _, kv := range raw {
		var k string
		json.Unmarshal(kv[0], &k)
		if k != "allTime" {
			continue
		}
		var v struct {
			AccountValueHistory [][2]json.RawMessage `json:"accountValueHistory"`
			PnlHistory          [][2]json.RawMessage `json:"pnlHistory"`
			Vlm                 Num                  `json:"vlm"`
		}
		if err = json.Unmarshal(kv[1], &v); err != nil {
			return
		}
		last := func(h [][2]json.RawMessage) float64 {
			if len(h) == 0 {
				return 0
			}
			var n Num
			json.Unmarshal(h[len(h)-1][1], &n)
			return float64(n)
		}
		return last(v.PnlHistory), float64(v.Vlm), last(v.AccountValueHistory), nil
	}
	return
}
