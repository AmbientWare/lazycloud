//go:build hostruntime

package agent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefstest"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const (
	testBuildBase = platformimages.Mount
	testWorkspace = "6f0c2b7e-3f4a-4c1d-9b8e-2a5d7c9e1f30"
)

func buildBase(t *testing.T, registry string) string {
	t.Helper()
	img, err := imagefstest.Image(t.Context(), testBuildBase, v1.Platform{OS: "linux", Architecture: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	dst, err := name.ParseReference(registry+"/lazycloud/base:test", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(dst, img, remote.WithContext(t.Context())); err != nil {
		t.Fatalf("copy %s to %s: %v", testBuildBase, dst, err)
	}
	return dst.String()
}

func pullBuilt(t *testing.T, reference string) {
	t.Helper()
	if out, err := exec.CommandContext(t.Context(), "docker", "pull", "--platform", "linux/amd64", reference).CombinedOutput(); err != nil {
		t.Fatalf("pull %s: %v\n%s", reference, err, out)
	}
}

func buildCommand(registry, dockerfile string) *hostproto.ServerMessage {
	return &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Start{Start: &hostproto.StartContainer{
		ContainerId: uuid.NewString(),
		Resources:   &hostproto.Resources{CpuMillis: 1000, MemoryBytes: 1 << 30, MemoryLimitBytes: 4 << 30},
		Build: &hostproto.ImageBuild{
			BuildId: uuid.NewString(), Attempt: 1, Dockerfile: dockerfile, Platform: "linux/amd64",
			PushRepository: registry + "/lazycloud/images", CacheRef: registry + "/lazycloud/cache:test",
			InsecureRegistry: true, Deadline: timestamppb.New(time.Now().Add(10 * time.Minute)),
			CacheWorkspaceId: testWorkspace,
		},
	}}}
}

func (e *env) firstBuildOutcome(container string) *hostproto.CompleteImageBuildRequest {
	e.t.Helper()
	view := e.server.view
	return awaited(e.t, view.awaitBuild, "the outcome of the build in "+container, func() *hostproto.CompleteImageBuildRequest {
		if len(view.builds[container]) == 0 {
			return nil
		}
		return view.builds[container][0]
	})
}

func (e *env) buildOutcomes(container string) []*hostproto.CompleteImageBuildRequest {
	e.server.view.mu.Lock()
	defer e.server.view.mu.Unlock()
	return slices.Clone(e.server.view.builds[container])
}

func TestAgentBuildReportsItsOneOutcome(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	registry := startTestRegistry(t)
	base := buildBase(t, registry)
	e.startAgent()
	session := e.session()
	const built = "\nRUN <<'LAZYCLOUD_STEP'\necho built > /proof\nLAZYCLOUD_STEP\n"

	start := buildCommand(registry, "FROM "+base+built)
	container := start.GetStart().GetContainerId()
	session.send(t, start)
	outcome := e.firstBuildOutcome(container)
	digest := outcome.GetDigest()
	if !strings.HasPrefix(digest, "sha256:") {
		t.Fatalf("want a pushed digest, got %v\noutput:\n%s", outcome, e.server.buildOutput())
	}
	exit := session.phase(t, container, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED).GetExit()
	if exit.GetReason() != hostproto.ExitReason_EXIT_REASON_STOPPED || exit.GetExitCode() != 0 {
		t.Fatalf("a finished build exits as stopped: %v", exit)
	}
	probe, err := http.NewRequestWithContext(t.Context(), http.MethodHead, "http://"+registry+"/v2/lazycloud/cache/manifests/test", nil)
	if err != nil {
		t.Fatal(err)
	}
	probe.Header.Set("Accept", "application/vnd.oci.image.manifest.v1+json")
	cache, err := http.DefaultClient.Do(probe)
	if err != nil {
		t.Fatal(err)
	}
	_ = cache.Body.Close()
	if cache.StatusCode != http.StatusOK {
		t.Fatalf("the build cache was not exported: %s", cache.Status)
	}
	if out := e.server.buildOutput(); !strings.Contains(out, "echo built > /proof") || !strings.Contains(out, "pushed "+registry) {
		t.Fatalf("build output streams to the server, got:\n%s", out)
	}

	reference := registry + "/lazycloud/images@" + digest
	t.Cleanup(func() { _ = exec.CommandContext(context.Background(), "docker", "image", "rm", "-f", reference).Run() })
	pullBuilt(t, reference)
	proof, err := exec.CommandContext(t.Context(), "docker", "run", "--rm", reference, "cat", "/proof").Output()
	if err != nil || strings.TrimSpace(string(proof)) != "built" {
		t.Fatalf("the pulled image holds the build's file: %q %v", proof, err)
	}

	start = buildCommand(registry, "FROM "+base+built)
	start.GetStart().GetBuild().CacheRef = "127.0.0.1:1/lazycloud/cache:test"
	container = start.GetStart().GetContainerId()
	session.send(t, start)
	if outcome := e.firstBuildOutcome(container); !strings.HasPrefix(outcome.GetDigest(), "sha256:") {
		t.Fatalf("a build whose cache export fails pushed no digest: %v\noutput:\n%s", outcome, e.server.buildOutput())
	}
	exit = session.phase(t, container, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED).GetExit()
	if exit.GetReason() != hostproto.ExitReason_EXIT_REASON_STOPPED || exit.GetExitCode() == 0 {
		t.Fatalf("the exit tells of the failed cache export: %v", exit)
	}
	if outcomes := e.buildOutcomes(container); len(outcomes) != 1 {
		t.Fatalf("a build whose cache export failed reported another outcome: %v", outcomes)
	}

	start = buildCommand(registry, "FROM "+base+"\nRUN echo about to fail && exit 3\n")
	session.send(t, start)
	if failure := e.firstBuildOutcome(start.GetStart().GetContainerId()).GetFailure(); !strings.Contains(failure, "about to fail") {
		t.Fatalf("the failure carries the end of the output: %q", failure)
	}
	session.phase(t, start.GetStart().GetContainerId(), hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)

	missing := "@sha256:" + strings.Repeat("0", 64)
	for source, transient := range map[string]bool{
		registry + "/lazycloud/platform/tool" + missing:             true,
		startTestRegistry(t) + "/lazycloud/platform/tool" + missing: false,
	} {
		start = buildCommand(registry, "FROM "+base+"\nCOPY --from="+source+" /tool /tool\n")
		session.send(t, start)
		if outcome := e.firstBuildOutcome(start.GetStart().GetContainerId()); outcome.GetFailure() == "" || outcome.GetFailureTransient() != transient {
			t.Errorf("a build that cannot fetch %s: %v, want a failure with transient %v", source, outcome, transient)
		}
		session.phase(t, start.GetStart().GetContainerId(), hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
	}

	start = buildCommand(registry, "FROM "+base+"\nRUN sleep 300\n")
	container = start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, container, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	session.send(t, stopCommand(container, 10))
	exit = session.phase(t, container, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED).GetExit()
	if exit.GetReason() != hostproto.ExitReason_EXIT_REASON_STOPPED {
		t.Fatalf("a stopped build exits as stopped: %v", exit)
	}
	if outcomes := e.buildOutcomes(container); len(outcomes) != 0 {
		t.Fatalf("a stopped build reported an outcome: %v", outcomes)
	}
	testkit.Eventually(t, "the build containers are removed after their exit reports", func() bool { return e.containers() == 0 })
}

func TestAgentBuildSecretsReachOnlyTheStepThatMountsThem(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	registry := startTestRegistry(t)
	base := buildBase(t, registry)
	e.startAgent()
	session := e.session()

	const secret = "s3cr3t-0f-the-build-7d1e"
	start := buildCommand(registry, "FROM "+base+
		"\nRUN --mount=type=secret,id=TOKEN,env=TOKEN,required=true <<'LAZYCLOUD_STEP'\n"+
		"printf %s \"$TOKEN\" | sha256sum | cut -d' ' -f1 > /proof\nLAZYCLOUD_STEP\n"+
		"RUN test -z \"$TOKEN\" && ! test -e /run/secrets/TOKEN\n")
	start.GetStart().GetBuild().Secrets = map[string]string{"TOKEN": secret}
	container := start.GetStart().GetContainerId()
	session.send(t, start)
	outcome := e.firstBuildOutcome(container)
	if !strings.HasPrefix(outcome.GetDigest(), "sha256:") {
		t.Fatalf("want a pushed digest, got %v\noutput:\n%s", outcome, e.server.buildOutput())
	}
	session.phase(t, container, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
	if strings.Contains(e.server.buildOutput(), secret) {
		t.Fatal("the build output holds the secret")
	}

	reference := registry + "/lazycloud/images@" + outcome.GetDigest()
	t.Cleanup(func() { _ = exec.CommandContext(context.Background(), "docker", "image", "rm", "-f", reference).Run() })
	pullBuilt(t, reference)
	proof, err := exec.CommandContext(t.Context(), "docker", "run", "--rm", reference, "cat", "/proof").Output()
	sum := sha256.Sum256([]byte(secret))
	if err != nil || strings.TrimSpace(string(proof)) != hex.EncodeToString(sum[:]) {
		t.Fatalf("the step read the secret: %q %v", proof, err)
	}
	history, err := exec.CommandContext(t.Context(), "docker", "history", "--no-trunc", reference).Output()
	if err != nil {
		t.Fatal(err)
	}
	config, err := exec.CommandContext(t.Context(), "docker", "image", "inspect", reference).Output()
	if err != nil {
		t.Fatal(err)
	}
	created, err := exec.CommandContext(t.Context(), "docker", "create", "--label", e.label(), reference).Output()
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(string(created))
	t.Cleanup(func() { _ = exec.CommandContext(context.Background(), "docker", "rm", "-f", id).Run() })
	files, err := exec.CommandContext(t.Context(), "docker", "export", id).Output()
	if err != nil {
		t.Fatal(err)
	}
	for what, data := range map[string][]byte{"history": history, "config": config, "files": files} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatalf("the image's %s hold the secret", what)
		}
	}
	err = filepath.WalkDir(e.stateDir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "TOKEN" {
			return fmt.Errorf("the host still holds %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAgentBuildCachesStayWithTheirWorkspace(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	registry := startTestRegistry(t)
	base := buildBase(t, registry)
	e.startAgent()
	session := e.session()
	build := func(workspace, step string) {
		t.Helper()
		start := buildCommand(registry, "FROM "+base+"\nRUN --mount=type=cache,id=probe,target=/probe "+step+"\n")
		b := start.GetStart().GetBuild()
		b.CacheWorkspaceId, b.CacheRef = workspace, registry+"/lazycloud/cache:"+cmp.Or(workspace, "shared")
		session.send(t, start)
		if outcome := e.firstBuildOutcome(start.GetStart().GetContainerId()); outcome.GetDigest() == "" {
			t.Fatalf("workspace %s: %q failed: %s", workspace, step, outcome.GetFailure())
		}
		session.phase(t, start.GetStart().GetContainerId(), hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
	}
	build(testWorkspace, "echo kept > /probe/marker")
	build("", "test ! -e /probe/marker")
	build(uuid.NewString(), "test ! -e /probe/marker")
	build(testWorkspace, "test -e /probe/marker")
}
