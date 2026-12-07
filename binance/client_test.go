package binance

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestFloorToStep(t *testing.T) {
	for _, c := range []struct {
		v    float64
		step string
		want string
	}{
		{0.0263, "0.001", "0.026"},
		{0.03, "0.001", "0.030"},
		{12.99, "1", "12"},
		{1.23456, "0.0100", "1.23"},
		{0.29999999999, "0.1", "0.3"}, // float noise does not lose a step
	} {
		if got, _ := FloorToStep(c.v, c.step); got != c.want {
			t.Errorf("FloorToStep(%v, %q) = %q, want %q", c.v, c.step, got, c.want)
		}
	}
}

func TestQuantity(t *testing.T) {
	s := Symbol{Symbol: "XAUUSDT", StepSize: "0.001", MinQty: 0.001, MinNotional: 5}
	qs, q, err := s.Quantity(100, 3795.95)
	if err != nil || qs != "0.026" || q != 0.026 {
		t.Fatalf("got %q %v %v", qs, q, err)
	}
	if _, _, err := s.Quantity(3, 3795.95); err == nil {
		t.Fatal("below min notional must fail")
	}
}

func TestSignedMarketOrder(t *testing.T) {
	var form url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/fapi/v1/order" || r.Method != http.MethodPost || r.Header.Get("X-MBX-APIKEY") != "k" {
			http.Error(w, `{"code":-1,"msg":"bad request"}`, 400)
			return
		}
		b, _ := io.ReadAll(r.Body)
		form, _ = url.ParseQuery(string(b))
		io.WriteString(w, `{"orderId":42,"clientOrderId":"gl-1","status":"FILLED","avgPrice":"3796.10","executedQty":"0.026"}`)
	}))
	defer srv.Close()

	c := New(srv.URL, "k", "s")
	o, err := c.MarketOrder(context.Background(), "XAUUSDT", "BUY", "0.026", false, "gl-1")
	if err != nil {
		t.Fatal(err)
	}
	if o.OrderID != 42 || o.AvgPrice != 3796.10 || o.ExecutedQty != 0.026 {
		t.Fatalf("order %+v", o)
	}
	if form.Get("type") != "MARKET" || form.Get("quantity") != "0.026" || form.Get("reduceOnly") != "" {
		t.Fatalf("form %v", form)
	}
	// the signature is the HMAC of everything before it
	sig := form.Get("signature")
	raw := form
	raw.Del("signature")
	mac := hmac.New(sha256.New, []byte("s"))
	mac.Write([]byte(raw.Encode()))
	if sig != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatal("bad signature")
	}
}

func TestAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		io.WriteString(w, `{"code":-2022,"msg":"ReduceOnly Order is rejected."}`)
	}))
	defer srv.Close()
	_, err := New(srv.URL, "k", "s").MarketOrder(context.Background(), "XAUUSDT", "SELL", "1", true, "")
	if Code(err) != -2022 || !strings.Contains(err.Error(), "ReduceOnly") {
		t.Fatalf("err %v", err)
	}
}

func TestPrice(t *testing.T) {
	s := Symbol{TickSize: "0.01"}
	for _, c := range []struct {
		in   float64
		want string
	}{{3802.3, "3802.30"}, {3802.304, "3802.30"}, {3802.306, "3802.31"}, {0.1 + 0.2, "0.30"}} {
		if got, _ := s.Price(c.in); got != c.want {
			t.Errorf("Price(%v) = %q, want %q", c.in, got, c.want)
		}
	}
	if got, _ := (Symbol{TickSize: "0.0000001"}).Price(0.0034506); got != "0.0034506" {
		t.Errorf("small tick: %q", got)
	}
}

func TestStopMarket(t *testing.T) {
	var method, path string
	var form url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		b, _ := io.ReadAll(r.Body)
		form, _ = url.ParseQuery(string(b))
		if r.Method == http.MethodGet {
			io.WriteString(w, `[{"algoId":7,"clientAlgoId":"gle-x","symbol":"BTCUSDT","side":"SELL","orderType":"STOP_MARKET","algoStatus":"NEW","triggerPrice":"45000.0","quantity":"0.004","reduceOnly":true}]`)
			return
		}
		io.WriteString(w, `{"algoId":7,"clientAlgoId":"gle-x","symbol":"BTCUSDT","side":"BUY","orderType":"STOP_MARKET","algoStatus":"NEW","triggerPrice":"47360.1","quantity":"0.004","reduceOnly":false}`)
	}))
	defer srv.Close()
	c := New(srv.URL, "k", "s")
	ctx := context.Background()

	o, err := c.StopMarket(ctx, "BTCUSDT", "BUY", "0.004", "47360.1", false, "gle-x")
	if err != nil || o.AlgoID != 7 || o.TriggerPrice != 47360.1 || o.Status != "NEW" {
		t.Fatalf("order %+v %v", o, err)
	}
	if method != "POST" || path != "/fapi/v1/algoOrder" || form.Get("algoType") != "CONDITIONAL" ||
		form.Get("type") != "STOP_MARKET" || form.Get("triggerPrice") != "47360.1" || form.Get("reduceOnly") != "" {
		t.Fatalf("%s %s %v", method, path, form)
	}

	if err := c.CancelAlgo(ctx, 7); err != nil || method != "DELETE" || path != "/fapi/v1/algoOrder" {
		t.Fatalf("cancel %s %s %v", method, path, err)
	}

	open, err := c.OpenAlgoOrders(ctx)
	if err != nil || len(open) != 1 || !open[0].ReduceOnly || open[0].Quantity != 0.004 || path != "/fapi/v1/openAlgoOrders" {
		t.Fatalf("open %+v %v", open, err)
	}
}

func TestRateLimits(t *testing.T) {
	c := New("http://x", "", "")
	c.setLimits([]rateLimit{
		{Type: "REQUEST_WEIGHT", Unit: "MINUTE", Number: 1, Limit: 6000},
		{Type: "ORDERS", Unit: "MINUTE", Number: 1, Limit: 1200},
		{Type: "ORDERS", Unit: "SECOND", Number: 10, Limit: 300},
	})
	if c.lim.weightLimit != 6000 || c.lim.orderGap != 62500*time.Microsecond {
		t.Fatalf("limits %+v", c.lim)
	}

	// orders are spaced by the gap
	ctx := context.Background()
	start := time.Now()
	for i := 0; i < 4; i++ {
		c.wait(ctx, http.MethodPost, "/fapi/v1/algoOrder")
	}
	if d := time.Since(start); d < 180*time.Millisecond {
		t.Fatalf("4 orders in %s", d)
	}
	// market data is not spaced
	start = time.Now()
	for i := 0; i < 10; i++ {
		c.wait(ctx, http.MethodGet, "/fapi/v1/klines")
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("klines waited %s", d)
	}

	// over 80% of the weight: wait for the next minute
	resp := &http.Response{StatusCode: 200, Header: http.Header{}}
	resp.Header.Set("X-MBX-USED-WEIGHT-1M", "4900")
	c.observe(resp)
	ctx2, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := c.wait(ctx2, http.MethodGet, "/fapi/v1/klines"); err == nil {
		t.Fatal("must wait for the next minute")
	}
}
