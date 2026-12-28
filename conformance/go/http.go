package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/AmbientWare/lazycloud-go"
)

type greeted struct {
	Name  string `json:"name" default:"you"`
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

var _ = app.Endpoint("ready", func(context.Context, lazycloud.None) (map[string]any, error) {
	return map[string]any{"started": len(started), "secret": os.Getenv("CONFORMANCE_SECRET") != ""}, nil
}, lazycloud.EndpointOptions{
	Resources: small, HTTPOptions: lazycloud.HTTPOptions{KeepWarm: warm}, Methods: []string{http.MethodGet},
	Environment: lazycloud.Environment{Secrets: []string{"CONFORMANCE_SECRET"}}, OnStart: []lazycloud.StartHook{onStart},
})

var closing = app.Endpoint("closing", func(context.Context, lazycloud.None) (string, error) {
	return os.Getenv("CONTAINER_ID"), nil
}, lazycloud.EndpointOptions{
	Resources: small, HTTPOptions: lazycloud.HTTPOptions{KeepWarm: warm}, Methods: []string{http.MethodGet}, OnStop: countEnding,
})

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
	mux.HandleFunc("POST /shelves/{shelf}", func(w http.ResponseWriter, r *http.Request) {
		var item json.RawMessage
		check(json.NewDecoder(r.Body).Decode(&item))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		check(json.NewEncoder(w).Encode(map[string]any{"shelf": r.PathValue("shelf"), "tags": r.URL.Query()["tags"], "item": item}))
	})
	mux.HandleFunc("GET /stamps/{at}/{fresh}", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		check(json.NewEncoder(w).Encode(map[string][]string{
			"path":   {r.PathValue("at"), r.PathValue("fresh")},
			"query":  {query.Get("since"), query.Get("exact")},
			"header": {r.Header.Get("X-Seen"), r.Header.Get("X-Quiet")},
		}))
	})
	mux.HandleFunc("GET /query", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.URL.RawQuery) })
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: 0\n\n")
		check(http.NewResponseController(w).Flush())
		<-r.Context().Done()
	})
	mux.HandleFunc("GET /broken", func(_ http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(lazycloud.Output(r.Context()), "breaking")
		panic("broken")
	})
	mux.HandleFunc("GET /cut", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "half")
		check(http.NewResponseController(w).Flush())
		panic("broken")
	})
	mux.HandleFunc("GET /caller", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, must(netip.ParseAddrPort(r.RemoteAddr)).Addr().String())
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

type search struct {
	Zip     *string  `json:"zip"`
	Tags    []string `json:"tags"`
	Count   int      `json:"count" default:"1"`
	Exact   bool     `json:"exact" default:"false"`
	Untyped *[]any   `json:"untyped"`
}

var find = app.Endpoint("search", func(_ context.Context, in search) (map[string]any, error) {
	return map[string]any{"zip": in.Zip, "tags": in.Tags, "count": in.Count, "exact": in.Exact, "untyped": in.Untyped}, nil
}, lazycloud.EndpointOptions{Resources: small, HTTPOptions: lazycloud.HTTPOptions{KeepWarm: warm}, Methods: []string{http.MethodGet}})

type replying struct {
	Kind string `json:"kind"`
}

var _ = app.Endpoint("reply", func(ctx context.Context, in replying) (any, error) {
	switch in.Kind {
	case "bytes":
		return []byte("raw"), nil
	case "signed":
		request := lazycloud.Request(ctx)
		body, err := io.ReadAll(request.Body)
		return request.Header.Get("X-Signature") + " " + string(body), err
	case "custom":
		return lazycloud.Reply[string]{StatusCode: http.StatusCreated, Headers: http.Header{"X-Kind": {"custom"}, "content-type": {"text/html"}}, Body: "<p>"}, nil
	case "created":
		return lazycloud.Reply[map[string]bool]{StatusCode: http.StatusCreated, Headers: http.Header{"X-Made": {"yes"}}, Body: map[string]bool{"made": true}}, nil
	case "pair":
		return lazycloud.Reply[[]int]{StatusCode: http.StatusAccepted, Body: []int{10, 200}}, nil
	case "empty":
		return lazycloud.Reply[any]{StatusCode: http.StatusNoContent}, nil
	case "informational":
		return lazycloud.Reply[string]{StatusCode: http.StatusEarlyHints}, nil
	case "beyond":
		return lazycloud.Reply[string]{StatusCode: 600}, nil
	case "opaque":
		return func() {}, nil
	case "child":
		return must(socketsOfAChild(ctx)), nil
	}
	return nil, nil
}, lazycloud.EndpointOptions{Resources: small, HTTPOptions: lazycloud.HTTPOptions{KeepWarm: warm}})

var bothSockets = gathering(2)

var _ = app.Realtime("chat", func(ctx context.Context, heard string) (any, error) {
	if note, found := strings.CutPrefix(heard, "note "); found {
		fmt.Fprintln(lazycloud.Output(ctx), "noted "+note)
		return nil, nil
	}
	switch heard {
	case "caller":
		request := lazycloud.Request(ctx)
		return request.Header.Get("X-Caller") + " in " + request.URL.Query().Get("room"), nil
	case "meet":
		bothSockets()
		return "met", nil
	case "raw":
		return []byte("raw too"), nil
	case "time":
		return map[string]time.Time{"at": time.Date(2026, time.January, 2, 3, 4, 5, 0, time.FixedZone("", 2*60*60))}, nil
	case "falter":
		return iter.Seq2[int, error](func(yield func(int, error) bool) { _ = yield(1, nil) && yield(0, errors.New("broken")) }), nil
	case "break":
		return nil, errors.New("broken")
	case "count":
		return slices.Values([]string{"0", "1", "2"}), nil
	case "object":
		return map[string]string{"heard": heard}, nil
	}
	return "heard " + heard, nil
}, lazycloud.WebOptions{Resources: small, HTTPOptions: lazycloud.HTTPOptions{Concurrency: 8}})

var _ = app.Realtime("receipts", func(_ context.Context, in order) (map[string]float64, error) {
	return map[string]float64{"total": in.total()}, nil
}, lazycloud.WebOptions{Resources: small})
