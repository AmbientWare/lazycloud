package conformance_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/runnerproto"
	"github.com/AmbientWare/lazycloud/internal/runtimes"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func checkProtocol(t *testing.T, programs *runners) {
	t.Helper()
	invoke := func(id, payload string) func(*bareRunner) {
		return func(r *bareRunner) {
			r.send(runnerproto.Invoke{Type: runnerproto.InvokeTypeInvoke, TaskId: id, AttemptId: id}, payload)
		}
	}
	load := func(workload string, concurrency int) func(*bareRunner) {
		return func(r *bareRunner) {
			r.load(runnerproto.Load{Handler: *programs.spec(t, workload).Handler, Concurrency: &concurrency})
		}
	}
	raw := func(data []byte) func(*bareRunner) {
		return func(r *bareRunner) {
			if _, err := r.socket.Write(data); err != nil {
				r.t.Fatal(err)
			}
		}
	}
	frame := func(header string) func(*bareRunner) {
		return func(r *bareRunner) { r.send(json.RawMessage(header), "") }
	}
	long := []string{strings.Repeat("a", 300<<10), strings.Repeat("é", 200<<10), strings.Repeat("✓", 100<<10)}
	for _, row := range []struct {
		name  string
		steps []func(*bareRunner)
		exit  int
	}{
		{name: "a runner closed before it loads ends well", steps: []func(*bareRunner){(*bareRunner).close}},
		{name: "an attempt before the load breaks the protocol", steps: []func(*bareRunner){invoke("a", "{}")}, exit: 2},
		{name: "a frame of an unknown type breaks the protocol", steps: []func(*bareRunner){frame(`{"type": "shutdown"}`)}, exit: 2},
		{name: "another protocol version breaks the protocol", steps: []func(*bareRunner){frame(`{"type": "load", "protocol_version": 2, "handler": "app"}`)}, exit: 2},
		{name: "a header over its limit breaks the protocol", steps: []func(*bareRunner){raw(binary.BigEndian.AppendUint32(nil, runnerproto.MaxHeaderBytes+1))}, exit: 2},
		{
			name:  "an attempt above the concurrency breaks the protocol",
			steps: []func(*bareRunner){load("meet", 2), invoke("a", `{"args": ["a"]}`), invoke("b", `{"args": ["b"]}`), invoke("c", `{"args": ["c"]}`)}, exit: 2,
		},
		{name: "a handler that does not load is reported before the runner exits", steps: []func(*bareRunner){
			frame(`{"type": "load", "protocol_version": 1, "handler": "app.nothing"}`),
			func(r *bareRunner) {
				var failed runnerproto.LoadFailed
				if got := r.receive(); got.Type != runnerproto.FrameLoadFailed || got.Decode(&failed) != nil || failed.Error.Message == "" {
					r.t.Errorf("a handler that is not there was answered with %s", got.Header)
				}
			},
		}, exit: 1},
		{name: "a realtime caller that leaves its answers unread does not keep the runner", steps: []func(*bareRunner){
			func(r *bareRunner) {
				r.load(runnerproto.Load{Handler: *programs.spec(t, "chat").Handler, Http: &runnerproto.HttpServing{Kind: runnerproto.Realtime, Concurrency: 1}})
				r.flood()
			}, (*bareRunner).close,
		}},
		{name: "an answer without content leaves its connection to the next request", steps: []func(*bareRunner){
			func(r *bareRunner) {
				r.load(runnerproto.Load{Handler: *programs.spec(t, "reply").Handler, Http: &runnerproto.HttpServing{Kind: runnerproto.Endpoint, Concurrency: 1}})
				r.requests([]string{"empty", "bytes"}, []string{"204 ", "200 raw"})
			}, (*bareRunner).close,
		}},
		{name: "a reply makes room for the next attempt", steps: []func(*bareRunner){load("add", 2), func(r *bareRunner) {
			next := invoke("a", `{"args": [1, 5]}`)
			next(r)
			next(r)
			for range 2000 {
				if got := r.answer(); string(got.Payload) != "6" {
					r.t.Fatalf("answered %s %s", got.Header, got.Payload)
				}
				next(r)
			}
			r.answer()
			r.answer()
		}, (*bareRunner).close}},
		{name: "an attempt past its deadline is not answered", steps: []func(*bareRunner){load("selective", 2), func(r *bareRunner) {
			past := time.Now().Add(-time.Second)
			r.send(runnerproto.Invoke{Type: runnerproto.InvokeTypeInvoke, TaskId: "late", AttemptId: "late", Deadline: &past}, `{}`)
			invoke("next", `{}`)(r)
			var failed runnerproto.Failed
			if got := r.answer(); got.Type != runnerproto.FrameFailed || got.Decode(&failed) != nil || failed.AttemptId != "next" {
				r.t.Errorf("the first answer is %s; want the failure of the attempt after the late one", got.Header)
			}
		}, (*bareRunner).kill}, exit: -1},
		{name: "output over a frame's limit is split between characters", steps: []func(*bareRunner){load("meet", 3), func(r *bareRunner) {
			for n, name := range long {
				input, err := json.Marshal(map[string]any{"args": []string{name}})
				if err != nil {
					r.t.Fatal(err)
				}
				invoke(strconv.Itoa(n), string(input))(r)
			}
			written := map[string]string{}
			for answers := 0; answers < len(long); {
				got := r.receive()
				if got.Type != runnerproto.FrameOutput {
					answers++
					continue
				}
				var output runnerproto.Output
				if got.Decode(&output) != nil || len(got.Payload) > 256<<10 || !utf8.Valid(got.Payload) {
					r.t.Errorf("a frame of %d bytes, valid text: %t", len(got.Payload), utf8.Valid(got.Payload))
				}
				written[output.AttemptId+string(output.Stream)] += string(got.Payload)
			}
			for n, name := range long {
				if id := strconv.Itoa(n); written[id+"stdout"] != name+" arrived\n"+name+" left\n" || written[id+"stderr"] != name+" waved\n" {
					r.t.Errorf("the output of attempt %d did not arrive whole", n)
				}
			}
		}, (*bareRunner).close}},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			r := startBareRunner(t, programs.spec(t, "add"), programs.source(t, "add"))
			for _, step := range row.steps {
				step(r)
			}
			_ = r.program.Wait()
			if code := r.program.ProcessState.ExitCode(); code != row.exit {
				t.Errorf("exit %d; want %d: %s", code, row.exit, &r.log)
			}
		})
	}
}

