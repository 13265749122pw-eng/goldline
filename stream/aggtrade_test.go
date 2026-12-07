package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"goldline/data"
)

func event(id int64) []byte { return eventOf("XAUUSDT", id) }

func eventOf(symbol string, id int64) []byte {
	b, _ := json.Marshal(map[string]any{
		"e": "aggTrade", "E": 1, "a": id, "s": symbol, "p": fmt.Sprintf("%d.5", 3000+id), "q": "0.01",
		"f": id * 10, "l": id * 10, "T": 1796544227280 + id, "m": id%2 == 0,
	})
	return b
}

// fakeBinance serves a WebSocket whose n-th connection sends sessions[n] and
// then closes, and a REST aggTrades endpoint that has every trade up to 1000.
func fakeBinance(t *testing.T, sessions ...[]int64) (*httptest.Server, *[]int64) {
	var restCalls []int64
	conns := 0
	upgrader := websocket.Upgrader{}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		if conns >= len(sessions) {
			time.Sleep(5 * time.Second)
			return
		}
		wsIDs := sessions[conns]
		conns++
		for _, id := range wsIDs {
			c.WriteMessage(websocket.TextMessage, event(id))
		}
		time.Sleep(200 * time.Millisecond) // let the client read, then drop the connection
	})
	mux.HandleFunc("/fapi/v1/aggTrades", func(w http.ResponseWriter, r *http.Request) {
		from, _ := strconv.ParseInt(r.URL.Query().Get("fromId"), 10, 64)
		restCalls = append(restCalls, from)
		var out []map[string]any
		for id := from; id < from+3 && id <= 1000; id++ { // small pages to exercise paging
			var m map[string]any
			json.Unmarshal(event(id), &m)
			delete(m, "e")
			out = append(out, m)
		}
		json.NewEncoder(w).Encode(out)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &restCalls
}

func newTestStream(srv *httptest.Server, lastID int64) *AggTrades {
	return &AggTrades{
		Symbol:   "XAUUSDT",
		LastID:   lastID,
		wsURL:    "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws",
		RestBase: srv.URL,
	}
}

var errEnough = errors.New("enough")

func collect(t *testing.T, s *AggTrades, n int) []data.Tick {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got []data.Tick
	err := s.Run(ctx, func(tk data.Tick) error {
		got = append(got, tk)
		if len(got) == n {
			return errEnough
		}
		return nil
	})
	if !errors.Is(err, errEnough) {
		t.Fatalf("Run: %v (got %d ticks)", err, len(got))
	}
	return got
}

func ids(ts []data.Tick) []int64 {
	var out []int64
	for _, t := range ts {
		out = append(out, t.ID)
	}
	return out
}

func TestBackfillsGapInOrder(t *testing.T) {
	// resuming after 100, the socket starts at 108: 101..107 come from REST
	srv, calls := fakeBinance(t, []int64{108, 109, 110})
	got := collect(t, newTestStream(srv, 100), 10)
	if fmt.Sprint(ids(got)) != "[101 102 103 104 105 106 107 108 109 110]" {
		t.Fatalf("got %v", ids(got))
	}
	if fmt.Sprint(*calls) != "[101 104 107]" {
		t.Fatalf("REST pages %v", *calls)
	}
	tk := got[0]
	if tk.Price != 3101.5 || tk.Qty != 0.01 || tk.FirstID != 1010 || tk.BuyerMaker {
		t.Fatalf("bad tick %+v", tk)
	}
}

func TestSkipsDuplicates(t *testing.T) {
	srv, calls := fakeBinance(t, []int64{5, 5, 4, 6})
	got := collect(t, newTestStream(srv, 0), 2)
	if fmt.Sprint(ids(got)) != "[5 6]" {
		t.Fatalf("got %v", ids(got))
	}
	if len(*calls) != 0 {
		t.Fatalf("no backfill expected without a known last ID, got %v", *calls)
	}
}

func TestReconnectsAndBackfills(t *testing.T) {
	// the first connection drops after 3; the second resumes at 6 and repeats
	// 3: 4 and 5 come from REST, nothing is delivered twice
	srv, calls := fakeBinance(t, []int64{1, 2, 3}, []int64{3, 6, 7})
	s := newTestStream(srv, 0)
	got := collect(t, s, 7)
	if fmt.Sprint(ids(got)) != "[1 2 3 4 5 6 7]" {
		t.Fatalf("got %v", ids(got))
	}
	if fmt.Sprint(*calls) != "[4]" {
		t.Fatalf("REST pages %v", *calls)
	}
}

func TestParseEvent(t *testing.T) {
	tk, err := parseEvent([]byte(`{"e":"aggTrade","E":1796544227431,"a":118956434,"s":"XAUUSDT","p":"3795.95","q":"0.093","nq":"0.093","f":275683603,"l":275683603,"T":1796544227280,"m":true,"st":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if tk.ID != 118956434 || tk.Price != 3795.95 || tk.Qty != 0.093 || !tk.BuyerMaker ||
		!tk.Time.Equal(time.UnixMilli(1796544227280)) {
		t.Fatalf("bad tick %+v", tk)
	}
	// combined-stream envelope
	tk, err = parseEvent([]byte(`{"stream":"btcusdt@aggTrade","data":{"e":"aggTrade","E":1,"a":7,"s":"BTCUSDT","p":"45789.50","q":"0.003","f":1,"l":2,"T":1796564566993,"m":false}}`))
	if err != nil || tk.Symbol != "BTCUSDT" || tk.ID != 7 || tk.Price != 45789.5 {
		t.Fatalf("envelope: %+v %v", tk, err)
	}
	if _, err := parseEvent([]byte(`{"e":"kline"}`)); err == nil {
		t.Fatal("non-aggTrade events must be rejected")
	}
}

func TestMultipleSymbolsBackfillPerSymbol(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var restCalls []string
	mux := http.NewServeMux()
	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("streams"); got != "xauusdt@aggTrade/btcusdt@aggTrade" {
			t.Errorf("streams=%q", got)
		}
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for _, m := range []struct {
			sym string
			id  int64
		}{{"XAUUSDT", 11}, {"BTCUSDT", 500}, {"XAUUSDT", 12}, {"BTCUSDT", 503}} {
			env, _ := json.Marshal(map[string]any{"stream": strings.ToLower(m.sym) + "@aggTrade", "data": json.RawMessage(eventOf(m.sym, m.id))})
			c.WriteMessage(websocket.TextMessage, env)
		}
		time.Sleep(time.Second)
	})
	mux.HandleFunc("/fapi/v1/aggTrades", func(w http.ResponseWriter, r *http.Request) {
		sym := r.URL.Query().Get("symbol")
		from, _ := strconv.ParseInt(r.URL.Query().Get("fromId"), 10, 64)
		restCalls = append(restCalls, fmt.Sprintf("%s@%d", sym, from))
		var out []map[string]any
		for id := from; id < from+10; id++ {
			var m map[string]any
			json.Unmarshal(eventOf(sym, id), &m)
			delete(m, "e")
			delete(m, "s")
			out = append(out, m)
		}
		json.NewEncoder(w).Encode(out)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	s := &AggTrades{
		Symbols:  []string{"xauusdt", "BTCUSDT"},
		LastIDs:  map[string]int64{"XAUUSDT": 10, "BTCUSDT": 499},
		WSBase:   "ws" + strings.TrimPrefix(srv.URL, "http"),
		RestBase: srv.URL,
	}
	got := collect(t, s, 6) // the 6th call stops Run, so 503 is not marked delivered
	var seq []string
	for _, tk := range got {
		seq = append(seq, fmt.Sprintf("%s@%d", tk.Symbol, tk.ID))
	}
	want := "[XAUUSDT@11 BTCUSDT@500 XAUUSDT@12 BTCUSDT@501 BTCUSDT@502 BTCUSDT@503]"
	if fmt.Sprint(seq) != want {
		t.Fatalf("got %v, want %s", seq, want)
	}
	if fmt.Sprint(restCalls) != "[BTCUSDT@501]" {
		t.Fatalf("REST calls %v", restCalls)
	}
	if s.LastIDs["BTCUSDT"] != 502 || s.LastIDs["XAUUSDT"] != 12 {
		t.Fatalf("last IDs %v", s.LastIDs)
	}
}
