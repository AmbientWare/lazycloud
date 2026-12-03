package supervisor

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
`

type httpHarness struct {
	*harness
	link   *linkConn
	client *http.Client
}

func startHTTP(t *testing.T, handler string, kind hostproto.HttpKind, workers, concurrency int32) *httpHarness {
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
		Http: &hostproto.HttpServing{Kind: kind, Concurrency: concurrency}, HttpSocket: socket,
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
	h := startHTTP(t, "app:held", hostproto.HttpKind_HTTP_KIND_ENDPOINT, 2, 1)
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
