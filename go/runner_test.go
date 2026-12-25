package lazycloud_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/coder/websocket"
)

type supervised struct {
	t              *testing.T
	socket         net.Conn
	program        *exec.Cmd
	stdout, stderr bytes.Buffer
	client         *http.Client
}

type frame struct {
	header  map[string]any
	payload string
}

func startRunner(t *testing.T, load string) *supervised {
	t.Helper()
	// Held so that a runner another test starts inherits neither end.
	syscall.ForkLock.RLock()
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	syscall.CloseOnExec(pair[0])
	syscall.CloseOnExec(pair[1])
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	ours, theirs := os.NewFile(uintptr(pair[0]), "supervisor"), os.NewFile(uintptr(pair[1]), "runner")
	socket, err := net.FileConn(ours)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "http")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	requests, err := listener.File()
	if err != nil {
		t.Fatal(err)
	}
	s := &supervised{t: t, socket: socket, program: exec.CommandContext(t.Context(), os.Args[0])}
	s.client = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}}
	s.program.Env = append(os.Environ(), programEnv+"=demo", "LAZYCLOUD_RUNNER_FD=3", "LAZYCLOUD_HTTP_FD=4", "LAZYCLOUD_WORKSPACE=acme", "CONTAINER_ID=c1")
	s.program.ExtraFiles = []*os.File{theirs, requests}
	s.program.Stdout, s.program.Stderr = &s.stdout, &s.stderr
	if err := s.program.Start(); err != nil {
		t.Fatal(err)
	}
	for _, file := range []io.Closer{ours, theirs, requests} {
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		s.client.CloseIdleConnections()
		_ = socket.Close()
		_ = listener.Close()
	})
	if load != "" {
		s.send(`{"type":"load","protocol_version":1,`+load+`}`, "")
	}
	return s
}

func loadedRunner(t *testing.T, load string) *supervised {
	t.Helper()
	s := startRunner(t, load)
	if got := s.receive(); !reflect.DeepEqual(got.header, map[string]any{"type": "loaded"}) {
		t.Fatalf("load was answered with %v", got.header)
	}
	return s
}

func framed(header, payload string) []byte {
	var data []byte
	for _, section := range []string{header, payload} {
		data = binary.BigEndian.AppendUint32(data, uint32(len(section)))
		data = append(data, section...)
	}
	return data
}

func (s *supervised) send(header, payload string) {
	s.t.Helper()
	if _, err := s.socket.Write(framed(header, payload)); err != nil {
		s.t.Fatal(err)
	}
}

func (s *supervised) receive() frame {
	s.t.Helper()
	section := func() []byte {
		var length [4]byte
		if _, err := io.ReadFull(s.socket, length[:]); err != nil {
			s.t.Fatalf("%v, stderr %s", err, s.stderr.String())
		}
		data := make([]byte, binary.BigEndian.Uint32(length[:]))
		if _, err := io.ReadFull(s.socket, data); err != nil {
			s.t.Fatal(err)
		}
		return data
	}
	header := parsed(s.t, string(section())).(map[string]any)
	return frame{header, string(section())}
}

func (s *supervised) invoke(payload, more string) frame {
	s.t.Helper()
	s.send(`{"type":"invoke","task_id":"t1","attempt_id":"a1"`+more+`}`, payload)
	return s.receive()
}

func (s *supervised) finish() (code int, stdout, stderr string) {
	s.t.Helper()
	if err := s.socket.Close(); err != nil {
		s.t.Fatal(err)
	}
	_ = s.program.Wait()
	return s.program.ProcessState.ExitCode(), s.stdout.String(), s.stderr.String()
}