type bareRunner struct {
	t       *testing.T
	socket  net.Conn
	http    string
	program *exec.Cmd
	log     bytes.Buffer
}

func startBareRunner(t *testing.T, spec apitypes.WorkloadSpec, directory string) *bareRunner {
	t.Helper()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	ours, theirs := os.NewFile(uintptr(pair[0]), "supervisor"), os.NewFile(uintptr(pair[1]), "runner")
	defer func() { _ = errors.Join(ours.Close(), theirs.Close()) }()
	socket, err := net.FileConn(ours)
	if err != nil {
		t.Fatal(err)
	}
	if err := socket.SetDeadline(time.Now().Add(testkit.WaitLimit)); err != nil {
		t.Fatal(err)
	}
	runtime, err := runtimes.Of(*spec.Runtime)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testkit.WaitLimit)
	t.Cleanup(cancel)
	command := runtime.Command()
	serving := filepath.Join(testkit.ShortDir(t), "http.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: serving})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	accepting, err := listener.File()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = accepting.Close() }()
	r := &bareRunner{t: t, socket: socket, http: serving, program: exec.CommandContext(ctx, command[0], command[1:]...)}
	r.program.Dir = directory
	r.program.Env = append(os.Environ(), "LAZYCLOUD_RUNNER_FD=3", "LAZYCLOUD_HTTP_FD=4")
	r.program.ExtraFiles = []*os.File{theirs, accepting}
	r.program.Stderr = &r.log
	if err := r.program.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.close)
	return r
}

func (r *bareRunner) close() { _ = r.socket.Close() }

func (r *bareRunner) kill() { _ = r.program.Process.Kill() }

func (r *bareRunner) load(load runnerproto.Load) {
	r.t.Helper()
	load.Type, load.ProtocolVersion = runnerproto.LoadTypeLoad, runnerproto.N1
	r.send(load, "")
	if got := r.receive(); got.Type != runnerproto.FrameLoaded {
		r.t.Fatalf("load was answered with %s", got.Header)
	}
}

func (r *bareRunner) requests(kinds, want []string) {
	r.t.Helper()
	conn, err := (&net.Dialer{}).DialContext(r.t.Context(), "unix", r.http)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(testkit.WaitLimit)); err != nil {
		r.t.Fatal(err)
	}
	answers := bufio.NewReader(conn)
	for n, kind := range kinds {
		body := `{"kind": "` + kind + `"}`
		if _, err := fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: runner\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body); err != nil {
			r.t.Fatal(err)
		}
		answer, err := http.ReadResponse(answers, nil)
		if err != nil {
			r.t.Fatalf("request %d: %v", n+1, err)
		}
		text, err := io.ReadAll(answer.Body)
		_ = answer.Body.Close()
		if got := fmt.Sprintf("%d %s", answer.StatusCode, text); err != nil || got != want[n] {
			r.t.Fatalf("request %d was answered %q (%v); want %q", n+1, got, err, want[n])
		}
	}
}

func (r *bareRunner) flood() {
	r.t.Helper()
	socket, _, err := websocket.Dial(r.t.Context(), "ws://runner/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: &http.Transport{ //nolint:bodyclose // the connection is the body
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", r.http)
		},
	}}})
	if err != nil {
		r.t.Fatal(err)
	}
	message := bytes.Repeat([]byte("m"), 256<<10)
	for err == nil {
		ctx, cancel := context.WithTimeout(r.t.Context(), 100*time.Millisecond)
		err = socket.Write(ctx, websocket.MessageText, message)
		cancel()
	}
}

func (r *bareRunner) send(header any, payload string) {
	r.t.Helper()
	if err := runnerproto.WriteFrame(r.socket, header, []byte(payload)); err != nil && !errors.Is(err, unix.EPIPE) {
		r.t.Fatal(err)
	}
}

func (r *bareRunner) receive() runnerproto.Frame {
	r.t.Helper()
	got, err := runnerproto.ReadFrame(r.socket)
	if err != nil {
		if errors.Is(err, io.EOF) {
			_ = r.program.Wait()
		}
		r.t.Fatalf("read a frame: %v: %s", err, &r.log)
	}
	return got
}

func (r *bareRunner) answer() runnerproto.Frame {
	r.t.Helper()
	for {
		if got := r.receive(); got.Type != runnerproto.FrameOutput {
			return got
		}
	}
}
