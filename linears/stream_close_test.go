// Verify shutdown before the lazily created connections are first accessed.
package linears

import (
	"errors"
	"testing"

	bybit "github.com/tonymontanov/go-bybit/v2"
	"github.com/tonymontanov/go-bybit/v2/internal/ws"
)

func TestStreamCloseBeforeFirstWatch(t *testing.T) {
	var parent *bybit.Client
	var err error
	parent, err = bybit.NewClient(bybit.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	var client *Client = NewClient(parent)
	if err = client.Stream().Close(); err != nil {
		t.Fatal(err)
	}
	if err = client.publicConn().Reconnect(); !errors.Is(err, ws.ErrConnClosed) {
		t.Fatalf("public socket after Close: %v", err)
	}
	if err = client.privateConn().Reconnect(); !errors.Is(err, ws.ErrConnClosed) {
		t.Fatalf("private socket after Close: %v", err)
	}
}
