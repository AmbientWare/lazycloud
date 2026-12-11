package edge

import (
	"context"
	"net"
	"net/http"
	"syscall"
	"time"
)

type connKey struct{}

// ConnContext is the ConnContext of an HTTP server that serves the edge's
// handlers: it keeps each connection where a request can watch it for its
// client leaving.
func ConnContext(ctx context.Context, conn net.Conn) context.Context {
	return context.WithValue(ctx, connKey{}, conn)
}

// connOf returns the connection of an HTTP/1 request, or nil when its
// server did not keep it. An HTTP/2 connection is not returned: its server
// reads it all the time, which is how it sees a client leave.
func connOf(r *http.Request) net.Conn {
	if r.ProtoMajor != 1 {
		return nil
	}
	conn, _ := r.Context().Value(connKey{}).(net.Conn)
	return conn
}

// connWatch sees the client of a connection leave while nobody reads the
// connection. The HTTP/1 server reads a connection for that only once the
// request's body was read to its end, so a request that waits with its body
// unread would outlive its client. The watch reads nothing: it waits for
// the socket to say that the client closed or reset the connection. A
// client that closed with more still to send than the socket's buffer takes
// has not closed as far as the socket knows; it is seen when the body is
// read.
type connWatch struct {
	conn net.Conn
	done chan struct{}
}

// longAgo is a read deadline that ends a wait on a connection at once.
var longAgo = time.Unix(1, 0) //nolint:gochecknoglobals // a constant value

// watchConn calls gone once if the client of conn leaves before stop.
// Nothing may read conn in between: a read would wait for the watch. It
// returns nil for a connection that cannot be watched.
func watchConn(conn net.Conn, gone func()) *connWatch {
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return nil
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return nil
	}
	_ = conn.SetReadDeadline(time.Time{})
	w := &connWatch{conn: conn, done: make(chan struct{})}
	go func() { // stop waits for it
		defer close(w.done)
		left := false
		// Returns once the client left, or with an error at stop's deadline.
		_ = raw.Read(func(fd uintptr) bool {
			left = peerClosed(fd)
			return left
		})
		if left {
			gone()
		}
	}()
	return w
}

// stop ends the watch and leaves the connection's read deadline at then.
func (w *connWatch) stop(then time.Time) {
	if w == nil {
		return
	}
	_ = w.conn.SetReadDeadline(longAgo)
	<-w.done
	_ = w.conn.SetReadDeadline(then)
}