func TestArgumentsFitTheHandlersParametersOrFailTheCall(t *testing.T) {
	t.Parallel()
	required := func(changed string) string {
		members := map[string]any{"points": []any{}, "loose": map[string]any{}, "counts": map[string]any{},
			"when": "2026-01-02T03:04:05Z", "point": map[string]any{"x": 1}}
		maps.Copy(members, parsed(t, changed).(map[string]any))
		return `{"kwargs":` + indented(t, members) + `}`
	}
	runners := map[string]*supervised{
		"add":        loadedRunner(t, `"handler":"demo.function.add"`),
		"every_type": loadedRunner(t, `"handler":"demo.function.every_type"`),
	}
	const complete = `{"points":[],"loose":{},"counts":{},"when":"2026-01-02T03:04:05Z","point":{"x":1,"y":2,"note":null},
		"level":"low","limit":null,"labels":{"k":"v"},"day":"2026-12-25","tree":{"name":"root"}`
	for _, test := range []struct{ handler, payload, result, failure string }{
		{"add", `{"args":[1,2],"kwargs":{}}`, `3`, ""},
		{"add", `{"args":[1],"kwargs":{"b":2,"scale":10}}`, `30`, ""},
		{"add", `{"kwargs":{"a":"1","b":2.0}}`, `3`, ""},
		{"add", `{"args":[1,2,3,4]}`, "", "too many positional arguments"},
		{"add", `{"args":[1],"kwargs":{"a":1,"b":2}}`, "", "multiple values for argument 'a'"},
		{"add", `{"args":[1]}`, "", "missing a required argument: 'b'"},
		{"add", `{"kwargs":{"a":1,"b":2,"c":3}}`, "", "got an unexpected keyword argument 'c'"},
		{"add", `{"args":["one",2]}`, "", "invalid argument a: Input should be a valid integer"},
		{"add", `{"args":[1.5,2]}`, "", "invalid argument a: Input should be a valid integer"},
		{"add", `{"args":[null,2]}`, "", "invalid argument a: Input should be a valid integer, not null"},
		{"add", `not json`, "", "invalid arguments: "},
		{"add", `{"arguments":[]}`, "", "invalid arguments: "},
		{"every_type", required(`{}`), complete + `}`, ""},
		{"every_type", required(`{"point":{"x":3,"extra":1},"level":"high","tags":["a"],"exact":true,"raw":[1]}`),
			strings.NewReplacer(`"x":1`, `"x":3`, `"low"`, `"high"`).Replace(complete) + `,"tags":["a"],"exact":true,"raw":[1]}`, ""},
		{"every_type", required(`{"points":[{"x":1},{"y":1}]}`), "", "invalid argument points.1.x: Field required"},
		{"every_type", required(`{"point":{"x":[]}}`), "", "invalid argument point.x: Input should be a valid integer"},
		{"every_type", required(`{"points":{}}`), "", "invalid argument points: Input should be a valid list"},
		{"every_type", required(`{"loose":null}`), "", "invalid argument loose: Input should be a valid object, not null"},
		{"every_type", required(`{"when":"yesterday"}`), "", "invalid argument when: Input should be a valid datetime"},
		{"every_type", required(`{"level":"middle"}`), "", "invalid argument level: Input should be one of low, high"},
		{"every_type", required(`{"level":7}`), "", "invalid argument level: Input should be a valid string"},
		{"every_type", required(`{"tags":["a","z"]}`), "", "invalid argument tags: Input should be one of a, b"},
	} {
		reply := runners[test.handler].invoke(test.payload, "")
		if test.failure == "" {
			if reply.header["type"] != "succeeded" || !reflect.DeepEqual(parsed(t, orNull(reply.payload)), parsed(t, test.result)) {
				t.Errorf("%s(%s) = %v %s, want %s", test.handler, test.payload, reply.header, reply.payload, test.result)
			}
			continue
		}
		failure, _ := reply.header["error"].(map[string]any)
		message, _ := failure["message"].(string)
		if failure["type"] != "lazycloud.invalidInputError" || !strings.HasPrefix(message, test.failure) {
			t.Errorf("%s(%s) = %v, want the failure %q", test.handler, test.payload, reply.header, test.failure)
		}
	}
}

