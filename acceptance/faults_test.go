//go:build hostruntime

package acceptance

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const faultApp = `
import asyncio

events = {"disconnected": False}


async def app(scope, receive, send):
    if scope["type"] != "http":
        return
    path = scope["path"]

    async def answer(body):
        await send({"type": "http.response.start", "status": 200, "headers": [(b"content-type", b"text/plain")]})
        await send({"type": "http.response.body", "body": body})

    if path == "/broken":
        await send({"type": "http.response.start", "status": 200, "headers": []})
        await send({"type": "http.response.body", "body": b"partial", "more_body": True})
        raise RuntimeError("the response breaks off")
    if path == "/stream":
        await send({"type": "http.response.start", "status": 200, "headers": [(b"content-type", b"text/event-stream")]})

        async def watch():
            while (await receive())["type"] != "http.disconnect":
                pass
            events["disconnected"] = True

        watcher = asyncio.ensure_future(watch())
        while not watcher.done():
            await send({"type": "http.response.body", "body": b"data: tick\n\n", "more_body": True})
            await asyncio.sleep(0.05)
        return
    if path == "/status":
        await answer(b"disconnected" if events["disconnected"] else b"running")
        return
    await answer(b"ok")
`

func faultSpec(source string) apitypes.WorkloadSpec {
	s := spec("faults", "app:app", source, &apitypes.HttpSpec{Kind: apitypes.HttpKindAsgi})
	one, timeout := 1, 2*int(testkit.WaitLimit.Seconds())
	s.Concurrency, s.TimeoutSeconds = &one, &timeout
	return s
}

func expectOK(t *testing.T, p *platform, url, why string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testkit.WaitLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	resp, err := p.client.Do(req)
	if err != nil {
		t.Fatalf("%s: %v", why, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: %d %s", why, resp.StatusCode, body)
	}
}

// Requests that end badly free the container capacity they held: a
// response that breaks off mid-body, a client that leaves, which cancels
// the request in the container, and a client that stalls its body after
// the app answered, whether or not it sent the body with Expect.
func TestRequestsThatEndBadlyReleaseTheirCapacity(t *testing.T) {
	t.Parallel()
	p := startPlatform(t)
	source := p.upload(map[string]string{"app.py": faultApp})
	p.deploy("faults", faultSpec(source))
	base := p.describe("faults", apitypes.WorkloadKindAsgi, "faults").Url
	if status, _, body := p.call(http.MethodGet, base+"/ok", ""); status != http.StatusOK {
		t.Fatalf("warm-up: %d %s", status, body)
	}

	for range 3 {
		resp, err := p.request(http.MethodGet, base+"/broken", p.token, nil)
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		if err == nil {
			t.Fatal("a broken response arrived complete")
		}
	}
	expectOK(t, p, base+"/ok", "after broken responses")

	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	resp, err := p.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	cancel()
	_ = resp.Body.Close()
	testkit.Eventually(t, "the stream to end after its client left", func() bool {
		status, _, body := p.call(http.MethodGet, base+"/status", "")
		return status == http.StatusOK && body == "disconnected"
	})

	host := strings.TrimPrefix(strings.TrimSuffix(base, "/"), "http://")
	for _, expect := range []string{"", "Expect: 100-continue\r\n"} {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", p.edgeAddr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if _, err := fmt.Fprintf(conn, "POST /ok HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n%sContent-Length: %d\r\n\r\n0123456789", host, p.token, expect, 1<<20); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(testkit.WaitLimit))
		answers := bufio.NewReader(conn)
		early, err := http.ReadResponse(answers, nil)
		if err == nil && early.StatusCode == http.StatusContinue {
			early, err = http.ReadResponse(answers, nil)
		}
		if err != nil {
			t.Fatalf("read the early answer to a body sent with %q: %v", expect, err)
		}
		_, _ = io.ReadAll(early.Body)
		_ = early.Body.Close()
		if early.StatusCode != http.StatusOK {
			t.Fatalf("early answer to a body sent with %q: %d", expect, early.StatusCode)
		}
		expectOK(t, p, base+"/ok", "while a client stalls its body")
	}
}
