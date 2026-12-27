package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const httpApp = `
import os
import time

import lazycloud

app = lazycloud.App("demo")


@app.endpoint()
def held(word: str = "", gate: str = ""):
    print("handling", word, flush=True)
    while gate and not os.path.exists(gate):
        time.sleep(0.01)
    return {"word": word}


async def sized(scope, receive, send):
    size = 0
    while True:
        message = await receive()
        size += len(message.get("body", b""))
        if not message.get("more_body"):
            break
    asked = any(name == b"lazycloud-admit" for name, _ in scope["headers"])
    await send({"type": "http.response.start", "status": 200, "headers": []})
    await send({"type": "http.response.body", "body": b"%d bytes, asked %d" % (size, asked)})


async def crashing(scope, receive, send):
    if scope["type"] != "http":
        return
    if b"word=crash" in scope["query_string"]:
        os._exit(3)
    await send({"type": "http.response.start", "status": 200, "headers": []})
    await send({"type": "http.response.body", "body": b""})
`

type httpHarness struct {
	*harness
	link   *linkConn
	client *http.Client
}

func startHTTP(t *testing.T, handler string, kind hostproto.HttpKind, workers int32) *httpHarness {
	t.Helper()
	python, err := filepath.Abs("../../.venv/bin/python")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(python); err != nil {
		// CI's validate job builds the environment before it runs these.
		if os.Getenv("CI") != "" {
			t.Fatalf("the HTTP runner needs the repository virtual environment (uv sync --group dev): %v", err)
		}
		t.Skipf("the HTTP runner needs the repository virtual environment (uv sync --group dev): %v", err)
	}
	h := startSupervisor(t)
	t.Setenv("PYTHONPATH", "")
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "app.py"), []byte(httpApp), 0o600); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(filepath.Dir(h.socket), "http.sock")
	c := h.accept()
	c.send(t, &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Configure{Configure: &hostproto.Configure{
		Handler: handler, Slots: workers, RunnerCommand: []string{python, "-m", "runner"}, WorkingDirectory: workspace,
		Http: &hostproto.HttpServing{Kind: kind, Concurrency: 1}, HttpSocket: socket,
	}}})
	c.until(t, isReady)
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
	t.Cleanup(client.CloseIdleConnections)
	return &httpHarness{harness: h, link: c, client: client}
}

func (h *httpHarness) request(ctx context.Context, word, gate string) (int, http.Header, string, error) {
	query := url.Values{"word": {word}}
	if gate != "" {
		query.Set("gate", gate)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://container/?"+query.Encode(), nil)
	if err != nil {
		return 0, nil, "", err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(body), err
}

func (h *httpHarness) get(t *testing.T, word string) (int, http.Header, string) {
	t.Helper()
	status, header, body, err := h.request(t.Context(), word, "")
	if err != nil {
		t.Fatal(err)
	}
	return status, header, body
}

// hold sends n requests that the workload answers once gate exists and
// returns after it began handling them all.
func (h *httpHarness) hold(t *testing.T, word, gate string, n int) <-chan error {
	t.Helper()
	answers := make(chan error, n)
	for range n {
		go func() {
			status, _, _, err := h.request(t.Context(), word, gate)
			if err == nil && status != http.StatusOK {
				err = fmt.Errorf("a held request was answered %d", status)
			}
			answers <- err
		}()
	}
	handling := 0
	h.link.until(t, func(m *hostproto.SupervisorMessage) bool {
		handling += strings.Count(m.GetOutput().GetData(), "handling "+word)
		return handling >= n
	})
	return answers
}

func TestSupervisorAdmitsWorkersTimesConcurrencyAndAnswersBusy(t *testing.T) {
	h := startHTTP(t, "app:held", hostproto.HttpKind_HTTP_KIND_ENDPOINT, 2)
	if status, _, body := h.get(t, "hello"); status != http.StatusOK || body != `{"word": "hello"}` {
		t.Fatalf("request: %d %q", status, body)
	}

	dir := t.TempDir()
	gate := filepath.Join(dir, "full")
	answers := h.hold(t, "full", gate, 2)
	status, header, _ := h.get(t, "third")
	if status != http.StatusServiceUnavailable || header.Get(BusyHeader) != BusyFull {
		t.Fatalf("third request: %d busy=%q; want 503 full", status, header.Get(BusyHeader))
	}
	release(t, gate)
	for range 2 {
		if err := <-answers; err != nil {
			t.Fatal(err)
		}
	}
	// A worker's slot frees a moment after its answer is read.
	testkit.Eventually(t, "a request is admitted after the held ones", func() bool {
		status, header, _ := h.get(t, "after")
		if status != http.StatusOK && header.Get(BusyHeader) != BusyFull {
			t.Fatalf("after the held requests: %d busy=%q", status, header.Get(BusyHeader))
		}
		return status == http.StatusOK
	})

	gate = filepath.Join(dir, "draining")
	answers = h.hold(t, "draining", gate, 1)
	h.link.drain(t)
	testkit.Eventually(t, "requests are refused as draining", func() bool {
		status, header, _ := h.get(t, "probe")
		if status == http.StatusServiceUnavailable && header.Get(BusyHeader) == BusyDraining {
			return true
		}
		if status != http.StatusOK {
			t.Fatalf("request while draining: %d busy=%q", status, header.Get(BusyHeader))
		}
		return false
	})
	release(t, gate)
	if err := <-answers; err != nil {
		t.Fatalf("request in flight at the drain: %v", err)
	}
	if err := h.exitResult(t); err != nil {
		t.Fatalf("drain returned %v", err)
	}
}

func TestAWorkerReadsTheQueryItsCallerSent(t *testing.T) {
	h := startHTTP(t, "app:held", hostproto.HttpKind_HTTP_KIND_ENDPOINT, 1)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://container/?word=100%;half", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if body, err := io.ReadAll(resp.Body); err != nil || string(body) != `{"word": "100%;half"}` {
		t.Errorf("%d %s, %v", resp.StatusCode, body, err)
	}
}

type asking struct {
	body   *io.PipeWriter
	told   chan struct{}
	answer chan error
	status int
	busy   string
	text   string
}

func (h *httpHarness) ask(t *testing.T) *asking {
	t.Helper()
	reader, writer := io.Pipe()
	a := &asking{body: writer, told: make(chan struct{}), answer: make(chan error, 1)}
	var once sync.Once
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
		if code == http.StatusContinue {
			once.Do(func() { close(a.told) })
		}
		return nil
	}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://container/", reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(hostproto.AdmitHeader, "1")
	go func() {
		resp, err := h.client.Do(req)
		if err != nil {
			a.answer <- err
			return
		}
		defer func() { _ = resp.Body.Close() }()
		text, err := io.ReadAll(resp.Body)
		a.status, a.busy, a.text = resp.StatusCode, resp.Header.Get(BusyHeader), string(text)
		a.answer <- err
	}()
	return a
}

