/*
FILE: internal/ws/conn_lifetime_test.go

DESCRIPTION:
Unit test of the connection lifetime rule without a server: Start after Close
does not install a supervisor and Subscribe after Close fails. The end-to-end
regression (first caller's ctx cancelled → its own, other and later
subscriptions keep receiving on the same socket) lives in
linears/stream_lifetime_test.go.
*/

package ws

import (
	"context"
	"testing"
	"time"

	"github.com/tonymontanov/go-bybit/v2/internal/auth"
)

func newOfflineConn() *Conn {
	return NewConn(Config{
		URL:                     "ws://127.0.0.1:1",
		HandshakeTimeout:        time.Second,
		ReadTimeout:             time.Second,
		WriteTimeout:            time.Second,
		ReconnectInitialBackoff: 5 * time.Millisecond,
		ReconnectMaxBackoff:     50 * time.Millisecond,
	}, auth.NewSigner("", ""), nil, nil)
}

func TestConn_StartAfterClose_IsNoop(t *testing.T) {
	var c *Conn = newOfflineConn()
	_ = c.Close()
	c.Start(context.Background())
	c.mu.RLock()
	var cancel context.CancelFunc = c.cancel
	c.mu.RUnlock()
	if cancel != nil {
		t.Fatal("Start after Close must not install a supervisor")
	}
	if err := c.Subscribe(&Subscription{Topic: "tickers.BTCUSDT", Handler: func(_, _ string, _ []byte) {}}); err != ErrConnClosed {
		t.Fatalf("Subscribe after Close: got %v, want ErrConnClosed", err)
	}
}
