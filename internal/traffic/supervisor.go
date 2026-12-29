package traffic

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
)

// The names of a container's sockets in its link directory.
const (
	// HTTPSocket and ControlSocket are its supervisor's.
	HTTPSocket    = "http.sock"
	ControlSocket = "control.sock"
	// APISocket is the traffic program's, which serves ContainerTraffic.
	APISocket = "traffic.sock"
)

const (
	maxIdleRequestConns = 64
	maxPortErrorBytes   = 1 << 10
)

type SupervisorDial func(ctx context.Context) (net.Conn, error)

func SocketTransport(dial SupervisorDial) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx)
		},
		MaxIdleConnsPerHost: maxIdleRequestConns,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
	}
}

// PortTransport sends each request to the port its URL names inside the
// container whose control socket control dials.
func PortTransport(control SupervisorDial) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			_, portText, err := net.SplitHostPort(address)
			if err != nil {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: err}
			}
			port, err := strconv.Atoi(portText)
			if err != nil {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: err}
			}
			conn, err := dialPort(ctx, control, port)
			if err != nil {
				return nil, err
			}
			return conn, nil
		},
		MaxIdleConnsPerHost: maxIdleRequestConns,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
	}
}

func dialPort(ctx context.Context, control SupervisorDial, port int) (*hostproto.BufferedConn, error) {
	conn, err := control(ctx)
	if err != nil {
		return nil, fmt.Errorf("reach the supervisor: %w", err)
	}
	fail := func(err error) (*hostproto.BufferedConn, error) {
		_ = conn.Close()
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: err}
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	request := fmt.Sprintf("GET /ports/%d HTTP/1.1\r\nHost: container\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", port, supervisor.TunnelProtocol)
	if _, err := io.WriteString(conn, request); err != nil {
		stop()
		return fail(fmt.Errorf("request a tunnel to port %d: %w", port, err))
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if !stop() {
		return fail(fmt.Errorf("tunnel to port %d: %w", port, ctx.Err()))
	}
	if err != nil {
		return fail(fmt.Errorf("tunnel to port %d: %w", port, err))
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(response.Body, maxPortErrorBytes))
		_ = response.Body.Close()
		return fail(fmt.Errorf("port %d refused: %s %s", port, response.Status, strings.TrimSpace(string(body))))
	}
	return &hostproto.BufferedConn{Conn: conn, Reader: reader}, nil
}

// DialSupervisor connects to socket once ready returns. A container could
// have replaced the socket, so no link is followed. An error is a
// *net.OpError with Op "dial".
func DialSupervisor(socket string, ready func(context.Context) error) SupervisorDial {
	return func(ctx context.Context) (net.Conn, error) { return dialSupervisor(ctx, socket, ready) }
}

func dialSupervisor(ctx context.Context, socket string, ready func(context.Context) error) (net.Conn, error) {
	fail := func(err error) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "unix", Addr: &net.UnixAddr{Name: socket, Net: "unix"}, Err: err}
	}
	if err := ready(ctx); err != nil {
		return fail(err)
	}
	fd, err := pinSocketWithoutFollowing(socket)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = unix.Close(fd) }()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", "/proc/self/fd/"+strconv.Itoa(fd))
	if err != nil {
		var dialErr *net.OpError
		if errors.As(err, &dialErr) {
			err = dialErr.Err
		}
		return fail(err)
	}
	return conn, nil
}

func pinSocketWithoutFollowing(socket string) (int, error) {
	dir, err := unix.Open(filepath.Dir(socket), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open the link directory: %w", err)
	}
	defer func() { _ = unix.Close(dir) }()
	fd, err := unix.Openat(dir, filepath.Base(socket), unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open the socket: %w", err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("stat the socket: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		_ = unix.Close(fd)
		return -1, errors.New("the supervisor's socket is not a socket")
	}
	return fd, nil
}
