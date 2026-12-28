package lazycloud

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

// buffered takes a write at once, as a socket does and a net.Pipe does not.
type buffered struct {
	net.Conn
	written chan []byte
	closed  context.Context
	end     context.CancelFunc
}

func buffer(conn net.Conn) *buffered {
	b := &buffered{Conn: conn, written: make(chan []byte, 1024)}
	b.closed, b.end = context.WithCancel(context.Background())
	go func() {
		for {
			select {
			case data := <-b.written:
				if _, err := conn.Write(data); err != nil {
					return
				}
			case <-b.closed.Done():
				return
			}
		}
	}()
	return b
}

func (b *buffered) Write(data []byte) (int, error) {
	select {
	case b.written <- slices.Clone(data):
		return len(data), nil
	case <-b.closed.Done():
		return 0, net.ErrClosed
	}
}

func (b *buffered) Close() error {
	b.end()
	return b.Conn.Close()
}

type pipes chan net.Conn

func (p pipes) Accept() (net.Conn, error) {
	if conn, open := <-p; open {
		return conn, nil
	}
	return nil, net.ErrClosed
}
func (p pipes) Close() error   { return nil }
func (p pipes) Addr() net.Addr { return &net.UnixAddr{} }

func realtimeCaller(t *testing.T, handler func(context.Context, string) (string, error), pinged func() bool) *websocket.Conn {
	t.Helper()
	waiting := make(pipes, 1)
	server := &http.Server{Handler: realtimeHandler(handler)}
	go func() { _ = server.Serve(waiting) }()
	near, far := net.Pipe()
	waiting <- buffer(far)
	client := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return buffer(near), nil }}}
	//nolint:bodyclose // websocket.Dial leaves no response body to close.
	conn, _, err := websocket.Dial(t.Context(), "ws://worker/", &websocket.DialOptions{
		HTTPClient: client, OnPingReceived: func(context.Context, []byte) bool { return pinged() },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.CloseNow()
		close(waiting)
		client.CloseIdleConnections()
	})
	return conn
}

func TestAnIdleRealtimeConnectionIsKeptUntilItsPeerStopsAnswering(t *testing.T) {
	echo := func(_ context.Context, message string) (string, error) { return message, nil }
	t.Run("the peer answers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			last, silent := time.Now(), time.Duration(0)
			conn := realtimeCaller(t, echo, func() bool {
				silent, last = max(silent, time.Since(last)), time.Now()
				return true
			})
			time.AfterFunc(time.Hour, func() { _ = conn.Write(t.Context(), websocket.MessageText, []byte("still here")) })
			if _, data, err := conn.Read(t.Context()); err != nil || string(data) != "still here" {
				t.Fatalf("after an hour: %q, %v", data, err)
			}
			if silent = max(silent, time.Since(last)); silent > time.Minute {
				t.Errorf("nothing was sent for %s", silent)
			}
		})
	})
	t.Run("the peer does not", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			conn := realtimeCaller(t, echo, func() bool { return false })
			if _, _, err := conn.Read(t.Context()); websocket.CloseStatus(err) != websocket.StatusInternalError {
				t.Fatalf("got %v", err)
			}
		})
	})
	t.Run("the handler is behind", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const sent = 3 * waitingMessages
			conn := realtimeCaller(t, func(ctx context.Context, message string) (string, error) {
				return message, pause(ctx, time.Minute)
			}, func() bool { return true })
			go func() {
				for range sent {
					if conn.Write(t.Context(), websocket.MessageText, []byte("work")) != nil {
						return
					}
				}
			}()
			for n := range sent {
				if _, _, err := conn.Read(t.Context()); err != nil {
					t.Fatal(errors.Join(errors.New("the connection ended early"), err), n)
				}
			}
		})
	})
}
