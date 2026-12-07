package binance

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
)

// Conditional orders (STOP_MARKET, TAKE_PROFIT_MARKET, TRAILING_STOP_MARKET,
// ...) are "algo orders" on USDⓈ-M futures: they live on the exchange under
// /fapi/v1/algoOrder until their trigger price is touched, and then send a
// regular order. /fapi/v1/order no longer takes them.

// AlgoOrder is an open conditional order.
type AlgoOrder struct {
	AlgoID       int64
	ClientAlgoID string
	Symbol       string
	Side         string // BUY or SELL
	OrderType    string // STOP_MARKET, ...
	Status       string // NEW while waiting for its trigger
	TriggerPrice float64
	Quantity     float64
	ReduceOnly   bool
}

type algoJSON struct {
	AlgoID       int64  `json:"algoId"`
	ClientAlgoID string `json:"clientAlgoId"`
	Symbol       string `json:"symbol"`
	Side         string `json:"side"`
	OrderType    string `json:"orderType"`
	AlgoStatus   string `json:"algoStatus"`
	TriggerPrice string `json:"triggerPrice"`
	Quantity     string `json:"quantity"`
	ReduceOnly   bool   `json:"reduceOnly"`
}

func (a algoJSON) order() AlgoOrder {
	o := AlgoOrder{AlgoID: a.AlgoID, ClientAlgoID: a.ClientAlgoID, Symbol: a.Symbol, Side: a.Side,
		OrderType: a.OrderType, Status: a.AlgoStatus, ReduceOnly: a.ReduceOnly}
	o.TriggerPrice, _ = strconv.ParseFloat(a.TriggerPrice, 64)
	o.Quantity, _ = strconv.ParseFloat(a.Quantity, 64)
	return o
}

// StopMarket places a STOP_MARKET order: a market order of qty sent once the
// last price reaches trigger (BUY: at or above it, SELL: at or below it).
// Binance rejects it with -2021 when the price is already past the trigger.
func (c *Client) StopMarket(ctx context.Context, symbol, side, qty, trigger string, reduceOnly bool, clientID string) (AlgoOrder, error) {
	return c.conditional(ctx, "STOP_MARKET", symbol, side, qty, trigger, reduceOnly, clientID)
}

// TakeProfitMarket places a TAKE_PROFIT_MARKET order: a market order of qty
// sent once the last price reaches trigger (SELL: at or above it, BUY: at or
// below it), i.e. the opposite direction of a STOP_MARKET. Binance rejects it
// with -2021 when the price is already past the trigger.
func (c *Client) TakeProfitMarket(ctx context.Context, symbol, side, qty, trigger string, reduceOnly bool, clientID string) (AlgoOrder, error) {
	return c.conditional(ctx, "TAKE_PROFIT_MARKET", symbol, side, qty, trigger, reduceOnly, clientID)
}

func (c *Client) conditional(ctx context.Context, typ, symbol, side, qty, trigger string, reduceOnly bool, clientID string) (AlgoOrder, error) {
	q := url.Values{}
	q.Set("algoType", "CONDITIONAL")
	q.Set("symbol", symbol)
	q.Set("side", side)
	q.Set("type", typ)
	q.Set("quantity", qty)
	q.Set("triggerPrice", trigger)
	q.Set("workingType", "CONTRACT_PRICE") // last trade price, like the strategy sees it
	if reduceOnly {
		q.Set("reduceOnly", "true")
	}
	if clientID != "" {
		q.Set("clientAlgoId", clientID)
	}
	var r algoJSON
	if err := c.do(ctx, http.MethodPost, "/fapi/v1/algoOrder", q, true, &r); err != nil {
		return AlgoOrder{}, err
	}
	return r.order(), nil
}

// CancelAlgo cancels a conditional order. Binance answers -2011 (unknown
// order) when it is no longer open, e.g. it has just triggered.
func (c *Client) CancelAlgo(ctx context.Context, algoID int64) error {
	q := url.Values{}
	q.Set("algoId", strconv.FormatInt(algoID, 10))
	return c.do(ctx, http.MethodDelete, "/fapi/v1/algoOrder", q, true, nil)
}

// OpenAlgoOrders lists the open conditional orders of every symbol.
func (c *Client) OpenAlgoOrders(ctx context.Context) ([]AlgoOrder, error) {
	var raw []algoJSON
	if err := c.do(ctx, http.MethodGet, "/fapi/v1/openAlgoOrders", nil, true, &raw); err != nil {
		return nil, err
	}
	out := make([]AlgoOrder, len(raw))
	for i, r := range raw {
		out[i] = r.order()
	}
	return out, nil
}
