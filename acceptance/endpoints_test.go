//go:build hostruntime

package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const endpointApp = `
import lazycloud
from pydantic import BaseModel

app = lazycloud.App("api_demo")


class WordCount(BaseModel):
    words: int


@app.endpoint(name="count_words", route="/word-count", methods=["POST"])
def count_words(text: str) -> WordCount:
    print("counting", text, flush=True)
    return WordCount(words=len(text.split()))
`

func endpointSpec(source, name, handler, route string, methods ...apitypes.HttpMethod) apitypes.WorkloadSpec {
	h := &apitypes.HttpSpec{Kind: apitypes.HttpKindEndpoint, Route: &route}
	if len(methods) > 0 {
		h.Methods = &methods
	}
	s := spec(name, handler, source, h)
	keepWarm, timeout := 2, 120
	s.KeepWarmSeconds, s.TimeoutSeconds = &keepWarm, &timeout
	return s
}

// An endpoint starts on its first request, answers on each of its URLs and
// only on its route and methods, and scales to zero once idle. The request
// is recorded under an id the platform gives it, with what it printed.
func TestEndpointColdWarmAndScaleToZero(t *testing.T) {
	t.Parallel()
	p := startPlatform(t)
	source := p.upload(map[string]string{"app.py": endpointApp})
	d := p.deploy("api_demo", endpointSpec(source, "count_words", "app:count_words", "/word-count", apitypes.HttpMethodPOST))
	release := d.Releases[0].Id
	w := p.describe("api_demo", apitypes.WorkloadKindEndpoint, "count_words")
	if !strings.HasPrefix(w.Url, "http://count-words-") || !strings.HasSuffix(w.Url, "/word-count") {
		t.Fatalf("deployment URL %s", w.Url)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, w.Url, strings.NewReader(`{"text": "Run Python on LazyCloud"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("X-Request-Id", "made-up")
	resp, err := p.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	id := resp.Header.Get("X-Request-Id")
	if body := readAll(t, resp); resp.StatusCode != http.StatusOK || body != `{"words": 4}` || id == "" || id == "made-up" {
		t.Fatalf("cold request: %d %s with X-Request-Id %q", resp.StatusCode, body, id)
	}
	requests := testkit.Await(t, "the request's record", func() (apitypes.HttpRequestList, bool) {
		var list apitypes.HttpRequestList
		if status := p.apiCall(http.MethodGet, "/v1/workspaces/ws/apps/api_demo/requests?name=count_words", nil, &list); status != http.StatusOK {
			t.Fatalf("list requests: %d", status)
		}
		return list, len(list.Requests) > 0
	})
	if got := requests.Requests[0]; got.Id.String() != id || got.Status != http.StatusOK || got.Method != http.MethodPost || got.Path != "/word-count" ||
		got.ContainerId == nil || got.RequestBytes == 0 || got.ResponseBytes == 0 || got.Kind != apitypes.WorkloadKindEndpoint {
		t.Fatalf("record %+v", got)
	}
	output := testkit.Await(t, "the request's output", func() (apitypes.ContainerLogList, bool) {
		var logs apitypes.ContainerLogList
		if status := p.apiCall(http.MethodGet, "/v1/workspaces/ws/requests/"+id+"/logs", nil, &logs); status != http.StatusOK {
			t.Fatalf("request logs: %d", status)
		}
		return logs, len(logs.Logs) > 0
	})
	if len(output.Logs) != 1 || output.Logs[0].Data != "counting Run Python on LazyCloud" {
		t.Fatalf("request logs %+v", output.Logs)
	}
	for _, url := range []string{w.VersionUrl, w.ReleaseUrl} {
		if status, _, body := p.call(http.MethodPost, url, `{"text": "a b"}`); status != http.StatusOK || body != `{"words": 2}` {
			t.Fatalf("%s: %d %s", url, status, body)
		}
	}

	resp, err = p.request(http.MethodPost, w.Url, "", strings.NewReader(`{"text": "x"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("request without a token: %d", resp.StatusCode)
	}
	if status, _, _ := p.call(http.MethodPost, strings.TrimSuffix(w.Url, "/word-count")+"/other", `{}`); status != http.StatusNotFound {
		t.Fatalf("request off the route: %d", status)
	}
	if status, header, _ := p.call(http.MethodGet, w.Url, ""); status != http.StatusMethodNotAllowed || header.Get("Allow") != "POST" {
		t.Fatalf("GET of a POST endpoint: %d allow=%q", status, header.Get("Allow"))
	}

	testkit.Eventually(t, "the idle endpoint to stop its container", func() bool { return liveContainers(t, p.pool, release) == 0 })
}

const publicApp = `
def total(values: list[int]) -> int:
    return sum(values)


async def echo(scope, receive, send):
    if scope["type"] != "http":
        return
    auth = dict(scope["headers"]).get(b"authorization", b"")
    await send({"type": "http.response.start", "status": 200, "headers": [(b"content-type", b"text/plain")]})
    await send({"type": "http.response.body", "body": b"auth=" + auth})
`

// A public function or app answers without a token on every URL it has, and
// an app sees the caller's own Authorization header, which the platform did
// not consume.
func TestPublicWorkloadsAnswerWithoutAToken(t *testing.T) {
	t.Parallel()
	p := startPlatform(t)
	source := p.upload(map[string]string{"app.py": publicApp})
	public := false
	fn := spec("total", "app:total", source, nil)
	fn.Authorized = &public
	app := spec("echo", "app:echo", source, &apitypes.HttpSpec{Kind: apitypes.HttpKindWeb})
	app.Authorized = &public
	d := p.deploy("open", fn, app)

	fnHost := control.Subdomain(uuid.UUID(p.workspace.ID), "open", "total", apitypes.WorkloadKindFunction)
	for _, url := range []string{
		fmt.Sprintf("http://%s.lazycloud.localhost:%s/", fnHost, p.port()),
		fmt.Sprintf("http://%s-latest.lazycloud.localhost:%s/", fnHost, p.port()),
		fmt.Sprintf("http://%s.lazycloud.localhost:%s/", d.Releases[0].Id, p.port()),
	} {
		resp, err := p.request(http.MethodPost, url, "", strings.NewReader(`{"values": [1, 2, 3]}`))
		if err != nil {
			t.Fatal(err)
		}
		var out apitypes.Invocation
		err = json.NewDecoder(resp.Body).Decode(&out)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || err != nil || out.Result == nil || string(*out.Result) != "6" {
			t.Fatalf("public function at %s: %d %v %+v", url, resp.StatusCode, err, out)
		}
	}

	w := p.describe("open", apitypes.WorkloadKindWeb, "echo")
	const own = "Basic dXNlcjpwdw=="
	for _, c := range []struct {
		sent []string
		sees string
	}{{[]string{own}, own}, {[]string{"Bearer " + p.token}, ""}, {[]string{own, "Bearer " + p.token}, own}} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, w.Url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header["Authorization"] = c.sent
		resp, err := p.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if body := readAll(t, resp); resp.StatusCode != http.StatusOK || body != "auth="+c.sees {
			t.Fatalf("public app sent %d credentials: %d %s; want only its own", len(c.sent), resp.StatusCode, body)
		}
	}

	fn.Authorized = nil
	p.deploy("open", fn)
	testkit.Eventually(t, "the function to go private", func() bool {
		return p.anonymousStatus(fmt.Sprintf("http://%s.lazycloud.localhost:%s/", fnHost, p.port())) == http.StatusUnauthorized
	})
	for _, url := range []string{
		fmt.Sprintf("http://%s.lazycloud.localhost:%s/", fnHost, p.port()),
		fmt.Sprintf("http://%s-v1.lazycloud.localhost:%s/", fnHost, p.port()),
		fmt.Sprintf("http://%s.lazycloud.localhost:%s/", d.Releases[0].Id, p.port()),
	} {
		if status := p.anonymousStatus(url); status != http.StatusUnauthorized {
			t.Fatalf("old public version at %s after going private: %d; want 401", url, status)
		}
	}
}

func (p *platform) anonymousStatus(url string) int {
	p.t.Helper()
	resp, err := p.request(http.MethodPost, url, "", strings.NewReader("{}"))
	if err != nil {
		p.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}