func orNull(payload string) string {
	if payload == "" {
		return "null"
	}
	return payload
}

func TestAttemptsAnswerWithTheirResultOrErrorAndTheRunnerKeepsServing(t *testing.T) {
	t.Parallel()
	s := loadedRunner(t, `"handler":"demo.function.fail"`)
	for _, test := range []struct{ mode, kind, message, traceback string }{
		{"error", "lazycloud_test.boom", "exploded", "lazycloud_test.boom: exploded"},
		{"panic", "panic", "out of cheese", "program_test.go"},
		{"unencodable", "json.SemanticError", "a func() return value cannot be sent as JSON", "cannot be sent"},
	} {
		got := s.invoke(`{"kwargs":{"mode":"`+test.mode+`"}}`, "")
		failure, _ := got.header["error"].(map[string]any)
		message, _ := failure["message"].(string)
		traceback, _ := failure["traceback"].(string)
		if got.header["type"] != "failed" || got.header["attempt_id"] != "a1" || failure["type"] != test.kind ||
			!strings.HasPrefix(message, test.message) || !strings.Contains(traceback, test.traceback) {
			t.Errorf("%s was answered with %v", test.mode, got.header)
		}
	}
	want := frame{map[string]any{"type": "succeeded", "attempt_id": "a1"}, "null"}
	if got := s.invoke(`{"kwargs":{"mode":"none"}}`, ""); !reflect.DeepEqual(got, want) {
		t.Errorf("None was answered with %v", got)
	}
	if code, _, stderr := s.finish(); code != 0 {
		t.Errorf("exit %d: %s", code, stderr)
	}
}

func TestHooksRunInOrderAroundEachAttempt(t *testing.T) {
	t.Parallel()
	var hooks []string
	for _, event := range []string{"start", "running", "success", "error", "retry", "failure", "finish"} {
		hooks = append(hooks, fmt.Sprintf(`"on_%s":["demo.function.hooked.on_%s.0"]`, event, event))
	}
	s := loadedRunner(t, `"handler":"demo.function.hooked","hooks":{`+strings.Join(hooks, ",")+`}`)
	if got := s.invoke(`{"kwargs":{"mode":"ok"}}`, `,"root_task_id":"t0","parent_task_id":"t9"`); got.payload != `"t1 of t0"` {
		t.Errorf("answered %v %s", got.header, got.payload)
	}
	s.invoke(`{"kwargs":{"mode":"error"}}`, `,"attempt_number":1,"max_attempts":2`)
	s.invoke(`{}`, `,"attempt_number":2,"max_attempts":2`)
	code, stdout, stderr := s.finish()
	want := `start demo.function.hooked in acme/c1
running task=t1 root=t0 parent=t9 attempt=1/1 err=<nil> retrying=false timed=false
success task=t1 root=t0 parent=t9 attempt=1/1 err=<nil> retrying=false timed=true
finish task=t1 root=t0 parent=t9 attempt=1/1 err=<nil> retrying=false timed=true
running task=t1 root=t1 parent= attempt=1/2 err=<nil> retrying=false timed=false
error task=t1 root=t1 parent= attempt=1/2 err=exploded retrying=false timed=true
retry task=t1 root=t1 parent= attempt=1/2 err=exploded retrying=true timed=true
finish task=t1 root=t1 parent= attempt=1/2 err=exploded retrying=true timed=true
running task=t1 root=t1 parent= attempt=2/2 err=<nil> retrying=false timed=false
error task=t1 root=t1 parent= attempt=2/2 err=missing a required argument: 'mode' retrying=false timed=true
failure task=t1 root=t1 parent= attempt=2/2 err=missing a required argument: 'mode' retrying=false timed=true
finish task=t1 root=t1 parent= attempt=2/2 err=missing a required argument: 'mode' retrying=false timed=true
`
	if code != 0 || stdout != want {
		t.Errorf("exit %d, output\n%s\nwant\n%s", code, stdout, want)
	}
	failed := "lifecycle hook failed: demo.function.hooked.on_running.0: panic: a hook's failure changes nothing\n"
	if stderr != strings.Repeat(failed, 3) {
		t.Errorf("stderr %s", stderr)
	}
}

