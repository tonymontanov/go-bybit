/*
FILE: linears/stream_lifetime_test.go

DESCRIPTION:
Regression tests for the lifetime of the shared WS connections. Up to
v2.8.0 the ws.Conn supervisor ran on the ctx of the FIRST Watch* call: when
that ctx was cancelled (a consumer cancels the ctx of one stream on a symbol hot-swap,
or cancels a WatchPositions attempt to resubscribe), the socket closed for good and every other and every
later subscription of the client silently received nothing.

Now the connection lives until StreamClient.Close and a subscription until
Unsubscribe / Close: cancelling the ctx of a Watch* does not remove it (a
consumer that keeps one SDK subscription per fan-out relies on that).

The fake server here behaves like the venue for this purpose: it acks auth
and (un)subscribe, keeps the set of subscribed topics of the connection and
pushes one frame per subscribed topic every topicServerPushPeriod.
*/

package linears

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	bybit "github.com/tonymontanov/go-bybit/v2"
	"github.com/tonymontanov/go-bybit/v2/linears/types"
)

// topicServerPushPeriod — how often the fake pushes a frame per topic.
const topicServerPushPeriod time.Duration = 10 * time.Millisecond

// lifetimeWait — upper bound for any awaited event in these tests.
const lifetimeWait time.Duration = 3 * time.Second

// topicServer — fake Bybit V5 WS endpoint with a per-connection topic set.
type topicServer struct {
	srv     *httptest.Server
	payload func(topic string) any

	mu           sync.Mutex
	conns        int
	unsubscribed []string
}

func newTopicServer(t *testing.T, payload func(topic string) any) *topicServer {
	t.Helper()
	var s *topicServer = &topicServer{payload: payload}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *topicServer) wsURL() string { return "ws" + strings.TrimPrefix(s.srv.URL, "http") }

func (s *topicServer) connCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns
}

func (s *topicServer) sawUnsubscribe(topic string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var i int
	for i = 0; i < len(s.unsubscribed); i++ {
		if s.unsubscribed[i] == topic {
			return true
		}
	}
	return false
}

func (s *topicServer) serve(w http.ResponseWriter, r *http.Request) {
	var c *websocket.Conn
	var err error
	c, err = streamUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.Close() }()
	s.mu.Lock()
	s.conns++
	s.mu.Unlock()

	var writeMu sync.Mutex
	var write = func(v any) {
		var raw []byte
		raw, _ = json.Marshal(v)
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = c.WriteMessage(websocket.TextMessage, raw)
	}

	var topicsMu sync.Mutex
	var topics map[string]bool = make(map[string]bool)
	var done chan struct{} = make(chan struct{})
	defer close(done)

	go func() {
		var ticker *time.Ticker = time.NewTicker(topicServerPushPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
			}
			topicsMu.Lock()
			var list []string = make([]string, 0, len(topics))
			var topic string
			for topic = range topics {
				list = append(list, topic)
			}
			topicsMu.Unlock()
			var i int
			for i = 0; i < len(list); i++ {
				write(map[string]any{
					"topic": list[i], "type": "snapshot",
					"ts": time.Now().UnixMilli(), "data": s.payload(list[i]),
				})
			}
		}
	}()

	for {
		var raw []byte
		_, raw, err = c.ReadMessage()
		if err != nil {
			return
		}
		// args of auth mix strings and a number, so decode them loosely.
		var op struct {
			Op   string `json:"op"`
			Args []any  `json:"args"`
		}
		if json.Unmarshal(raw, &op) != nil {
			continue
		}
		var args []string = make([]string, 0, len(op.Args))
		var arg any
		for _, arg = range op.Args {
			if str, ok := arg.(string); ok {
				args = append(args, str)
			}
		}
		switch op.Op {
		case "auth":
			write(map[string]any{"op": "auth", "success": true, "conn_id": "C"})
		case "subscribe":
			topicsMu.Lock()
			var i int
			for i = 0; i < len(args); i++ {
				topics[args[i]] = true
			}
			topicsMu.Unlock()
			write(map[string]any{"op": "subscribe", "success": true})
		case "unsubscribe":
			topicsMu.Lock()
			var i int
			for i = 0; i < len(args); i++ {
				delete(topics, args[i])
			}
			topicsMu.Unlock()
			s.mu.Lock()
			s.unsubscribed = append(s.unsubscribed, args...)
			s.mu.Unlock()
			write(map[string]any{"op": "unsubscribe", "success": true})
		}
	}
}

