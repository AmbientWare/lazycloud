package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/coder/websocket"

	"github.com/AmbientWare/lazycloud-go"
)

const greeting = "hello"

type greeted struct {
	Name  string `json:"name" default:"\"you\""`
	Times int    `json:"times" default:"1"`
}

var greet = app.Endpoint("greet", func(ctx context.Context, in greeted) (string, error) {
	fmt.Fprintln(lazycloud.Output(ctx), "greeting "+in.Name)
	if in.Times < 1 {
		return "", errors.New("times must be positive")
	}
	return strings.Join(slices.Repeat([]string{greeting + " " + in.Name}, in.Times), " "), nil
}, lazycloud.EndpointOptions{
	Resources: small, HTTPOptions: lazycloud.HTTPOptions{KeepWarm: warm}, Methods: []string{http.MethodGet, http.MethodPost},
})

var _ = app.Endpoint("price", func(_ context.Context, in orderInput) (map[string]float64, error) {
	return map[string]float64{"total": in.Order.total()}, nil
}, lazycloud.EndpointOptions{Resources: small, HTTPOptions: lazycloud.HTTPOptions{KeepWarm: warm}, Route: "/price"})

var site = app.Web("site", pages(), lazycloud.WebOptions{Resources: small, HTTPOptions: lazycloud.HTTPOptions{Concurrency: 8}})

func pages() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /about", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(lazycloud.Output(r.Context()), "asked about")
		fmt.Fprintln(lazycloud.ErrorOutput(r.Context()), "careful")
		_, _ = io.WriteString(w, "about this site")
	})
	mux.HandleFunc("POST /upload", func(w http.ResponseWriter, r *http.Request) {
		size, err := io.Copy(io.Discard, r.Body)
		check(err)
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, size)
	})
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: 0\n\n")
		check(http.NewResponseController(w).Flush())
		<-r.Context().Done()
	})
	mux.HandleFunc("GET /echo", func(w http.ResponseWriter, r *http.Request) {
		socket := must(websocket.Accept(w, r, nil))
		defer func() { _ = socket.CloseNow() }()
		for {
			kind, heard, err := socket.Read(r.Context())
			if err != nil {
				return
			}
			check(socket.Write(r.Context(), kind, append([]byte("echo "), heard...)))
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "no such page")
	})
	return mux
}

var _ = app.Realtime("chat", func(_ context.Context, heard string) (any, error) {
	switch heard {
	case "count":
		return slices.Values([]string{"0", "1", "2"}), nil
	case "object":
		return map[string]string{"heard": heard}, nil
	}
	return "heard " + heard, nil
}, lazycloud.WebOptions{Resources: small, HTTPOptions: lazycloud.HTTPOptions{Concurrency: 8}})
