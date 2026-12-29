//go:build hostruntime

package agent

import (
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
	"github.com/AmbientWare/lazycloud/internal/traffic/traffictest"
)

const openThroughout = `
import http.client, http.server, os, socket, threading, time
class Served(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/held":
            print("holding a request", flush=True)
            while not os.path.exists("/tmp/answer"):
                time.sleep(0.05)
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"served")
    def log_message(self, *args):
        pass
def call():
    conn = http.client.HTTPConnection("platform")
    conn.sock = socket.socket(socket.AF_UNIX)
    conn.sock.connect(os.environ["LAZYCLOUD_CONTAINER_API"])
    conn.request("GET", "/v1/x")
    print("the server", conn.getresponse().read().decode(), flush=True)
threading.Thread(target=call).start()
server = http.server.ThreadingHTTPServer(("0.0.0.0", 8000), Served)
threading.Thread(target=server.serve_forever).start()
` + podClient

func TestWhatIsOpenThroughAHostOutlivesItsAgent(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name  string
		build string
	}{{"when the next runs the same build", ""}, {"when the next brings another build", "another"}} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pod := traffictest.NewPodHost(t)
			e := newEnv(t)
			e.server.data.ServePods(traffictest.NewPods(pod, pod.Route()))
			first := e.startAgent()
			session := e.session()
			start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", openThroughout, strconv.Itoa(int(pod.Port))}, Ports: []int32{8000}})
			id := start.GetStart().GetContainerId()
			session.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.7"}, id))
			session.send(t, start)
			session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
			held := e.server.data.Assign(t, traffictest.Port(id, 8000, "/held"))
			held.SendBody(t, nil)
			waitLog(t, e.server, id, "holding a request")
			waitLog(t, e.server, id, "echoed once")
			<-e.server.api.Asked
			programs, listens := e.trafficPrograms(t), e.server.data.Listens()
			served := func(when string) {
				t.Helper()
				if got := e.server.data.Send(t, traffictest.Port(id, 8000, "/"), ""); got.Status != http.StatusOK || got.Body != "served" {
					t.Fatalf("a request %s was answered %+v", when, got)
				}
			}

			first.stop()
			served("while no agent ran")
			e.startAgent(func(c *Config) {
				if row.build != "" {
					c.TrafficPath = anotherBuild(t, c.TrafficPath, row.build)
				}
			})
			next := e.session()
			next.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.7"}, id))
			next.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
			if row.build != "" {
				testkit.Eventually(t, "only the next build's program takes requests", func() bool {
					now := e.server.data.Listens()
					return len(now) == 1 && !slices.Equal(now, listens)
				})
				if now := e.trafficPrograms(t); len(now) != 2 {
					t.Fatalf("traffic programs %v run; want the one before, %v, to finish what it holds beside the next", now, programs)
				}
			}
			for range 20 {
				served("under the next agent")
			}

			testkit.MustDocker(t, "exec", "lazycloud-"+id, "touch", "/tmp/answer")
			if got := held.Answer(t); got.Status != http.StatusOK || got.Body != "served" {
				t.Fatalf("the request held throughout was answered %+v", got)
			}
			held.End()
			close(e.server.api.Answer)
			waitLog(t, e.server, id, "the server "+traffictest.Answered)
			next.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.7", "go.shop.internal": "198.18.0.8"}, id))
			waitLog(t, e.server, id, "echoed twice")
			waitLog(t, e.server, id, "the pod ended with b''")
			if row.build == "" {
				if now := e.trafficPrograms(t); !slices.Equal(now, programs) || !slices.Equal(e.server.data.Listens(), listens) {
					t.Fatalf("traffic programs %v run after an agent of the same build started; want %v and its data connection kept", now, programs)
				}
				return
			}
			testkit.Eventually(t, "the program before ends once nothing of it is open", func() bool {
				now := e.trafficPrograms(t)
				return len(now) == 1 && !slices.Equal(now, programs)
			})
		})
	}
}

const callsAPI = `
import http.client, os, socket
conn = http.client.HTTPConnection("platform")
conn.sock = socket.socket(socket.AF_UNIX)
conn.sock.settimeout(30)
conn.sock.connect(os.environ["LAZYCLOUD_CONTAINER_API"])
conn.request("GET", "/v1/x")
print(conn.getresponse().read().decode())
`