func TestARequestThatAsksIsToldAWorkerHasItBeforeItsBodyIsSent(t *testing.T) {
	h := startHTTP(t, "app:sized", hostproto.HttpKind_HTTP_KIND_WEB, 1)
	const size = 256 << 10
	first := h.ask(t)
	select {
	case <-first.told:
	case err := <-first.answer:
		t.Fatalf("a request that asked was answered %d %q (%v) with none of its body sent; want it told a worker has it", first.status, first.text, err)
	case <-time.After(testkit.WaitLimit):
		t.Fatal("a request that asked was told nothing with none of its body sent; want it told a worker has it")
	}

	second := h.ask(t)
	select {
	case <-second.told:
		t.Fatal("a request to a container whose only worker has a request was told a worker has it; want it refused as busy")
	case err := <-second.answer:
		if err != nil || second.status != http.StatusServiceUnavailable || second.busy != BusyFull {
			t.Fatalf("a request to a container whose only worker has a request: %d busy=%q %v; want 503 full", second.status, second.busy, err)
		}
	case <-time.After(testkit.WaitLimit):
		t.Fatal("no answer to a request to a container whose only worker has a request; want it refused as busy")
	}
	_ = second.body.Close()

	if _, err := first.body.Write(make([]byte, size)); err != nil {
		t.Fatal(err)
	}
	_ = first.body.Close()
	if err := <-first.answer; err != nil || first.status != http.StatusOK || first.text != fmt.Sprintf("%d bytes, asked 0", size) {
		t.Fatalf("the request a worker had was answered %d %q (%v); want 200 with its %d bytes read and nothing of its asking", first.status, first.text, err, size)
	}
}

func TestAWorkerThatEndsARequestWithoutAnAnswerIsNotSentItAgain(t *testing.T) {
	document, err := openapi3.NewLoader().LoadFromFile("../../contracts/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		name     string
		answered int
	}{
		{"on a new connection", 0},
		{"on a connection that answered before", 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			h := startHTTP(t, "app:crashing", hostproto.HttpKind_HTTP_KIND_WEB, 1)
			for range row.answered {
				if status, _, body := h.get(t, "answer"); status != http.StatusOK {
					t.Fatalf("a request the worker answers: %d %q", status, body)
				}
			}
			// Busy would tell the edge that nothing reached the workload, and it would send the request elsewhere.
			status, header, body := h.get(t, "crash")
			var answer any
			if err := json.Unmarshal([]byte(body), &answer); err != nil || status != http.StatusBadGateway || header.Get(BusyHeader) != "" {
				t.Fatalf("answered %d busy=%q %q; want 502 and not busy", status, header.Get(BusyHeader), body)
			}
			if err := document.Components.Schemas["Error"].Value.VisitJSON(answer); err != nil {
				t.Fatalf("answered %s, which is not the contract's Error: %v", body, err)
			}
		})
	}
}
