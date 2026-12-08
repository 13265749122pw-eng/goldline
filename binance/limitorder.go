package binance

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
)

// Limit orders are regular orders under /fapi/v1/order. Unlike the
// conditional (algo) orders they rest in the order book right away and do not
// count against the account's cap of open conditional orders.

// ErrPostOnly is a post-only (GTX) order that would have traded at once as a
// taker, which Binance rejects instead of placing.
var ErrPostOnly = errors.New("binance: post-only order would take liquidity")

// codePostOnly is Binance's answer to such an order.
const codePostOnly = -5022

// IsPostOnlyReject reports whether err is a rejected post-only order.
func IsPostOnlyReject(err error) bool {
	return errors.Is(err, ErrPostOnly) || Code(err) == codePostOnly
}

// LimitOrder places a LIMIT order of qty at price. postOnly makes it GTX: it
// only ever rests in the book as a maker, and is rejected (ErrPostOnly) when
// it would trade at once. Otherwise it is GTC.
func (c *Client) LimitOrder(ctx context.Context, symbol, side, qty, price string, reduceOnly, postOnly bool, clientID string) (Order, error) {
	q := url.Values{}
	q.Set("symbol", symbol)
	q.Set("side", side)
	q.Set("type", "LIMIT")
	q.Set("quantity", qty)
	q.Set("price", price)
	tif := "GTC"
	if postOnly {
		tif = "GTX"
	}
	q.Set("timeInForce", tif)
	if reduceOnly {
		q.Set("reduceOnly", "true")
	}
	if clientID != "" {
		q.Set("newClientOrderId", clientID)
	}
	q.Set("newOrderRespType", "RESULT")
	var r orderJSON
	if err := c.do(ctx, http.MethodPost, "/fapi/v1/order", q, true, &r); err != nil {
		return Order{}, err
	}
	o := r.order()
	if postOnly && o.Status == "EXPIRED" {
		return o, ErrPostOnly
	}
	return o, nil
}

// CancelOrder cancels a regular order. Binance answers -2011 (unknown order)
// when it is no longer open, e.g. it has just filled.
func (c *Client) CancelOrder(ctx context.Context, symbol string, orderID int64) error {
	q := url.Values{}
	q.Set("symbol", symbol)
	q.Set("orderId", strconv.FormatInt(orderID, 10))
	return c.do(ctx, http.MethodDelete, "/fapi/v1/order", q, true, nil)
}

// OpenOrder is an open regular order.
type OpenOrder struct {
	OrderID       int64
	ClientOrderID string
	Symbol        string
	Side          string
	Type          string
	Price         float64
	OrigQty       float64
	ExecutedQty   float64
	ReduceOnly    bool
}

// OpenOrders lists the open regular orders of every symbol.
func (c *Client) OpenOrders(ctx context.Context) ([]OpenOrder, error) {
	var raw []struct {
		OrderID       int64  `json:"orderId"`
		ClientOrderID string `json:"clientOrderId"`
		Symbol        string `json:"symbol"`
		Side          string `json:"side"`
		Type          string `json:"type"`
		Price         string `json:"price"`
		OrigQty       string `json:"origQty"`
		ExecutedQty   string `json:"executedQty"`
		ReduceOnly    bool   `json:"reduceOnly"`
	}
	if err := c.do(ctx, http.MethodGet, "/fapi/v1/openOrders", nil, true, &raw); err != nil {
		return nil, err
	}
	out := make([]OpenOrder, len(raw))
	for i, r := range raw {
		o := OpenOrder{OrderID: r.OrderID, ClientOrderID: r.ClientOrderID, Symbol: r.Symbol, Side: r.Side,
			Type: r.Type, ReduceOnly: r.ReduceOnly}
		o.Price, _ = strconv.ParseFloat(r.Price, 64)
		o.OrigQty, _ = strconv.ParseFloat(r.OrigQty, 64)
		o.ExecutedQty, _ = strconv.ParseFloat(r.ExecutedQty, 64)
		out[i] = o
	}
	return out, nil
}

type orderJSON struct {
	OrderID       int64  `json:"orderId"`
	ClientOrderID string `json:"clientOrderId"`
	Status        string `json:"status"`
	AvgPrice      string `json:"avgPrice"`
	ExecutedQty   string `json:"executedQty"`
}

func (r orderJSON) order() Order {
	o := Order{OrderID: r.OrderID, ClientOrderID: r.ClientOrderID, Status: r.Status}
	o.AvgPrice, _ = strconv.ParseFloat(r.AvgPrice, 64)
	o.ExecutedQty, _ = strconv.ParseFloat(r.ExecutedQty, 64)
	return o
}