func TestAttemptsInOneProcessRunAtOnceAndKeepTheirOutputApart(t *testing.T) {
	t.Parallel()
	s := loadedRunner(t, `"handler":"demo.function.together","concurrency":2`)
	for _, id := range []string{"a", "b"} {
		s.send(`{"type":"invoke","task_id":"`+id+`","attempt_id":"`+id+`"}`, `{"args":["`+id+`"]}`)
	}
	written := map[string]string{}
	for range 6 {
		got := s.receive()
		key := fmt.Sprint(got.header["attempt_id"], " ", got.header["type"])
		if stream, ok := got.header["stream"]; ok {
			key = fmt.Sprint(got.header["attempt_id"], " ", stream)
		}
		written[key] += got.payload
	}
	for id, other := range map[string]string{"a": "b", "b": "a"} {
		if written[id+" stdout"] != "from "+id || written[id+" succeeded"] != `"`+other+`"` ||
			!strings.HasSuffix(written[id+" stderr"], "level=WARN msg=logged by="+id+"\n") {
			t.Errorf("attempt %s wrote %q", id, written)
		}
	}
}

func TestProcessesAHandlerStartsHoldNeitherSocket(t *testing.T) {
	t.Parallel()
	s := loadedRunner(t, `"handler":"demo.function.child"`)
	if got := s.invoke(`{}`, ""); got.payload != `"environment [], sockets: 0"` {
		t.Errorf("a child process has %v %s", got.header, got.payload)
	}
}

func TestARunnerThatCannotLoadSaysWhyAndExits(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ load, kind, message string }{
		{`"handler":"demo.function.missing"`, "error", "registers no handler demo.function.missing"},
		{`"handler":"demo.function.add","hooks":{"on_finish":["demo.function.add.on_finish.0"]}`, "", "registers no hook demo.function.add.on_finish.0"},
		{`"handler":"demo.function.never_starts","hooks":{"on_start":["demo.function.never_starts.on_start.0"]}`, "lazycloud_test.boom", "no model"},
		{`"handler":"demo.web.site"`, "", "runs no tasks"},
		{`"handler":"demo.function.add","http":{"kind":"web","concurrency":1}`, "", "cannot serve as web"},
	} {
		s := startRunner(t, test.load)
		got := s.receive()
		failure, _ := got.header["error"].(map[string]any)
		message, _ := failure["message"].(string)
		if got.header["type"] != "load_failed" || !strings.Contains(message, test.message) || test.kind != "" && test.kind != failure["type"] {
			t.Errorf("load %s was answered with %v", test.load, got.header)
		}
		_ = s.program.Wait()
		if code := s.program.ProcessState.ExitCode(); code != 1 {
			t.Errorf("load %s exited %d", test.load, code)
		}
	}
}

func TestOutputOverAFramesLimitIsSplitBetweenCharacters(t *testing.T) {
	t.Parallel()
	s := loadedRunner(t, `"handler":"demo.function.floods","concurrency":2`)
	var written strings.Builder
	for got := s.invoke(`{}`, ""); got.header["type"] == "output"; got = s.receive() {
		if len(got.payload) > 256<<10 || !utf8.ValidString(got.payload) {
			t.Errorf("a frame of %d bytes, valid text %t", len(got.payload), utf8.ValidString(got.payload))
		}
		written.WriteString(got.payload)
	}
	if written.String() != "x"+flood {
		t.Errorf("%d bytes arrived", written.Len())
	}
}

