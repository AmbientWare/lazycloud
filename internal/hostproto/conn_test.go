package hostproto

import (
	"io"
	"net"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func unixPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	conns := make([]*net.UnixConn, 2)
	for n, fd := range fds {
		file := os.NewFile(uintptr(fd), "pair")
		conn, err := net.FileConn(file)
		_ = file.Close()
		if err != nil {
			t.Fatal(err)
		}
		conns[n] = conn.(*net.UnixConn)
		t.Cleanup(func() { _ = conn.Close() })
	}
	return conns[0], conns[1]
}

func TestSpliceEndsOnceASideThatStoppedSendingHangsUp(t *testing.T) {
	listener := testkit.Listen(t)
	defer func() { _ = listener.Close() }()
	app, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close() }()
	served, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = served.Close() }()
	tunnel, caller := unixPair(t)

	spliced := make(chan struct{})
	go func() {
		Splice(t.Context(), tunnel, app.(*net.TCPConn))
		close(spliced)
	}()
	if err := caller.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = served.SetReadDeadline(time.Now().Add(testkit.WaitLimit))
	if _, err := io.ReadAll(served); err != nil {
		t.Fatalf("the app was not told the caller stopped sending: %v", err)
	}
	select {
	case <-spliced:
		t.Fatal("the splice ended while the caller could still receive the app's answer")
	default:
	}
	if err := caller.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-spliced:
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the splice kept the app's connection after the caller hung up")
	}
}
