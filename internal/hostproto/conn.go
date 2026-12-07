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

// Splice copies between a and b until both directions end or ctx does, and
// closes both. When one stops sending, the other is told so and may still
// answer.
func Splice(ctx context.Context, a, b Stream) {
	stop := context.AfterFunc(ctx, func() {
		_ = a.Close()
		_ = b.Close()
	})
	defer stop()
	var copies sync.WaitGroup
	copies.Go(func() {
		_, _ = io.Copy(b, a)
		_ = b.CloseWrite()
	})
	copies.Go(func() {
		_, _ = io.Copy(a, b)
		_ = a.CloseWrite()
	})
	copies.Wait()
	_ = a.Close()
	_ = b.Close()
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
