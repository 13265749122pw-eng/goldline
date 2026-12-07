package binance

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const accountUpdate = `{"e":"ACCOUNT_UPDATE","E":1780000000100,"T":1780000000099,"a":{"m":"ORDER",` +
	`"B":[{"a":"USDT","wb":"1000","cw":"1000","bc":"0"}],` +
	`"P":[{"s":"BTCUSDT","pa":"-0.004","ep":"47370.5","bep":"0","cr":"0","up":"0","mt":"cross","iw":"0","ps":"BOTH"},` +
	`{"s":"ETHUSDT","pa":"0","ep":"0.0","ps":"BOTH"}]}}`

func TestParseUserEvent(t *testing.T) {
	ev, kind, err := ParseUserEvent([]byte(accountUpdate))
	if err != nil || kind != "ACCOUNT_UPDATE" || ev.Reason != "ORDER" || len(ev.Positions) != 2 {
		t.Fatalf("%+v %q %v", ev, kind, err)
	}
	p := ev.Positions[0]
	if p.Symbol != "BTCUSDT" || p.Amount != -0.004 || p.EntryPrice != 47370.5 || p.Side != "BOTH" ||
		!ev.Time.Equal(time.UnixMilli(1780000000099)) {
		t.Fatalf("%+v", ev)
	}
	if ev.Positions[1].Amount != 0 {
		t.Fatalf("%+v", ev.Positions[1])
	}
	// wrapped in a combined-stream envelope
	if ev, _, err := ParseUserEvent([]byte(`{"stream":"x","data":` + accountUpdate + `}`)); err != nil || len(ev.Positions) != 2 {
		t.Fatalf("%+v %v", ev, err)
	}
	if _, kind, err := ParseUserEvent([]byte(`{"e":"listenKeyExpired","E":1,"listenKey":"k"}`)); err != nil || kind != "listenKeyExpired" {
		t.Fatalf("%q %v", kind, err)
	}
}

func TestUserStream(t *testing.T) {
	var keys, sessions atomic.Int32
	up := websocket.Upgrader{}
	mux := http.NewServeMux()
	mux.HandleFunc("/fapi/v1/listenKey", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-MBX-APIKEY") != "k" {
			w.WriteHeader(401)
			return
		}
		if r.Method == http.MethodPost {
			keys.Add(1)
		}
		w.Write([]byte(`{"listenKey":"lk1"}`))
	})
	// like the demo host: only /ws/<listenKey>
	mux.HandleFunc("/private/ws/lk1", func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		if sessions.Add(1) == 1 {
			c.WriteMessage(websocket.TextMessage, []byte(accountUpdate))
			c.WriteMessage(websocket.TextMessage, []byte(`{"e":"listenKeyExpired","E":1}`))
			return
		}
		c.WriteMessage(websocket.TextMessage, []byte(accountUpdate))
		time.Sleep(time.Second)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	us := &UserStream{Client: New(srv.URL, "k", "s"), WSBase: "ws" + strings.TrimPrefix(srv.URL, "http") + "/private/"}
	if got := us.URL("abc"); !strings.HasSuffix(got, "/private/ws?events=ACCOUNT_UPDATE&listenKey=abc") {
		t.Fatalf("url %s", got)
	}
	var logs []string
	us.Logf = func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var got []string
	us.Run(ctx, func(ev UserEvent) {
		if ev.Connected {
			got = append(got, "connected")
		} else {
			got = append(got, ev.Positions[0].Symbol)
		}
		if len(got) == 4 {
			cancel()
		}
	})
	// an expired key ends the session; the next one starts with a new key
	if strings.Join(got, " ") != "connected BTCUSDT connected BTCUSDT" || keys.Load() != 2 {
		t.Fatalf("events %v keys %d", got, keys.Load())
	}
	if !us.pathForm || !strings.Contains(strings.Join(logs, "\n"), "改用 /ws/<listenKey>") {
		t.Fatalf("no fallback: %v", logs)
	}
	if strings.Contains(strings.Join(logs, "\n"), "lk1") {
		t.Fatalf("listen key in the log: %v", logs)
	}
}