func TestAReplyMakesRoomForTheNextAttempt(t *testing.T) {
	t.Parallel()
	s := loadedRunner(t, `"handler":"demo.function.add","concurrency":2`)
	invoke := func() {
		s.send(`{"type":"invoke","task_id":"t","attempt_id":"a"}`, `{"args":[1,2]}`)
	}
	invoke()
	invoke()
	for replies := 0; replies < 5000; {
		if s.receive().header["type"] == "succeeded" {
			replies++
			invoke()
		}
	}
}

func TestAttemptsAboveTheConcurrencyBreakTheProtocol(t *testing.T) {
	t.Parallel()
	s := loadedRunner(t, `"handler":"demo.function.waits","concurrency":2`)
	for range 3 {
		s.send(`{"type":"invoke","task_id":"t","attempt_id":"a"}`, `{}`)
	}
	_ = s.program.Wait()
	if code := s.program.ProcessState.ExitCode(); code != 2 || !strings.Contains(s.stderr.String(), "more than 2 attempts at once") {
		t.Errorf("exit %d, %s", code, s.stderr.String())
	}
}

func TestABrokenProtocolExitsWithTwoAndAClosedSocketWithZero(t *testing.T) {
	t.Parallel()
	if code, _, stderr := startRunner(t, "").finish(); code != 0 {
		t.Errorf("closed before load: exit %d, %s", code, stderr)
	}
	for _, data := range [][]byte{
		framed(`{"type":"invoke","task_id":"t","attempt_id":"a"}`, ""),
		framed(`{"type":"shutdown"}`, ""),
		framed(`{"type":"load","protocol_version":2,"handler":"demo.function.add"}`, ""),
		binary.BigEndian.AppendUint32(nil, 4<<20+1),
	} {
		s := startRunner(t, "")
		if _, err := s.socket.Write(data); err != nil {
			t.Fatal(err)
		}
		_ = s.program.Wait()
		if code := s.program.ProcessState.ExitCode(); code != 2 {
			t.Errorf("%q: exit %d, %s", data, code, s.stderr.String())
		}
	}
}

type response struct {
	status            int
	contentType, body string
}

