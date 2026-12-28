package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type controlHarness struct {
	t         *testing.T
	ctl       *control
	socket    string
	workspace string
	client    *http.Client
}

func startControl(t *testing.T, sshIdentity *hostproto.SshServer) *controlHarness {
	t.Helper()
	dir := testkit.ShortDir(t)
	ctl, err := newControl(slog.New(slog.NewTextHandler(os.Stderr, nil)), newChildren(), sshIdentity)
	if err != nil {
		t.Fatal(err)
	}
	ctl.workspace = filepath.Join(dir, "workspace")
	if err := os.Mkdir(ctl.workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "control.sock")
	if err := ctl.listen(t.Context(), socket); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ctl.close)
	return &controlHarness{t: t, ctl: ctl, socket: socket, workspace: ctl.workspace, client: unixClient(socket)}
}

func unixClient(socket string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
}

func (h *controlHarness) do(method, target string, body any, out any) (int, http.Header) {
	h.t.Helper()
	var reader io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		reader = bytes.NewReader(b)
	default:
		data, err := json.Marshal(b)
		if err != nil {
			h.t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(h.t.Context(), method, "http://control"+target, reader)
	if err != nil {
		h.t.Fatal(err)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	if out != nil {
		if raw, ok := out.(*[]byte); ok {
			*raw = data
		} else if err := json.Unmarshal(data, out); err != nil {
			h.t.Fatalf("%s %s: decode %q: %v", method, target, data, err)
		}
	}
	return resp.StatusCode, resp.Header
}

func (h *controlHarness) expectError(method, target string, body any, status int, code apitypes.ErrorCode) {
	h.t.Helper()
	var e apitypes.Error
	if got, _ := h.do(method, target, body, &e); got != status || e.Code != code {
		h.t.Fatalf("%s %s: %d %+v, want %d %s", method, target, got, e, status, code)
	}
}

func (h *controlHarness) start(args []string, env map[string]string) apitypes.Process {
	h.t.Helper()
	req := apitypes.ProcessRequest{Args: args}
	if env != nil {
		req.Env = &env
	}
	var p apitypes.Process
	if status, _ := h.do(http.MethodPost, "/processes", req, &p); status != http.StatusCreated {
		h.t.Fatalf("start %v: %d", args, status)
	}
	return p
}

func (h *controlHarness) wait(id string) apitypes.Process {
	h.t.Helper()
	var p apitypes.Process
	testkit.Eventually(h.t, "process "+id+" exits", func() bool {
		if status, _ := h.do(http.MethodGet, "/processes/"+id+"?wait_seconds=5", nil, &p); status != http.StatusOK {
			h.t.Fatalf("get process %s: %d", id, status)
		}
		return !p.Running
	})
	return p
}

func TestProcessesRunDirectlyWithEnvironmentAndExitCode(t *testing.T) {
	h := startControl(t, nil)
	t.Setenv("WR_CONTAINER_VALUE", "from-container")
	h.ctl.env = containerEnvironment()
	started := h.start([]string{"sh", "-c", `echo "$WR_CONTAINER_VALUE $WR_REQUEST_VALUE $(pwd)"; echo oops >&2; exit 3`},
		map[string]string{"WR_REQUEST_VALUE": "from-request"})
	if !started.Running || started.Pid == 0 || started.ExitCode != nil {
		t.Fatalf("started %+v", started)
	}
	p := h.wait(started.ProcessId)
	want := "from-container from-request " + h.workspace + "\n"
	if p.ExitCode == nil || *p.ExitCode != 3 || p.Stdout != want || p.Stderr != "oops\n" {
		t.Fatalf("exited %+v, want stdout %q", p, want)
	}
	if p.StdoutTruncated || p.StderrTruncated {
		t.Fatalf("truncated %+v", p)
	}
	literal := h.wait(h.start([]string{"echo", "$HOME", "a;b"}, nil).ProcessId)
	if literal.Stdout != "$HOME a;b\n" {
		t.Fatalf("argv echo %q", literal.Stdout)
	}
	var list apitypes.ProcessList
	h.do(http.MethodGet, "/processes", nil, &list)
	if len(list.Processes) != 2 || list.Processes[0].ExitCode == nil || list.Processes[1].ExitCode == nil {
		t.Fatalf("list %+v", list)
	}

	group := h.start([]string{"sh", "-c", "sleep 100 & echo $!; wait"}, nil)
	child := testkit.Await(t, "the process names its background child", func() (int, bool) {
		var running apitypes.Process
		h.do(http.MethodGet, "/processes/"+group.ProcessId, nil, &running)
		pid, err := strconv.Atoi(strings.TrimSpace(running.Stdout))
		return pid, err == nil
	})
	if status, _ := h.do(http.MethodPost, "/processes/"+group.ProcessId+"/kill", nil, nil); status != http.StatusNoContent {
		t.Fatalf("kill: %d", status)
	}
	if exited := h.wait(group.ProcessId); *exited.ExitCode != 128+15 {
		t.Fatalf("after TERM %+v", exited)
	}
	testkit.Eventually(t, "the background child ends with its group", func() bool {
		// An orphan nothing reaps stays as a zombie, which ps marks Z.
		state, err := exec.CommandContext(t.Context(), "ps", "-o", "stat=", "-p", strconv.Itoa(child)).Output()
		return err != nil || strings.HasPrefix(strings.TrimSpace(string(state)), "Z")
	})
	if status, _ := h.do(http.MethodPost, "/processes/"+group.ProcessId+"/kill", apitypes.KillRequest{}, nil); status != http.StatusNoContent {
		t.Fatalf("kill exited: %d", status)
	}

	stubborn := h.start([]string{"sh", "-c", `trap "" TERM; echo up; while :; do sleep 1; done`}, nil)
	testkit.Eventually(t, "the process ignores TERM", func() bool {
		var running apitypes.Process
		h.do(http.MethodGet, "/processes/"+stubborn.ProcessId, nil, &running)
		return running.Stdout == "up\n"
	})
	if status, _ := h.do(http.MethodPost, "/processes/"+stubborn.ProcessId+"/kill", nil, nil); status != http.StatusNoContent {
		t.Fatalf("kill: %d", status)
	}
	if ended := h.wait(stubborn.ProcessId); *ended.ExitCode != 128+9 {
		t.Fatalf("after a kill it ignores %+v", ended)
	}

	late := h.wait(h.start([]string{"sh", "-c", "sleep 100 & echo $!"}, nil).ProcessId)
	holder, err := strconv.Atoi(strings.TrimSpace(late.Stdout))
	if err == nil {
		_ = unix.Kill(holder, unix.SIGKILL)
	}
	if err != nil || !late.StdoutTruncated || !late.StderrTruncated || *late.ExitCode != 0 {
		t.Fatalf("a result while a descendant holds the pipes: %+v", late)
	}
}

func TestFilesUploadDownloadStatAndList(t *testing.T) {
	t.Parallel()
	h := startControl(t, nil)
	content := []byte("hello\nworld\n")
	if status, _ := h.do(http.MethodPut, "/files/content?path=nested/dir/a.txt&mode=384", content, nil); status != http.StatusNoContent {
		t.Fatalf("upload: %d", status)
	}
	info, err := os.Stat(filepath.Join(h.workspace, "nested/dir/a.txt"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("uploaded %v %v", info, err)
	}
	if parent, _ := os.Stat(filepath.Join(h.workspace, "nested")); parent.Mode().Perm() != 0o755 {
		t.Fatalf("parent mode %v", parent.Mode())
	}
	if entries, _ := os.ReadDir(filepath.Join(h.workspace, "nested/dir")); len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
	var got []byte
	status, header := h.do(http.MethodGet, "/files/content?path="+filepath.Join(h.workspace, "nested/dir/a.txt"), nil, &got)
	if status != http.StatusOK || !bytes.Equal(got, content) || header.Get(TruncatedHeader) != "" {
		t.Fatalf("download %d %q %v", status, got, header)
	}
	status, header = h.do(http.MethodGet, "/files/content?path=nested/dir/a.txt&max_bytes=5&truncate=true", nil, &got)
	if status != http.StatusOK || string(got) != "hello" || header.Get(TruncatedHeader) != "true" {
		t.Fatalf("truncated download %d %q %v", status, got, header)
	}
	h.expectError(http.MethodGet, "/files/content?path=nested/dir/a.txt&max_bytes=5", nil, http.StatusRequestEntityTooLarge, apitypes.PayloadTooLarge)

	var stat apitypes.ContainerFile
	h.do(http.MethodGet, "/files/stat?path=nested/dir/a.txt", nil, &stat)
	if stat.Name != "a.txt" || stat.SizeBytes != int64(len(content)) || stat.Permissions != 0o600 || stat.Mode&0o170000 != 0o100000 ||
		stat.IsDir || stat.Owner != strconv.Itoa(os.Getuid()) || stat.ModifiedAt == nil {
		t.Fatalf("stat %+v", stat)
	}

	for _, name := range []string{"c", "a", "b"} {
		h.do(http.MethodPut, "/files/content?path=list/"+name, []byte(name), nil)
	}
	var list apitypes.ContainerFileList
	h.do(http.MethodGet, "/files?path=list&limit=2", nil, &list)
	if len(list.Files) != 2 || list.Files[0].Name != "a" || list.Files[1].Name != "b" || !list.Truncated {
		t.Fatalf("limited list %+v", list)
	}
	h.do(http.MethodGet, "/files?path=list/c", nil, &list)
	if len(list.Files) != 1 || list.Files[0].Name != "c" || list.Truncated {
		t.Fatalf("file list %+v", list)
	}

	text, binary := filepath.Join(h.workspace, "src/a.txt"), filepath.Join(h.workspace, "src/bin.dat")
	h.do(http.MethodPut, "/files/content?path=src/a.txt", []byte("needle one\nxx needle needle\n"), nil)
	h.do(http.MethodPut, "/files/content?path=src/bin.dat", []byte("needle\xff\xfe"), nil)
	var found apitypes.FileMatches
	h.do(http.MethodPost, "/files/find", apitypes.FindInFilesRequest{Path: "src", Pattern: "needle"}, &found)
	if len(found.Matches) != 3 || found.Matches[2] != (apitypes.FileMatch{Path: text, Line: 2, Column: 11, Text: "needle"}) {
		t.Fatalf("matches %+v", found)
	}
	if status, _ := h.do(http.MethodPost, "/files/replace", apitypes.ReplaceInFilesRequest{Path: "src", Pattern: "needle", Replacement: "pin"}, nil); status != http.StatusOK {
		t.Fatalf("replace: %d", status)
	}
	if data, _ := os.ReadFile(text); string(data) != "pin one\nxx pin pin\n" {
		t.Fatalf("rewritten %q", data)
	}
	if data, _ := os.ReadFile(binary); string(data) != "needle\xff\xfe" {
		t.Fatalf("binary file changed: %q", data)
	}

	if status, _ := h.do(http.MethodPost, "/directories?path=d/e", nil, nil); status != http.StatusNoContent {
		t.Fatalf("create a directory: %d", status)
	}
	h.do(http.MethodPut, "/files/content?path=d/e/f.txt", []byte("x"), nil)
	h.expectError(http.MethodDelete, "/files?path=d", nil, http.StatusConflict, apitypes.Conflict)
	h.expectError(http.MethodDelete, "/directories?path=d/e/f.txt", nil, http.StatusConflict, apitypes.Conflict)
	if data, _ := os.ReadFile(filepath.Join(h.workspace, "d/e/f.txt")); string(data) != "x" {
		t.Fatalf("a refused delete left %q", data)
	}
	for _, target := range []string{"/files?path=d/e/f.txt", "/directories?path=d"} {
		if status, _ := h.do(http.MethodDelete, target, nil, nil); status != http.StatusNoContent {
			t.Fatalf("delete %s: %d", target, status)
		}
	}
	if _, err := os.Stat(filepath.Join(h.workspace, "d")); !os.IsNotExist(err) {
		t.Fatalf("directory remains: %v", err)
	}
}
