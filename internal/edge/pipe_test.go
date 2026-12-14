package edge

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestATunnelWhoseCallerEndedLastsWhileTheCallerReadsAndEndsOnceItHangsUp(t *testing.T) {
	t.Parallel()
	listener := testkit.Listen(t)
	defer func() { _ = listener.Close() }()
	dialed, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	caller := dialed.(*net.TCPConn)
	defer func() { _ = caller.Close() }()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	tunnel, container := net.Pipe()
	defer func() { _ = container.Close() }()
	piped := make(chan struct{})
	go func() {
		pipe(conn, conn, conn, tunnel)
		close(piped)
	}()
	if err := caller.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(container, "part"); err != nil {
		t.Fatal(err)
	}
	var part [4]byte
	_ = caller.SetReadDeadline(time.Now().Add(testkit.WaitLimit))
	if _, err := io.ReadFull(caller, part[:]); err != nil || string(part[:]) != "part" {
		t.Fatalf("reply after the caller finished sending: %q, %v", part, err)
	}
	select {
	case <-piped:
		t.Fatal("the tunnel ended while its caller still read")
	default:
	}
	if err := caller.SetLinger(0); err != nil {
		t.Fatal(err)
	}
	if err := caller.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-piped:
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the tunnel outlived its caller")
	}
}
