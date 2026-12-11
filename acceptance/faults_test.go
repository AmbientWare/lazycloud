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

events = {"disconnected": False, "late": False}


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
    if path == "/late":
        events["late"] = True
    if path == "/late-status":
        await answer(b"served" if events["late"] else b"never")
        return
    await answer(b"ok")
`

func faultSpec(source string) apitypes.WorkloadSpec {
	s := spec("faults", "app:app", source, &apitypes.HttpSpec{Kind: apitypes.HttpKindAsgi})
	one, timeout := 1, 2*int(testkit.WaitLimit.Seconds())
	s.Concurrency, s.TimeoutSeconds = &one, &timeout
	return s
}

// answeredEarly sends url the head of a POST and the start of a body it
// never finishes, with or without Expect, and returns the status the
// client is answered while the body stalls.
func answeredEarly(t *testing.T, p *platform, url, expect string) int {
	t.Helper()
	host, path, _ := strings.Cut(strings.TrimPrefix(url, "http://"), "/")
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", p.edgeAddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := fmt.Fprintf(conn, "POST /%s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n%sContent-Length: %d\r\n\r\n0123456789", path, host, p.token, expect, 1<<20); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(testkit.WaitLimit))
	answers := bufio.NewReader(conn)
	early, err := http.ReadResponse(answers, nil)
	if err == nil && early.StatusCode == http.StatusContinue {
		early, err = http.ReadResponse(answers, nil)
	}
	if err != nil {
		t.Fatalf("read the early answer of %s to a body sent with %q: %v", url, expect, err)
	}
	_, _ = io.ReadAll(early.Body)
	_ = early.Body.Close()
	return early.StatusCode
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
// the app answered, whether or not it sent the body with Expect. One whose
// client leaves while it waits for a slot with its body unread leaves the
// line and never reaches the app.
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
		if status := answeredEarly(t, p, strings.TrimSuffix(base, "/")+"/ok", expect); status != http.StatusOK {
			t.Fatalf("early answer to a body sent with %q: %d", expect, status)
		}
		expectOK(t, p, base+"/ok", "while a client stalls its body")
	}

	waiting := func() int {
		var n int
		if err := p.pool.QueryRow(t.Context(), `
select coalesce(sum(l.waiting), 0)
from endpoint_loads l join releases r on r.id = l.release_id join workloads w on w.id = r.workload_id
where w.name = 'faults' and l.expires_at > now()`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	holding, release := context.WithCancel(t.Context())
	defer release()
	req, err = http.NewRequestWithContext(holding, http.MethodGet, base+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	holder, err := p.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Body.Close() }()
	if _, err := bufio.NewReader(holder.Body).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	late, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", p.edgeAddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = late.Close() })
	if _, err := fmt.Fprintf(late, "POST /late HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n", host, p.token); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the request with a body without a length waits for the slot a stream holds", func() bool { return waiting() == 1 })
	// The client closes only its end, so it still reads what the edge says.
	if err := late.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the waiting request whose client left is out of the line", func() bool { return waiting() == 0 })
	if err := late.SetReadDeadline(time.Now().Add(testkit.WaitLimit)); err != nil {
		t.Fatal(err)
	}
	dropped, err := http.ReadResponse(bufio.NewReader(late), nil)
	if err != nil {
		t.Fatalf("read the answer to the request whose client left while it waited: %v", err)
	}
	_ = dropped.Body.Close()
	if dropped.StatusCode != 499 {
		t.Fatalf("the request whose client left while it waited answered %d; want 499, not success for a request that never ran", dropped.StatusCode)
	}
	release()
	testkit.Eventually(t, "the app answers again and never saw the request whose client left", func() bool {
		status, _, body := p.call(http.MethodGet, base+"/late-status", "")
		if status == http.StatusOK && body != "never" {
			t.Fatalf("the app says the request whose client left while it waited was %s; want it never sent", body)
		}
		return status == http.StatusOK
	})
}