// newLifetimeTestClient builds a *linears.Client wired to the given
// endpoints (empty URL — the default, never dialled in the test).
func newLifetimeTestClient(t *testing.T, publicURL, privateURL string) *Client {
	t.Helper()
	var cfg bybit.Config = bybit.DefaultConfig()
	cfg.APIKey = "TESTKEY1234567890"
	cfg.SecretKey = "testsecret"
	if publicURL != "" {
		cfg.WS.PublicLinearURL = publicURL
	}
	if privateURL != "" {
		cfg.WS.PrivateURL = privateURL
	}
	cfg.WS.HandshakeTimeout = time.Second
	cfg.WS.ReadTimeout = 3 * time.Second
	cfg.WS.WriteTimeout = time.Second
	cfg.WS.PingInterval = 0
	cfg.WS.AuthExpiresWindow = time.Second
	cfg.WS.AuthTimeout = 2 * time.Second
	cfg.WS.ReconnectInitialBackoff = 5 * time.Millisecond
	cfg.WS.ReconnectMaxBackoff = 50 * time.Millisecond
	cfg.WS.ReconnectJitter = 0

	var bc *bybit.Client
	var err error
	bc, err = bybit.NewClient(cfg)
	if err != nil {
		t.Fatalf("bybit.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = bc.Close() })
	var lc *Client = bc.Linears().(*Client)
	t.Cleanup(func() { _ = lc.Stream().Close() })
	return lc
}

// waitCount waits until counter exceeds above.
func waitCount(counter *atomic.Int64, above int64) bool {
	var deadline time.Time = time.Now().Add(lifetimeWait)
	for time.Now().Before(deadline) {
		if counter.Load() > above {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func tickerPayload(topic string) any {
	return map[string]any{"symbol": strings.TrimPrefix(topic, "tickers."), "lastPrice": "1"}
}

// The first Watch* opened the public connection; cancelling its ctx must not
// close the connection nor remove any subscription: its own handler, the
// second subscription and a new one made after the cancel all receive, no
// unsubscribe goes on the wire, and the socket is not redialled.
func TestStream_FirstCallerCtxCancel_KeepsPublicConnection(t *testing.T) {
	var srv *topicServer = newTopicServer(t, tickerPayload)
	var lc *Client = newLifetimeTestClient(t, srv.wsURL(), "")

	var first, second, third atomic.Int64
	var ctx1, cancel1 = context.WithCancel(context.Background())
	defer cancel1()
	var ctx2, cancel2 = context.WithCancel(context.Background())
	defer cancel2()
	var ctx3, cancel3 = context.WithCancel(context.Background())
	defer cancel3()

	if err := lc.Stream().WatchTicker(ctx1, "BTCUSDT",
		func(types.TickerUpdate) { first.Add(1) }, nil); err != nil {
		t.Fatalf("WatchTicker BTCUSDT: %v", err)
	}
	if !waitCount(&first, 0) {
		t.Fatal("first subscription got no push")
	}
	if err := lc.Stream().WatchTicker(ctx2, "ETHUSDT",
		func(types.TickerUpdate) { second.Add(1) }, nil); err != nil {
		t.Fatalf("WatchTicker ETHUSDT: %v", err)
	}
	if !waitCount(&second, 0) {
		t.Fatal("second subscription got no push")
	}

	// The caller that opened the connection goes away.
	cancel1()
	time.Sleep(5 * topicServerPushPeriod)
	var afterCancel int64 = second.Load()
	if !waitCount(&second, afterCancel+2) {
		t.Fatal("second subscription stopped receiving after the first caller's ctx was cancelled")
	}
	// The cancelled caller's own subscription stays: it lives until
	// Unsubscribe / Close.
	var firstAfterCancel int64 = first.Load()
	if !waitCount(&first, firstAfterCancel+2) {
		t.Fatal("subscription of the cancelled caller stopped receiving")
	}
	if srv.sawUnsubscribe("tickers.BTCUSDT") {
		t.Fatal("cancelling a Watch* ctx sent an unsubscribe")
	}

	// A new subscription on the same (still running) connection.
	if err := lc.Stream().WatchTicker(ctx3, "SOLUSDT",
		func(types.TickerUpdate) { third.Add(1) }, nil); err != nil {
		t.Fatalf("WatchTicker SOLUSDT: %v", err)
	}
	if !waitCount(&third, 0) {
		t.Fatal("subscription made after the cancel got no push")
	}
	if srv.connCount() != 1 {
		t.Fatalf("connection was redialled: %d connections, want 1", srv.connCount())
	}
}

func privateLifetimePayload(topic string) any {
	switch topic {
	case "position":
		return []map[string]any{{"category": "linear", "symbol": "BTCUSDT", "side": "Buy", "size": "1"}}
	case "order":
		return []map[string]any{{"category": "linear", "symbol": "BTCUSDT", "orderId": "1", "orderStatus": "New"}}
	default:
		return nil
	}
}

// The resubscribe path: WatchPositions opened the private connection
// and its ctx is cancelled to resubscribe. The order stream on the same
// socket must survive, the position subscription stays until it is replaced,
// and a fresh WatchPositions must receive on the same socket.
func TestStream_FirstCallerCtxCancel_KeepsPrivateConnection(t *testing.T) {
	var srv *topicServer = newTopicServer(t, privateLifetimePayload)
	var lc *Client = newLifetimeTestClient(t, "", srv.wsURL())

	var positions, orders, positionsAgain atomic.Int64
	var ctxPos, cancelPos = context.WithCancel(context.Background())
	defer cancelPos()
	var ctxOrd, cancelOrd = context.WithCancel(context.Background())
	defer cancelOrd()
	var ctxPos2, cancelPos2 = context.WithCancel(context.Background())
	defer cancelPos2()

	if err := lc.Stream().WatchPositions(ctxPos,
		func(types.PositionInfo) { positions.Add(1) }, nil); err != nil {
		t.Fatalf("WatchPositions: %v", err)
	}
	if !waitCount(&positions, 0) {
		t.Fatal("positions got no push")
	}
	if err := lc.Stream().WatchOrders(ctxOrd,
		func(types.OrderInfo) { orders.Add(1) }, nil); err != nil {
		t.Fatalf("WatchOrders: %v", err)
	}
	if !waitCount(&orders, 0) {
		t.Fatal("orders got no push")
	}

	cancelPos()
	time.Sleep(5 * topicServerPushPeriod)
	var afterCancel int64 = orders.Load()
	if !waitCount(&orders, afterCancel+2) {
		t.Fatal("order stream stopped after the WatchPositions ctx was cancelled")
	}
	var positionsAfterCancel int64 = positions.Load()
	if !waitCount(&positions, positionsAfterCancel+2) {
		t.Fatal("position subscription of the cancelled caller stopped receiving")
	}
	if srv.sawUnsubscribe("position") {
		t.Fatal("cancelling a Watch* ctx sent an unsubscribe")
	}

	// The resubscribe replaces the handler of the topic on the same socket.
	if err := lc.Stream().WatchPositions(ctxPos2,
		func(types.PositionInfo) { positionsAgain.Add(1) }, nil); err != nil {
		t.Fatalf("WatchPositions again: %v", err)
	}
	if !waitCount(&positionsAgain, 0) {
		t.Fatal("re-subscribed positions got no push")
	}
	if srv.connCount() != 1 {
		t.Fatalf("connection was redialled: %d connections, want 1", srv.connCount())
	}
}