func (s *supervised) request(method, target, body string) (response, http.Header) {
	s.t.Helper()
	r, err := http.NewRequestWithContext(s.t.Context(), method, "http://worker"+target, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	r.Header.Set("X-Request-Id", "r1")
	r.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	answer, err := s.client.Do(r)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = answer.Body.Close() }()
	content, err := io.ReadAll(answer.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	return response{answer.StatusCode, answer.Header.Get("Content-Type"), string(content)}, answer.Header
}

func TestEndpointsMapRequestsToArgumentsAndResultsToResponses(t *testing.T) {
	t.Parallel()
	const asJSON = "application/json"
	shapes := loadedRunner(t, `"handler":"demo.endpoint.shapes","http":{"kind":"endpoint","concurrency":1}`)
	values := loadedRunner(t, `"handler":"demo.endpoint.add_points","http":{"kind":"endpoint","concurrency":1}`)
	for _, test := range []struct {
		runner       *supervised
		method       string
		target, body string
		want         response
	}{
		{shapes, "GET", "/?mode=text", "", response{200, "text/plain; charset=utf-8", "hello"}},
		{shapes, "GET", "/?mode=bytes", "", response{200, "application/octet-stream", "\x00\x01"}},
		{shapes, "POST", "/any/path", `{"mode":"created"}`, response{201, asJSON, `{"x":1,"y":0,"note":null}`}},
		{shapes, "GET", "/?mode=retyped", "", response{200, "text/html", "<p>"}},
		{shapes, "GET", "/?mode=nothing", "", response{200, asJSON, "null"}},
		{shapes, "GET", "/?mode=informational", "", response{500, asJSON, `{"error":"endpoint returned an informational response without a final response"}`}},
		{shapes, "GET", "/?mode=beyond", "", response{500, asJSON, `{"error":"endpoint returned the invalid status 600"}`}},
		{shapes, "GET", "/?mode=error", "", response{500, asJSON, `{"error":"lazycloud_test.boom: exploded"}`}},
		{shapes, "GET", "/?mode=panic", "", response{500, asJSON, `{"error":"panic: out of cheese"}`}},
		{shapes, "GET", "/", "", response{400, asJSON, `{"error":"missing a required argument: 'mode'"}`}},
		{shapes, "GET", "/?mode=5", "", response{400, asJSON, `{"error":"invalid argument mode: Input should be a valid string"}`}},
		{shapes, "POST", "/", "[1]", response{400, asJSON, `{"error":"request payload must be a JSON object"}`}},
		{shapes, "POST", "/", "{", response{400, asJSON, `{"error":"invalid request payload"}`}},
		{values, "GET", "/?values=5&values=-0.5&values=007&values=nan&exact=true", "", response{200, asJSON, `[5,-0.5,"007","nan",true]`}},
		{values, "POST", "/?exact=1", `{"args":[["a"]],"kwargs":{},"ignored":1}`, response{200, asJSON, `["a",true]`}},
		{values, "POST", "/", `{"kwargs":{"values":[1]},"result_format":"json"}`, response{200, asJSON, `[1,false]`}},
		{values, "POST", "/", `{"args":null,"values":[1]}`, response{200, asJSON, `[1,false]`}},
	} {
		if got, _ := test.runner.request(test.method, test.target, test.body); got != test.want {
			t.Errorf("%s %s %s = %+v, want %+v", test.method, test.target, test.body, got, test.want)
		}
	}
	if _, header := shapes.request("GET", "/?mode=created", ""); header.Get("X-Made") != "yes" {
		t.Errorf("a Reply's header is missing from %v", header)
	}
	output := shapes.receive()
	want := map[string]any{"type": "output", "attempt_id": "", "request_id": "r1", "stream": "stdout"}
	if !reflect.DeepEqual(output, frame{want, "shaping text\n"}) {
		t.Errorf("a request's output is %v", output)
	}
	if code, _, stderr := shapes.finish(); code != 0 {
		t.Errorf("exit %d: %s", code, stderr)
	}
}

func TestWebAppsStreamAndSeeTheirCaller(t *testing.T) {
	t.Parallel()
	s := loadedRunner(t, `"handler":"demo.web.site","http":{"kind":"web","concurrency":4}`)
	if got, _ := s.request("GET", "/events", ""); got.body != "data: 0\n\ndata: 1\n\ndata: 2\n\n" {
		t.Errorf("streamed %+v", got)
	}
	if got := s.receive().payload; got != "served 203.0.113.7:0\n" {
		t.Errorf("the request's output is %q", got)
	}
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://worker/panic", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("X-Request-Id", "r2")
	if answer, err := s.client.Do(r); err == nil {
		_ = answer.Body.Close()
		t.Errorf("a panic was answered with %s", answer.Status)
	}
	if got := s.receive(); got.header["request_id"] != "r2" || got.header["stream"] != "stderr" || !strings.HasPrefix(got.payload, "panic: out of cheese\n") {
		t.Errorf("a panic was logged as %v %s", got.header, got.payload)
	}
}

func (s *supervised) connect(path string) *websocket.Conn {
	s.t.Helper()
	//nolint:bodyclose // websocket.Dial leaves no response body to close.
	conn, _, err := websocket.Dial(s.t.Context(), "ws://worker"+path, &websocket.DialOptions{HTTPClient: s.client, HTTPHeader: http.Header{"Origin": {"https://elsewhere.test"}}})
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

func TestHTTPHandlersFinishWhenTheProcessIsTerminated(t *testing.T) {
	t.Parallel()
	socketAnswers := func(path, message string) func(*supervised) string {
		return func(s *supervised) string {
			conn := s.connect(path)
			if err := conn.Write(s.t.Context(), websocket.MessageText, []byte(message)); err != nil {
				s.t.Fatal(err)
			}
			_, data, err := conn.Read(s.t.Context())
			if err != nil {
				s.t.Fatal(err)
			}
			if _, _, err := conn.Read(s.t.Context()); websocket.CloseStatus(err) != websocket.StatusServiceRestart {
				s.t.Errorf("the socket ended with %v", err)
			}
			return string(data)
		}
	}
	for name, test := range map[string]struct {
		load   string
		answer func(*supervised) string
	}{
		"an endpoint": {
			load: `"handler":"demo.endpoint.shapes","http":{"kind":"endpoint","concurrency":1}`,
			answer: func(s *supervised) string {
				got, _ := s.request("GET", "/?mode=stop", "")
				return got.body
			},
		},
		"a realtime handler": {
			load: `"handler":"demo.web.talk","http":{"kind":"realtime","concurrency":1}`, answer: socketAnswers("/", "stop"),
		},
		"a web app's socket": {
			load: `"handler":"demo.web.site","http":{"kind":"web","concurrency":1}`, answer: socketAnswers("/socket", ""),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := loadedRunner(t, test.load)
			if got := test.answer(s); got != "finished" {
				t.Errorf("answered %q", got)
			}
			_ = s.program.Wait()
			if code := s.program.ProcessState.ExitCode(); code != 0 {
				t.Errorf("exit %d: %s", code, s.stderr.String())
			}
		})
	}
}

func TestARealtimeHandlerEndsWithItsCaller(t *testing.T) {
	t.Parallel()
	s := loadedRunner(t, `"handler":"demo.web.talk","http":{"kind":"realtime","concurrency":1}`)
	conn := s.connect("/")
	if err := conn.Write(t.Context(), websocket.MessageText, []byte("quiet")); err != nil {
		t.Fatal(err)
	}
	if _, data, err := conn.Read(t.Context()); err != nil || string(data) != "started" {
		t.Fatalf("got %s, %v", data, err)
	}
	if err := conn.CloseNow(); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := s.finish(); code != 0 || !strings.Contains(stdout, "the caller left") {
		t.Errorf("exit %d, %q, %s", code, stdout, stderr)
	}
}

func TestRealtimeSendsEachResult(t *testing.T) {
	t.Parallel()
	talk := loadedRunner(t, `"handler":"demo.web.talk","http":{"kind":"realtime","concurrency":2}`)
	sum := loadedRunner(t, `"handler":"demo.web.sum","http":{"kind":"realtime","concurrency":2}`)
	exchange := func(conn *websocket.Conn, message string, replies int) []string {
		if err := conn.Write(t.Context(), websocket.MessageText, []byte(message)); err != nil {
			t.Fatal(err)
		}
		var got []string
		for range replies {
			kind, data, err := conn.Read(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, kind.String()+" "+string(data))
		}
		return got
	}
	conn := talk.connect("/")
	const text = "MessageText "
	exchange(conn, "none", 0)
	for message, want := range map[string][]string{
		"hello":    {text + `{"heard":"hello"}`},
		"bytes":    {"MessageBinary \x00\x01"},
		"channel":  {text + "a", text + "b"},
		"sequence": {text + "1", text + "2"},
	} {
		if got := exchange(conn, message, len(want)); !slices.Equal(got, want) {
			t.Errorf("%s was answered with %q", message, got)
		}
	}
	if got := exchange(conn, "fails", 1); !slices.Equal(got, []string{text + "1"}) {
		t.Errorf("a stream that fails sent %q", got)
	}
	if _, _, err := conn.Read(t.Context()); websocket.CloseStatus(err) != websocket.StatusInternalError {
		t.Errorf("a failed stream ended with %v", err)
	}
	if got := exchange(sum.connect("/"), `{"a":1,"b":2}`, 1); !slices.Equal(got, []string{text + "3"}) {
		t.Errorf("a JSON message was answered with %q", got)
	}
	if got, _ := talk.request("GET", "/", ""); got != (response{404, "text/plain; charset=utf-8", "not found"}) {
		t.Errorf("a plain request was answered with %+v", got)
	}
}
