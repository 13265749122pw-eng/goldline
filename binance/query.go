package binance

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// OrderStatus is a regular order as queried.
type OrderStatus struct {
	OrderID     int64
	Status      string // NEW, PARTIALLY_FILLED, FILLED, CANCELED, EXPIRED, ...
	AvgPrice    float64
	ExecutedQty float64
}

// GetOrder queries a regular order of symbol.
func (c *Client) GetOrder(ctx context.Context, symbol string, orderID int64) (OrderStatus, error) {
	q := url.Values{}
	q.Set("symbol", symbol)
	q.Set("orderId", strconv.FormatInt(orderID, 10))
	var r struct {
		OrderID     int64  `json:"orderId"`
		Status      string `json:"status"`
		AvgPrice    string `json:"avgPrice"`
		ExecutedQty string `json:"executedQty"`
	}
	if err := c.do(ctx, http.MethodGet, "/fapi/v1/order", q, true, &r); err != nil {
		return OrderStatus{}, err
	}
	o := OrderStatus{OrderID: r.OrderID, Status: r.Status}
	o.AvgPrice, _ = strconv.ParseFloat(r.AvgPrice, 64)
	o.ExecutedQty, _ = strconv.ParseFloat(r.ExecutedQty, 64)
	return o, nil
}

// GetAlgo queries a conditional order. Its Status is NEW while it waits for
// its trigger; once triggered it moves on (TRIGGERING, TRIGGERED, FINISHED),
// and a cancelled one is CANCELED.
func (c *Client) GetAlgo(ctx context.Context, algoID int64) (AlgoOrder, error) {
	q := url.Values{}
	q.Set("algoId", strconv.FormatInt(algoID, 10))
	var r algoJSON
	if err := c.do(ctx, http.MethodGet, "/fapi/v1/algoOrder", q, true, &r); err != nil {
		return AlgoOrder{}, err
	}
	return r.order(), nil
}

// Fill is one of the account's own trades.
type Fill struct {
	OrderID     int64
	Side        string // BUY or SELL
	Price       float64
	Qty         float64
	RealizedPnL float64 // USDT, on the closing trades
	Commission  float64
	Asset       string // of the commission
	Maker       bool
	Time        time.Time
}

// UserTrades returns the account's trades of symbol from `from` on (Binance
// allows a window of 7 days), oldest first.
func (c *Client) UserTrades(ctx context.Context, symbol string, from time.Time) ([]Fill, error) {
	q := url.Values{}
	q.Set("symbol", symbol)
	q.Set("startTime", strconv.FormatInt(from.UnixMilli(), 10))
	q.Set("limit", "1000")
	var raw []struct {
		OrderID     int64  `json:"orderId"`
		Side        string `json:"side"`
		Price       string `json:"price"`
		Qty         string `json:"qty"`
		RealizedPnL string `json:"realizedPnl"`
		Commission  string `json:"commission"`
		Asset       string `json:"commissionAsset"`
		Maker       bool   `json:"maker"`
		Time        int64  `json:"time"`
	}
	if err := c.do(ctx, http.MethodGet, "/fapi/v1/userTrades", q, true, &raw); err != nil {
		return nil, err
	}
	out := make([]Fill, len(raw))
	for i, r := range raw {
		f := Fill{OrderID: r.OrderID, Side: r.Side, Asset: r.Asset, Maker: r.Maker, Time: time.UnixMilli(r.Time).UTC()}
		f.Price, _ = strconv.ParseFloat(r.Price, 64)
		f.Qty, _ = strconv.ParseFloat(r.Qty, 64)
		f.RealizedPnL, _ = strconv.ParseFloat(r.RealizedPnL, 64)
		f.Commission, _ = strconv.ParseFloat(r.Commission, 64)
		out[i] = f
	}
	return out, nil
}
