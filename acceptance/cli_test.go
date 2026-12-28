//go:build hostruntime

package acceptance

import (
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/conformance"
)

func TestTheCLIAndItsShellsWorkAgainstThePlatform(t *testing.T) {
	t.Parallel()
	p := startServer(t, serverOptions{storeInReach: true})
	p.runAgent()
	p.awaitHost()
	client := p.conformanceClient()
	client.Env = append(client.Env, "LAZYCLOUD_TEST_ENDPOINT="+p.api, "LAZYCLOUD_TEST_TOKEN="+p.token, "LAZYCLOUD_TEST_WORKSPACE=ws")
	ran := client.Run(conformance.Bounded(t), "..", "python3", "-m", "pytest", "-q", "-rs", "-p", "no:cacheprovider",
		"python/lazycloud/tests/test_storage_live.py", "python/lazycloud/tests/test_workloads_live.py", "python/tests/acceptance")
	if ran.Err != nil || strings.Contains(string(ran.Stdout), "skipped") {
		t.Fatalf("%v:\n%s%s", ran.Err, ran.Stdout, ran.Stderr)
	}
}
