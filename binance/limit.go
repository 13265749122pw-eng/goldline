package binance

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Rate limiting. Binance bans an IP that keeps exceeding the request weight
// per minute, and rejects orders above its order rate. The client spends at
// most limitShare of each:
//   - request weight: every response reports the weight used in the current
//     minute (X-MBX-USED-WEIGHT-1M); past the budget, requests wait for the
//     next minute;
//   - orders (placing and cancelling): spaced evenly;
//   - a 429 or 418 answer pauses every request for its Retry-After.
//
// The limits come from ExchangeInfo; until it is called, conservative
// defaults apply.

const limitShare = 0.8

type limiter struct {
	weightLimit int // per minute
	usedWeight  int
	usedAt      time.Time
	orderGap    time.Duration
	nextOrder   time.Time
	pauseUntil  time.Time
}

func defaultLimiter() limiter {
	return limiter{weightLimit: 2400, orderGap: orderGap(300, 1200)}
}

// orderGap spaces orders to stay within both order limits.
func orderGap(per10s, perMin int) time.Duration {
	gap := time.Duration(0)
	if per10s > 0 {
		gap = max(gap, time.Duration(float64(10*time.Second)/(limitShare*float64(per10s))))
	}
	if perMin > 0 {
		gap = max(gap, time.Duration(float64(time.Minute)/(limitShare*float64(perMin))))
	}
	return gap
}

func isOrderRequest(method, path string) bool {
	return (method == http.MethodPost || method == http.MethodDelete) &&
		(path == "/fapi/v1/order" || path == "/fapi/v1/algoOrder")
}

// wait blocks until the request may be sent.
func (c *Client) wait(ctx context.Context, method, path string) error {
	c.mu.Lock()
	now := time.Now()
	until := c.lim.pauseUntil
	if c.lim.weightLimit > 0 && c.lim.usedWeight >= int(limitShare*float64(c.lim.weightLimit)) &&
		c.lim.usedAt.Truncate(time.Minute).Equal(now.Truncate(time.Minute)) {
		next := now.Truncate(time.Minute).Add(time.Minute + 500*time.Millisecond)
		if next.After(until) {
			until = next
		}
		c.lim.usedWeight = 0 // whoever waits for the next minute starts it afresh
	}
	if isOrderRequest(method, path) && c.lim.orderGap > 0 {
		slot := latest(now, c.lim.nextOrder, until)
		c.lim.nextOrder = slot.Add(c.lim.orderGap)
		until = slot
	}
	c.mu.Unlock()

	if d := time.Until(until); d > 0 {
		if d > 5*time.Second && c.Logf != nil {
			c.Logf("binance: 接近频率限制，暂停 %s", d.Round(time.Second))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
	return nil
}

// observe records the weight a response reports, and pauses after a 429/418.
func (c *Client) observe(resp *http.Response) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if w, err := strconv.Atoi(resp.Header.Get("X-Mbx-Used-Weight-1m")); err == nil {
		c.lim.usedWeight, c.lim.usedAt = w, time.Now()
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusTeapot {
		pause := time.Minute
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
			pause = time.Duration(s) * time.Second
		}
		c.lim.pauseUntil = time.Now().Add(pause)
		if c.Logf != nil {
			c.Logf("binance: HTTP %d 请求过于频繁，暂停 %s", resp.StatusCode, pause)
		}
	}
}

type rateLimit struct {
	Type   string `json:"rateLimitType"`
	Unit   string `json:"interval"`
	Number int    `json:"intervalNum"`
	Limit  int    `json:"limit"`
}

func (c *Client) setLimits(limits []rateLimit) {
	var weight, per10s, perMin int
	for _, l := range limits {
		span := l.Number
		switch strings.ToUpper(l.Unit) {
		case "SECOND":
		case "MINUTE":
			span *= 60
		default:
			continue
		}
		switch {
		case l.Type == "REQUEST_WEIGHT" && span == 60:
			weight = l.Limit
		case l.Type == "ORDERS" && span == 10:
			per10s = l.Limit
		case l.Type == "ORDERS" && span == 60:
			perMin = l.Limit
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if weight > 0 {
		c.lim.weightLimit = weight
	}
	if per10s > 0 || perMin > 0 {
		c.lim.orderGap = orderGap(per10s, perMin)
	}
}

func latest(ts ...time.Time) time.Time {
	var out time.Time
	for _, t := range ts {
		if t.After(out) {
			out = t
		}
	}
	return out
}