const reachesPod = `
import socket, sys
conn = socket.create_connection(("db.shop.internal", int(sys.argv[1])), timeout=5)
conn.settimeout(5)
conn.sendall(b"ping")
print(conn.recv(4).decode())
`

func TestAContainerIsServedAgainAfterItsHostsTrafficProgramIsGone(t *testing.T) {
	t.Parallel()
	pod := traffictest.NewPodHost(t)
	e := newEnv(t)
	close(e.server.api.Answer)
	e.server.data.ServePods(traffictest.NewPods(pod, pod.Route()))
	e.metricsInterval = 200 * time.Millisecond
	first := e.startAgent()
	session := e.session()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-m", "http.server", "8000"}, Ports: []int32{8000}})
	id := start.GetStart().GetContainerId()
	names := podNames(map[string]string{"db.shop.internal": "198.18.0.7"}, id)
	session.send(t, names)
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	run := func(script string, args ...string) string {
		out, _ := testkit.Docker(t, append([]string{"exec", "lazycloud-" + id, "python3", "-c", script}, args...)...)
		return out
	}
	served := func(t *testing.T) {
		t.Helper()
		testkit.Eventually(t, "the container reaches the pod", func() bool { return run(reachesPod, strconv.Itoa(int(pod.Port))) == "ping" })
		testkit.Eventually(t, "the container's API call is answered", func() bool { return run(callsAPI) == traffictest.Answered })
		if got := e.server.data.Send(t, traffictest.Port(id, 8000, "/"), ""); got.Status != http.StatusOK {
			t.Fatalf("a request to the container was answered %+v", got)
		}
	}
	served(t)

	t.Run("because it crashed", func(t *testing.T) {
		counter := counted(t, session, id)
		for _, pid := range e.trafficPrograms(t) {
			if err := unix.Kill(pid, unix.SIGKILL); err != nil {
				t.Fatal(err)
			}
		}
		served(t)
		if now := counted(t, session, id); now != counter {
			t.Fatalf("the container's egress is counted anew by %s, so what %s held is not billed", now, counter)
		}
	})
	t.Run("because an agent of another build came and went without a session's word", func(t *testing.T) {
		programs := e.trafficPrograms(t)
		first.stop()
		other := e.startAgent(func(c *Config) { c.TrafficPath = anotherBuild(t, c.TrafficPath, "another") })
		e.session()
		testkit.Eventually(t, "the other build's program takes the container's API calls", func() bool {
			return len(e.trafficPrograms(t)) == 2 && run(callsAPI) == traffictest.Answered
		})
		other.stop()
		e.startAgent()
		e.session().send(t, names)
		testkit.Eventually(t, "one program that is neither runs", func() bool {
			now := e.trafficPrograms(t)
			return len(now) == 1 && !slices.Equal(now, programs)
		})
		served(t)
	})
}

func counted(t *testing.T, s *serverSession, container string) string {
	t.Helper()
	seen := len(s.messages())
	var id string
	testkit.Eventually(t, "the agent reports the container's egress", func() bool {
		for _, m := range s.messages()[seen:] {
			for _, c := range m.GetMetrics().GetEgress() {
				if c.GetContainerId() == container {
					id = c.GetCounterId()
				}
			}
		}
		return id != ""
	})
	return id
}

func (e *env) trafficPrograms(t *testing.T) []int {
	t.Helper()
	running, err := traffictest.Running(t.Context(), filepath.Join(e.stateDir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	return running
}

// A shell writes the copy: a process this one starts meanwhile would hold a file it writes itself,
// which then could not be run.
func anotherBuild(t *testing.T, path, build string) string {
	t.Helper()
	other := filepath.Join(t.TempDir(), build)
	if out, err := exec.CommandContext(t.Context(), "sh", "-c", `cp "$1" "$2" && printf %s "$3" >>"$2"`, "sh", path, other, build).CombinedOutput(); err != nil {
		t.Fatalf("copy the traffic program: %v: %s", err, out)
	}
	return other
}
