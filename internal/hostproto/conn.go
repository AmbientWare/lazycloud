package hostproto

import (
	"bufio"
	"net"
	"strings"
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
