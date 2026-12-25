package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/coder/websocket"

	"github.com/AmbientWare/lazycloud/internal/runnerproto"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "gorunner:", err)
		os.Exit(2)
	}
}

func inherited(name string) (*os.File, error) {
	fd, err := strconv.ParseUint(os.Getenv(name), 10, 31)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	return os.NewFile(uintptr(fd), name), nil
}

func run() error {
	socket, err := inherited("LAZYCLOUD_RUNNER_FD")
	if err != nil {
		return err
	}
	conn, err := net.FileConn(socket)
	if err != nil {
		return fmt.Errorf("open the runner socket: %w", err)
	}
	if err := socket.Close(); err != nil {
		return fmt.Errorf("close the inherited descriptor: %w", err)
	}
	frame, err := runnerproto.ReadFrame(conn)
	if err != nil {
		return err
	}
	var load runnerproto.Load
	if err := frame.Decode(&load); err != nil {
		return err
	}
	switch {
	case load.Handler == "add" && load.Http == nil:
		return serveTasks(conn)
	case load.Handler == "greet" && load.Http != nil:
		return serveHTTP(conn, http.HandlerFunc(greet))
	case load.Handler == "site" && load.Http != nil:
		site := http.NewServeMux()
		site.HandleFunc("GET /about", about)
		site.HandleFunc("GET /echo", echo)
		return serveHTTP(conn, site)
	}
	refused := runnerproto.LoadFailed{Type: runnerproto.LoadFailedTypeLoadFailed, Error: runnerproto.RunnerError{Type: "handler", Message: "no handler " + load.Handler}}
	if err := runnerproto.WriteFrame(conn, refused, nil); err != nil {
		return err
	}
	os.Exit(1)
	return nil
}

func loaded(conn io.Writer) error {
	return runnerproto.WriteFrame(conn, runnerproto.Loaded{Type: runnerproto.LoadedTypeLoaded}, nil)
}

func serveTasks(conn io.ReadWriter) error {
	if err := loaded(conn); err != nil {
		return err
	}
	for {
		frame, err := runnerproto.ReadFrame(conn)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		var invoke runnerproto.Invoke
		if err := frame.Decode(&invoke); err != nil {
			return err
		}
		if err := answer(conn, invoke, frame.Payload); err != nil {
			return err
		}
	}
}

func answer(conn io.Writer, invoke runnerproto.Invoke, payload []byte) error {
	var arguments struct {
		Kwargs struct{ A, B int } `json:"kwargs"`
	}
	err := json.Unmarshal(payload, &arguments)
	if err != nil {
		return runnerproto.WriteFrame(conn, runnerproto.Failed{
			Type: runnerproto.FailedTypeFailed, AttemptId: invoke.AttemptId,
			Error: runnerproto.RunnerError{Type: "input", Message: fmt.Sprintf("cannot read the arguments: %v", err)},
		}, nil)
	}
	return runnerproto.WriteFrame(conn, runnerproto.Succeeded{
		Type: runnerproto.SucceededTypeSucceeded, AttemptId: invoke.AttemptId,
	}, []byte(strconv.Itoa(arguments.Kwargs.A+arguments.Kwargs.B)))
}

func greet(w http.ResponseWriter, _ *http.Request) {
	_, python := os.LookupEnv("PYTHONPATH")
	_, _ = fmt.Fprintf(w, "hello from go, python runtime mounted: %t", python)
}

func about(w http.ResponseWriter, _ *http.Request) {
	_, _ = fmt.Fprint(w, "about this go app")
}

func echo(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	for {
		kind, message, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		if err := conn.Write(r.Context(), kind, append([]byte("go:"), message...)); err != nil {
			return
		}
	}
}

func serveHTTP(conn io.ReadWriter, handler http.Handler) error {
	socket, err := inherited("LAZYCLOUD_HTTP_FD")
	if err != nil {
		return err
	}
	listener, err := net.FileListener(socket)
	if err != nil {
		return fmt.Errorf("listen on the inherited socket: %w", err)
	}
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: handler}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	if err := loaded(conn); err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, conn)
	_ = server.Close()
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}
