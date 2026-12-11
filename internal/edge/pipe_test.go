package edge

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// quietTunnel is a container that sends only what the test hands it and
// never closes on its own.
type quietTunnel struct {
	reply  chan []byte
	closed chan struct{}
	once   sync.Once
}

func (q *quietTunnel) Read(p []byte) (int, error) {
	select {
	case data := <-q.reply:
		return copy(p, data), nil
	case <-q.closed:
		return 0, io.ErrClosedPipe
	}
}

func (q *quietTunnel) Write(p []byte) (int, error) { return len(p), nil }

func (q *quietTunnel) CloseWrite() error { return nil }

func (q *quietTunnel) Close() error {
	q.once.Do(func() { close(q.closed) })
	return nil
}

func TestATunnelWhoseCallerEndedLastsWhileItsContainerSendsAndNoLonger(t *testing.T) {
	t.Parallel()
	const quiet = time.Second
	for _, tc := range []struct {
		name  string
		parts int
	}{
		{name: "a container that says nothing"},
		// The reply takes longer than the bound in all, and no part of it
		// leaves the container quiet for that long.
		{name: "a container that replies in parts", parts: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			listener := testkit.Listen(t)
			caller, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = caller.Close() })
			conn, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			tunnel := &quietTunnel{reply: make(chan []byte), closed: make(chan struct{})}
			piped := make(chan struct{})
			go func() {
				pipe(conn, conn, tunnel, quiet)
				close(piped)
			}()
			if err := caller.(*net.TCPConn).CloseWrite(); err != nil {
				t.Fatal(err)
			}
			if err := caller.SetReadDeadline(time.Now().Add(testkit.WaitLimit)); err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			for range tc.parts {
				time.Sleep(quiet / 5)
				select {
				case tunnel.reply <- []byte("part"):
				case <-tunnel.closed:
					t.Fatalf("the tunnel was closed %s after its caller ended, while its container still sent", time.Since(began))
				}
			}
			reply := make([]byte, tc.parts*len("part"))
			if _, err := io.ReadFull(caller, reply); err != nil {
				t.Fatalf("the caller read %q of the reply, then %v", reply, err)
			}
			select {
			case <-piped:
			case <-time.After(testkit.WaitLimit):
				t.Fatal("the tunnel stayed open though its caller had ended and its container sent nothing more")
			}
			if rest, err := io.ReadAll(caller); err != nil || len(rest) != 0 {
				t.Fatalf("after the tunnel closed the caller read %q, %v", rest, err)
			}
		})
	}
}
