// Проверка остановки до первого обращения к лениво создаваемым соединениям.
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
		t.Fatalf("публичный сокет после Close: %v", err)
	}
	if err = client.privateConn().Reconnect(); !errors.Is(err, ws.ErrConnClosed) {
		t.Fatalf("приватный сокет после Close: %v", err)
	}
}
