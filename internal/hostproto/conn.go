package hostproto

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// BufferedConn is a connection whose first bytes were already read into
// Reader, such as one taken over after an HTTP upgrade.
type BufferedConn struct {
	net.Conn
	Reader *bufio.Reader
}

func (c *BufferedConn) Read(p []byte) (int, error) {
	return c.Reader.Read(p) //nolint:wrapcheck // Readers compare io.EOF.
}

// SyscallConn reaches the connection's descriptor when it has one.
func (c *BufferedConn) SyscallConn() (syscall.RawConn, error) {
	conn, ok := c.Conn.(syscall.Conn)
	if !ok {
		return nil, fmt.Errorf("a %T has no descriptor", c.Conn)
	}
	return conn.SyscallConn() //nolint:wrapcheck // the embedded connection's own answer
}

// CloseWrite half-closes the connection when it supports that.
func (c *BufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// LoopbackAddress reports whether address, a host or host:port, is this
// machine: localhost or a loopback IP.
func LoopbackAddress(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// LocalName reports whether host is a name the control plane takes for a
// machine's own: a loopback address, or localhost or a name under it in any
// case.
func LocalName(host string) bool {
	name := strings.ToLower(host)
	return LoopbackAddress(name) || strings.HasSuffix(name, ".localhost")
}

// Stream is a connection each end of which can stop sending while it still
// receives.
type Stream interface {
	io.ReadWriteCloser
	CloseWrite() error
}

// Splice copies between a and b until both directions end, a side that
// stopped sending also stops receiving, or ctx ends, and closes both. When
// one stops sending, the other is told so and may still answer.
func Splice(ctx context.Context, a, b Stream) {
	stop := context.AfterFunc(ctx, func() {
		_ = a.Close()
		_ = b.Close()
	})
	defer stop()
	hungUp := make(chan struct{}, 2)
	relay := func(dst, src Stream) {
		_, _ = io.Copy(dst, src)
		_ = dst.CloseWrite()
		if AwaitHangup(src) {
			hungUp <- struct{}{}
		}
	}
	var copies sync.WaitGroup
	copies.Go(func() { relay(b, a) })
	copies.Go(func() { relay(a, b) })
	copied := make(chan struct{})
	go func() {
		copies.Wait()
		close(copied)
	}()
	select {
	case <-copied:
	case <-hungUp:
	}
	_ = a.Close()
	_ = b.Close()
	<-copied
}

// AwaitHangup waits until the peer of c, a socket whose peer stopped
// sending, also stops receiving, and reports whether it did. It reports
// false at once when c has no descriptor, and once c closes. A TCP peer that
// closes shows as hung up only once it resets the connection or stops
// answering keepalives.
func AwaitHangup(c any) bool {
	conn, ok := c.(syscall.Conn)
	if !ok {
		return false
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	hungUp := false
	err = raw.Read(func(fd uintptr) bool {
		fds := []unix.PollFd{{Fd: int32(fd)}} //nolint:gosec // a descriptor fits an int32
		if _, err := unix.Poll(fds, 0); err != nil {
			return false
		}
		hungUp = fds[0].Revents&(unix.POLLHUP|unix.POLLERR) != 0
		return hungUp
	})
	return err == nil && hungUp
}

// RouteSource is the address this machine sends from to reach address, a
// host:port. It dials UDP, which sends nothing and only picks the route.
func RouteSource(ctx context.Context, network, address string) (netip.Addr, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("find the route to %s: %w", address, err)
	}
	defer func() { _ = conn.Close() }()
	local, err := netip.ParseAddrPort(conn.LocalAddr().String())
	if err != nil {
		return netip.Addr{}, fmt.Errorf("read the route's address: %w", err)
	}
	return local.Addr().Unmap(), nil
}
