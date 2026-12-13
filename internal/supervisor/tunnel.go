package supervisor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

// TunnelProtocol is the Upgrade token of SSH and port tunnels.
const TunnelProtocol = "lazycloud-tunnel"

func hasToken(header http.Header, name, token string) bool {
	for _, value := range header.Values(name) {
		for part := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

var errAlreadyAnswered = errors.New("the request was already answered")

func checkUpgrade(r *http.Request) error {
	if !hasToken(r.Header, "Connection", "upgrade") || !hasToken(r.Header, "Upgrade", TunnelProtocol) {
		return invalid("a tunnel needs Connection: Upgrade and Upgrade: %s", TunnelProtocol)
	}
	return nil
}

func upgrade(w http.ResponseWriter, r *http.Request) (*hostproto.BufferedConn, error) {
	if err := checkUpgrade(r); err != nil {
		return nil, err
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, apiErr(http.StatusInternalServerError, apitypes.Internal, "hijack the connection: %v", err)
	}
	if _, err := conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + TunnelProtocol + "\r\n\r\n")); err != nil {
		_ = conn.Close()
		return nil, errAlreadyAnswered
	}
	return &hostproto.BufferedConn{Conn: conn, Reader: rw.Reader}, nil
}

func (c *control) openPort(w http.ResponseWriter, r *http.Request) error {
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil || port < 1 || port > 65535 {
		return invalid("port must be an integer from 1 to 65535")
	}
	if err := checkUpgrade(r); err != nil {
		return err
	}
	target, err := dialTCP(r.Context(), "127.0.0.1", port)
	if err != nil {
		return apiErr(http.StatusServiceUnavailable, apitypes.Unavailable, "nothing accepts connections on port %d: %v", port, err)
	}
	conn, err := upgrade(w, r)
	if err != nil {
		_ = target.Close()
		return err
	}
	//nolint:contextcheck // a tunnel lives until the control server closes
	hostproto.Splice(c.ctx, conn, target)
	return nil
}

func dialTCP(ctx context.Context, host string, port int) (*net.TCPConn, error) {
	ctx, cancel := context.WithTimeout(ctx, forwardDialTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("connect to %s:%d made a %T, not a TCP connection", host, port, conn)
	}
	return tcp, nil
}
