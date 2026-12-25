//go:build hostruntime

package acceptance

import (
	"net/http"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

const podCallerApp = `
import socket
import subprocess
import sys

RESOLVE = """
import os, socket
os.setgid(65534)
os.setuid(65534)
print(socket.gethostbyname("web.tools.internal"))
"""


def fetch() -> str:
    with socket.create_server(("0.0.0.0", 8080)):
        resolved = subprocess.run([sys.executable, "-c", RESOLVE], capture_output=True, text=True, timeout=60)
        with socket.create_connection(("web.tools.internal", 8080), timeout=170) as conn:
            conn.sendall(b"GET /app.py HTTP/1.0\r\n\r\n")
            conn.shutdown(socket.SHUT_WR)
            reply = b""
            while chunk := conn.recv(65536):
                reply += chunk
    return "resolved " + resolved.stdout.strip() + resolved.stderr + "\n" + reply.decode()
`

func TestAContainerReachesAPodOfItsWorkspaceByName(t *testing.T) {
	t.Parallel()
	p := startPlatform(t)
	source := p.upload(map[string]string{"app.py": podCallerApp})
	web := spec("web", "", source, nil)
	web.Kind, web.Runtime, web.Handler = apitypes.WorkloadKindPod, nil, nil
	web.Pod = &apitypes.PodSpec{
		Kind: apitypes.PodKindPod, Command: &[]string{"python3", "-m", "http.server", "8080"}, Ports: &map[string]int{"http": 8080},
	}
	p.deploy("tools", web, endpointSpec(source, "fetch", "app:fetch", "/"))
	w := p.describe("tools", apitypes.WorkloadKindEndpoint, "fetch")
	status, _, body := p.call(http.MethodGet, w.Url, "")
	if status != http.StatusOK || !strings.Contains(body, "resolved 198.18.0.1") || !strings.Contains(body, "200 OK") || !strings.Contains(body, "web.tools.internal") {
		t.Fatalf("the endpoint read %d %s; want the pod's address and the pod's copy of app.py", status, body)
	}

	var pod apitypes.WorkloadDetail
	if status := p.apiCall(http.MethodGet, "/v1/workspaces/ws/apps/tools/workloads/pod/web", nil, &pod); status != http.StatusOK || pod.Workload.Url == nil {
		t.Fatalf("describe the pod: %d %+v", status, pod.Workload)
	}
	port := *pod.Workload.Url
	for _, expect := range []string{"", "Expect: 100-continue\r\n"} {
		if status := answeredEarly(t, p, port+"/app.py", expect); status != http.StatusNotImplemented {
			t.Fatalf("the pod's port answered a POST whose body stalls, sent with %q, %d; want its server's 501", expect, status)
		}
		if status, _, body := p.call(http.MethodGet, port+"/app.py", ""); status != http.StatusOK || !strings.Contains(body, "web.tools.internal") {
			t.Fatalf("the pod's port answered %d %s; want its copy of app.py", status, body)
		}
	}
}
