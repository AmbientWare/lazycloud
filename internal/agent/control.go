package agent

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

const maxPortErrorBytes = 1 << 10

type supervisorDial func(ctx context.Context) (net.Conn, error)

func socketTransport(dial supervisorDial) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx)
		},
		MaxIdleConnsPerHost: maxIdleRequestConns,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
	}
}

func portTransport(control supervisorDial) *http.Transport {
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

func dialPort(ctx context.Context, control supervisorDial, port int) (*hostproto.BufferedConn, error) {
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

func dialSupervisor(ctx context.Context, socket string) (net.Conn, error) {
	fail := func(err error) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "unix", Addr: &net.UnixAddr{Name: socket, Net: "unix"}, Err: err}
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
