package edge

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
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
		pipe(t.Context(), conn, conn, conn, tunnel)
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

func TestATunnelWhoseCallerStoppedReadingEndsWithItsServer(t *testing.T) {
	t.Parallel()
	listener := testkit.Listen(t)
	caller, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = caller.Close() }()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.TCPConn).SetWriteBuffer(1); err != nil {
		t.Fatal(err)
	}
	tunnel, container := net.Pipe()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	piped := make(chan struct{})
	go func() {
		pipe(ctx, conn, conn, conn, tunnel)
		close(piped)
	}()
	for chunk := make([]byte, 64<<10); err == nil; {
		_ = container.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
		_, err = container.Write(chunk)
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("filling the caller's buffers: %v", err)
	}
	stop()
	select {
	case <-piped:
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the tunnel outlived its server")
	}
}
