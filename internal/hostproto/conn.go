package hostproto

import (
	"bufio"
	"net"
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
		return cw.CloseWrite() //nolint:wrapcheck // The connection's own error.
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
