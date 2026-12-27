//go:build unix

package lazycloud_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/coder/websocket"
)

type supervised struct {
	t       *testing.T
	socket  net.Conn
	program *exec.Cmd
	stderr  bytes.Buffer
	client  *http.Client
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
	s.program.Stderr = &s.stderr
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

func (s *supervised) finish() (code int, stderr string) {
	s.t.Helper()
	if err := s.socket.Close(); err != nil {
		s.t.Fatal(err)
	}
	_ = s.program.Wait()
	return s.program.ProcessState.ExitCode(), s.stderr.String()
}

func TestATagsDefaultFillsOnlyWhatACallLeavesOut(t *testing.T) {
	t.Parallel()
	s := loadedRunner(t, `"handler":"demo.function.every_type"`)
	const required = `"points":[],"loose":{},"counts":{},"when":"2026-01-02T03:04:05Z"`
	for given, want := range map[string]string{
		`"point":{"x":1}`: `"point":{"x":1,"y":2,"note":null},"level":"low","limit":null,"labels":{"k":"v"},"day":"2026-12-25","tree":{"name":"root"},"width":1024`,
		`"point":{"x":1,"y":0},"level":"high","limit":0,"labels":{},"day":"2026-01-01","tree":{"name":""},"tags":["a"],"exact":true,"raw":[1],"width":0`: `"point":{"x":1,"y":0,"note":null},` +
			`"level":"high","limit":0,"labels":{},"day":"2026-01-01","tree":{"name":""},"tags":["a"],"exact":true,"raw":[1]`,
	} {
		got := s.invoke(`{"kwargs":{`+required+`,`+given+`}}`, "")
		if got.header["type"] != "succeeded" || !reflect.DeepEqual(parsed(t, got.payload), parsed(t, `{`+required+`,`+want+`}`)) {
			t.Errorf("%s was read as %v %s", given, got.header, got.payload)
		}
	}
}

func TestAHandlerReadsTheFilesItIsGiven(t *testing.T) {
	t.Parallel()
	const (
		wide = "iVBORw0KGgoAAAANSUhEUgAAAAMAAAACCAIAAAASFvFNAAAAC0lEQVR4nGNgwAQAABQAAX3+Hu4AAAAASUVORK5CYII="
		dot  = "UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA"
	)
	served := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/notes" {
			w.WriteHeader(http.StatusNotFound)
		}
		_, _ = io.WriteString(w, "from afar")
	}))
	t.Cleanup(served.Close)
	path := filepath.Join(t.TempDir(), "notes")
	if err := os.WriteFile(path, []byte("from a path"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := loadedRunner(t, `"handler":"demo.function.sees"`)
	for _, test := range []struct{ picture, attached, want string }{
		{wide, "bm90ZXM=", "PNG 3x2 with notes"},
		{"data:image/png;base64," + wide, served.URL + "/notes", "PNG 3x2 with from afar"},
		{wide, path, "PNG 3x2 with from a path"},
		{wide, served.URL + "/gone", "invalid argument attached: download the file"},
		{wide, "not a file", "invalid argument attached: Input should be"},
		{dot, "bm90ZXM=", "invalid argument picture: a 1x1 image is smaller"},
		{"bm90ZXM=", "bm90ZXM=", "invalid argument picture: Input should be a PNG, JPEG or WEBP image"},
	} {
		got := s.invoke(`{"kwargs":{"picture":"`+test.picture+`","attached":"`+test.attached+`"}}`, "")
		answer := strings.Trim(got.payload, `"`)
		if failure, failed := got.header["error"].(map[string]any); failed {
			answer = fmt.Sprint(failure["message"])
		}
		if !strings.HasPrefix(answer, test.want) {
			t.Errorf("%.30s with %s gave %q, want %q", test.picture, test.attached, answer, test.want)
		}
	}
}

func TestAFailuresTypeIsTheErrorsOwnAndTheRunnerKeepsServing(t *testing.T) {
	t.Parallel()
	s := loadedRunner(t, `"handler":"demo.function.fail"`)
	for _, test := range []struct{ mode, kind, message, traceback string }{
		{"error", "lazycloud_test.boom", "exploded", "lazycloud_test.boom: exploded"},
		{"panic", "panic", "out of cheese", "program_test.go"},
		{"nil pointer", "lazycloud_test.wrapping", "<nil>", "lazycloud_test.wrapping"},
		{"goexit", "", "the handler ended its goroutine", "runtime.Goexit"},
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
	if code, stderr := s.finish(); code != 0 {
		t.Errorf("exit %d: %s", code, stderr)
	}
}

func TestALogRecordIsItsAttemptsOutput(t *testing.T) {
	t.Parallel()
	s := loadedRunner(t, `"handler":"demo.function.logs","concurrency":2`)
	if got := s.invoke(`{}`, ""); got.header["type"] != "output" || got.header["attempt_id"] != "a1" || !strings.Contains(got.payload, "logged by=slog") {
		t.Errorf("logged as %v %q", got.header, got.payload)
	}
}

func TestAnAttemptThePlatformEndsStopsItsContextAndHasNoAnswer(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ deadline, why string }{
		"when it is cancelled": {why: "context canceled"},
		"when it times out":    {deadline: `,"deadline":"2026-01-02T03:04:05Z"`, why: "context deadline exceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := loadedRunner(t, `"handler":"demo.function.waits","concurrency":2`)
			if got := s.invoke(`{}`, test.deadline); got.payload != "waiting\n" {
				t.Fatalf("wrote %v %q", got.header, got.payload)
			}
			if test.deadline == "" {
				if err := s.program.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			}
			if got := s.receive(); got.payload != "stopped: "+test.why+"\n" {
				t.Errorf("wrote %v %q", got.header, got.payload)
			}
			_ = s.program.Process.Signal(syscall.SIGTERM)
			if rest, err := io.ReadAll(s.socket); err != nil || len(rest) != 0 {
				t.Errorf("answered %q, %v", rest, err)
			}
		})
	}
}

func (s *supervised) read() string {
	s.t.Helper()
	r, err := http.NewRequestWithContext(s.t.Context(), http.MethodGet, "http://worker/", nil)
	if err != nil {
		s.t.Fatal(err)
	}
	answer, err := s.client.Do(r)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = answer.Body.Close() }()
	content, err := io.ReadAll(answer.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	if answer.StatusCode != http.StatusOK {
		s.t.Errorf("a Reply that names no status answered %d", answer.StatusCode)
	}
	return string(content)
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
			load: `"handler":"demo.endpoint.last","http":{"kind":"endpoint","concurrency":1}`, answer: (*supervised).read,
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
	// The runner exits only once the handler's stream, which never ends by
	// itself, was given up.
	if code, stderr := s.finish(); code != 0 {
		t.Errorf("exit %d: %s", code, stderr)
	}
}
