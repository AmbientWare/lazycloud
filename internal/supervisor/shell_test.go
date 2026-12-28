package supervisor

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type shellClient struct {
	t      *testing.T
	conn   *websocket.Conn
	output strings.Builder
}

func (h *controlHarness) openShell(query string) *shellClient {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.t.Context(), testkit.WaitLimit)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://control/shell"+query, &websocket.DialOptions{HTTPClient: h.client}) //nolint:bodyclose // the WebSocket owns the body
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = conn.CloseNow() })
	return &shellClient{t: h.t, conn: conn}
}

func (s *shellClient) send(text string) {
	s.t.Helper()
	if err := s.conn.Write(s.t.Context(), websocket.MessageBinary, []byte(text)); err != nil {
		s.t.Fatal(err)
	}
}

func (s *shellClient) until(want string) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), testkit.WaitLimit)
	defer cancel()
	for !strings.Contains(s.output.String(), want) {
		kind, data, err := s.conn.Read(ctx)
		if err != nil {
			s.t.Fatalf("waiting for %q in %q: %v", want, s.output.String(), err)
		}
		if kind == websocket.MessageBinary {
			s.output.Write(data)
		}
	}
}

func (s *shellClient) exit() int {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), testkit.WaitLimit)
	defer cancel()
	code := -1
	for {
		kind, data, err := s.conn.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) != websocket.StatusNormalClosure || code < 0 {
				s.t.Fatalf("close %v after exit code %d", err, code)
			}
			return code
		}
		if kind == websocket.MessageBinary {
			s.output.Write(data)
			continue
		}
		var m shellMessage
		if json.Unmarshal(data, &m) == nil && m.Type == "exit" && m.Code != nil {
			code = *m.Code
		}
	}
}

func TestShellRunsALoginShellOnAPTY(t *testing.T) {
	t.Parallel()
	h := startControl(t, nil)
	s := h.openShell("?cols=100&rows=40&term=xterm-test")
	s.send("echo \"T=$TERM H=$HOME P=$(pwd) A=$0\"; stty size; tty; echo DO\"\"NE\n")
	s.until("DONE")
	out := s.output.String()
	for _, want := range []string{"T=xterm-test", "H=" + currentLogin().home, "P=" + workspaceDir, "40 100", "/dev/pts/"} {
		if want == "P="+workspaceDir && !usableDir(workspaceDir) {
			want = "P=" + sessionDir(currentLogin())
		}
		if !strings.Contains(out, want) {
			t.Fatalf("shell output %q lacks %q", out, want)
		}
	}
	if !strings.Contains(out, "A=-") {
		t.Fatalf("not a login shell: %q", out)
	}
	if err := s.conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"resize","cols":50,"rows":12}`)); err != nil {
		t.Fatal(err)
	}
	s.send("stty size\n")
	s.until("12 50")
	s.send("exit 7\n")
	if code := s.exit(); code != 7 {
		t.Fatalf("exit code %d", code)
	}

	left := h.openShell("")
	left.send("trap '' HUP; echo p\"\"id=$$ DO\"\"NE\n")
	left.until("DONE")
	text := left.output.String()
	start := strings.Index(text, "pid=") + len("pid=")
	end := start
	for end < len(text) && text[end] >= '0' && text[end] <= '9' {
		end++
	}
	pid, err := strconv.Atoi(text[start:end])
	if err != nil {
		t.Fatalf("pid in %q: %v", text, err)
	}
	_ = left.conn.CloseNow()
	testkit.Eventually(t, "a shell ignoring SIGHUP ends with its client", func() bool { return unix.Kill(pid, 0) != nil })
}
