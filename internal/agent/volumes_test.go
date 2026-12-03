//go:build hostruntime

package agent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/moby/moby/api/pkg/stdcopy"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func testGeeseFS(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("../../bin/geesefs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Skipf("volume mounts need GeeseFS at %s; run deploy/local/fetch-geesefs.sh", path)
	}
	return path
}

type testStore struct {
	endpoint, region, bucket, accessKey, secretKey string
}

func newTestStore(t *testing.T) testStore {
	t.Helper()
	cfg := storagetest.Config(t)
	return testStore{endpoint: cfg.Endpoint, region: cfg.Region, bucket: cfg.Bucket, accessKey: cfg.AccessKeyID, secretKey: cfg.SecretAccessKey}
}

func (s testStore) grant(workspace string) *hostproto.ServerMessage {
	return &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_StorageGrant{StorageGrant: &hostproto.StorageGrant{
		WorkspaceId: workspace, Endpoint: s.endpoint, Region: s.region, Bucket: s.bucket, ForcePathStyle: true,
		AccessKeyId: s.accessKey, SecretAccessKey: s.secretKey, ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
	}}}
}

func reserveMounters(start *hostproto.ServerMessage, n int64) {
	r := start.GetStart().GetResources()
	r.MountReserveBytes = n * hostproto.MounterMemoryBytes
	r.MemoryBytes += r.MountReserveBytes
}

func platformVolume(workspace, volume, path string, readOnly bool) *hostproto.VolumeMount {
	return &hostproto.VolumeMount{
		MountPath: path, ReadOnly: readOnly,
		Source: &hostproto.VolumeMount_Volume{Volume: &hostproto.PlatformVolume{
			VolumeId: volume, WorkspaceId: workspace, Prefix: "volumes/" + volume + "/",
		}},
	}
}

func volumeStart(e *env, source *hostproto.Source, workspace, volume string, readOnly bool) *hostproto.ServerMessage {
	start := e.startCommand("app:handle", 1)
	start.GetStart().Source = source
	start.GetStart().Volumes = []*hostproto.VolumeMount{platformVolume(workspace, volume, "/volumes/data", readOnly)}
	reserveMounters(start, 1)
	return start
}

func (e *env) startVolume(s *serverSession, source *hostproto.Source, workspace, volume string) string {
	e.t.Helper()
	start := volumeStart(e, source, workspace, volume, false)
	s.send(e.t, start)
	s.phase(e.t, start.GetStart().GetContainerId(), ready)
	return start.GetStart().GetContainerId()
}

func (e *env) write(container, path, text string) {
	e.t.Helper()
	attempt := e.task(container, `{"args": ["write", "`+path+`", "`+text+`"]}`)
	if failure := e.completion(attempt).GetFailure(); failure != nil {
		e.t.Fatalf("write %s in %s: %v", path, container, failure)
	}
}

func (e *env) read(container, path string) string {
	e.t.Helper()
	return result(e.t, e.completion(e.task(container, `{"args": ["read", "`+path+`"]}`)))
}

func (e *env) mounters(all bool, container string) []containertypes.Summary {
	e.t.Helper()
	filters := client.Filters{}.Add("label", "lazycloud.agent="+e.id).Add("label", labelKind+"="+kindMount).
		Add("label", labelContainer+"="+container)
	list, err := e.docker.ContainerList(context.Background(), client.ContainerListOptions{All: all, Filters: filters})
	if err != nil {
		e.t.Fatal(err)
	}
	return list.Items
}

func (e *env) mounter(container string) containertypes.Summary {
	e.t.Helper()
	mounters := e.mounters(false, container)
	if len(mounters) != 1 {
		e.t.Fatalf("%d mounts run for %s", len(mounters), container)
	}
	return mounters[0]
}

func (e *env) sliceDir(container string) string {
	a := &Agent{identity: identity{HostID: e.server.hostID}}
	return filepath.Join(cgroupRoot, "lazycloud.slice", "lazycloud-workloads.slice", a.workloadSlice(container))
}

func (e *env) plantSlice() string {
	e.t.Helper()
	v := newVolumes(&Agent{identity: identity{HostID: e.server.hostID}})
	defer v.close()
	name := v.a.slicePrefix() + "planted.slice"
	if err := v.startSlice(e.t.Context(), name, containertypes.Resources{Memory: 64 << 20, CPUShares: 1024}); err != nil {
		e.t.Fatal(err)
	}
	dir := filepath.Join(cgroupRoot, "lazycloud.slice", "lazycloud-workloads.slice", name)
	if _, err := os.Stat(dir); err != nil {
		e.t.Fatal(err)
	}
	return dir
}

func (e *env) cgroupOf(id string) string {
	e.t.Helper()
	inspect, err := e.docker.ContainerInspect(context.Background(), id, client.ContainerInspectOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	dir, err := cgroupDir(inspect.Container.State.Pid)
	if err != nil {
		e.t.Fatal(err)
	}
	return dir
}

func (e *env) killGeeseFS(id string) {
	e.t.Helper()
	kill, err := e.docker.ExecCreate(context.Background(), id, client.ExecCreateOptions{Cmd: []string{"killall", "-KILL", "geesefs"}})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.docker.ExecStart(context.Background(), kill.ID, client.ExecStartOptions{Detach: true}); err != nil {
		e.t.Fatal(err)
	}
}

func (s *serverSession) adoptedExit(t *testing.T, container string) *hostproto.ContainerExit {
	t.Helper()
	for _, r := range s.hello.GetContainers() {
		if r.GetContainerId() == container && r.GetPhase() == exited {
			return r.GetExit()
		}
	}
	return s.phase(t, container, exited).GetExit()
}

func copyFile(t *testing.T, src string, extra string) string {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), filepath.Base(src))
	if err := os.WriteFile(dst, append(data, extra...), 0o755); err != nil {
		t.Fatal(err)
	}
	return dst
}

func volumeEnv(t *testing.T, configure ...func(*Config)) (*env, *serverSession, testStore) {
	t.Helper()
	geesefs := testGeeseFS(t)
	store := newTestStore(t)
	e := newEnv(t)
	t.Cleanup(e.stopMounts)
	e.geesefs = geesefs
	e.startAgent(configure...)
	return e, e.session(), store
}

func TestVolumesMountThroughWorkspaceBucket(t *testing.T) {
	t.Parallel()
	e, s, store := volumeEnv(t)
	source := serveSource(t, "testdata/volumes")
	workspace, volume, second, other := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := storagetest.Client().PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(store.bucket), Key: aws.String("volumes/" + other + "/private.txt"), Body: strings.NewReader("not yours"),
	}); err != nil {
		t.Fatal(err)
	}

	start := volumeStart(e, source, workspace, volume, false)
	start.GetStart().Volumes = append(start.GetStart().Volumes, platformVolume(workspace, second, "/volumes/second", true))
	s.send(t, start)
	s.send(t, store.grant(workspace))
	writer := start.GetStart().GetContainerId()
	s.phase(t, writer, ready)

	attempt := e.task(writer, `{"args": ["write", "/volumes/data/notes/hello.txt", "hello volume"]}`)
	if got := result(t, e.completion(attempt)); got != "12" {
		t.Fatalf("write: %s", got)
	}
	attempt = e.task(writer, `{"args": ["env", ""]}`)
	if got := result(t, e.completion(attempt)); got != "[]" {
		t.Fatalf("the container sees credentials: %s", got)
	}
	if got := e.list(writer, "/volumes"); !slices.Equal(got, []string{"data", "second"}) {
		t.Fatalf("the container sees volumes %v", got)
	}
	if got := e.list(writer, "/volumes/second"); len(got) != 0 {
		t.Fatalf("the second volume holds %v", got)
	}
	if failure := e.completion(e.task(writer, `{"args": ["write", "/volumes/second/b.txt", "x"]}`)).GetFailure(); failure == nil {
		t.Fatal("the read-only volume accepted a write")
	}

	reader := volumeStart(e, source, workspace, volume, true)
	s.send(t, reader)
	s.phase(t, reader.GetStart().GetContainerId(), ready)
	if got := e.read(reader.GetStart().GetContainerId(), "/volumes/data/notes/hello.txt"); got != `"hello volume"` {
		t.Fatalf("read: %s", got)
	}

	key := "volumes/" + volume + "/notes/hello.txt"
	object, err := storagetest.Client().GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(store.bucket), Key: aws.String(key)})
	if err != nil {
		t.Fatalf("read %s from the bucket: %v", key, err)
	}
	body, _ := io.ReadAll(object.Body)
	_ = object.Body.Close()
	if string(body) != "hello volume" {
		t.Fatalf("bucket holds %q", body)
	}
	info, err := os.Stat(filepath.Join(e.stateDir, "mounts"))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("mount directory mode %v err=%v, want 0700", info.Mode().Perm(), err)
	}

	for _, id := range []string{writer, reader.GetStart().GetContainerId()} {
		slice := e.sliceDir(id)
		if workload, mount := e.cgroupOf("lazycloud-"+id), e.cgroupOf(e.mounter(id).ID); filepath.Dir(workload) != slice || filepath.Dir(mount) != slice {
			t.Fatalf("the workload runs in %s and its mount in %s, not both in %s", workload, mount, slice)
		}
		limit, err := os.ReadFile(filepath.Join(slice, "memory.max"))
		if err != nil || strings.TrimSpace(string(limit)) != strconv.Itoa(256<<20+hostproto.MounterMemoryBytes) {
			t.Fatalf("the slice's memory limit is %q (%v), want the container's with its mounter's", limit, err)
		}
		inspect, err := e.docker.ContainerInspect(t.Context(), "lazycloud-"+id, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if r := inspect.Container.HostConfig.Resources; r.Memory != 256<<20 || r.MemoryReservation != 256<<20 {
			t.Fatalf("the workload's memory limit %d and reservation %d, want the 256 MiB it asked for", r.Memory, r.MemoryReservation)
		}
	}

	customer := cloudBucketStart(e, store.bucketMount("/bucket", "volumes/"+volume+"/"))
	id := customer.GetStart().GetContainerId()
	s.send(t, customer)
	s.phase(t, id, ready)
	if got := e.read(id, "/bucket/notes/hello.txt"); got != `"hello volume"` {
		t.Fatalf("read through a cloud bucket mount: %s", got)
	}
	keys, binds := filepath.Join(e.stateDir, "storage", "buckets", mounterName(id, 0)), filepath.Join(e.stateDir, "binds", mounterName(id, 0))
	if _, err := os.Stat(keys); err != nil {
		t.Fatalf("the bucket's keys: %v", err)
	}
	s.send(t, stopCommand(id, 1))
	s.phase(t, id, exited)
	testkit.Eventually(e.t, "the bucket's mount, binds and keys go with its container", func() bool {
		_, err := os.Stat(keys)
		_, bindsErr := os.Stat(binds)
		return os.IsNotExist(err) && os.IsNotExist(bindsErr) && len(e.mounters(true, id)) == 0
	})
}

func TestLargeVolumeFilesReadWhole(t *testing.T) {
	t.Parallel()
	e, s, store := volumeEnv(t)
	workspace, volume := uuid.NewString(), uuid.NewString()
	// Three files read at once fill the mounter's whole memory if it holds
	// what it reads.
	names := []string{"alone", "first", "second", "third"}
	sums := map[string]string{}
	data := make([]byte, hostproto.MounterMemoryBytes/3)
	for n, name := range names {
		_, _ = rand.NewChaCha8([32]byte{byte(n)}).Read(data)
		sum := sha256.Sum256(data)
		sums[name] = `"` + hex.EncodeToString(sum[:]) + `"`
		if _, err := storagetest.Client().PutObject(t.Context(), &s3.PutObjectInput{
			Bucket: aws.String(store.bucket), Key: aws.String("volumes/" + volume + "/" + name), Body: bytes.NewReader(data),
		}); err != nil {
			t.Fatal(err)
		}
	}
	s.send(t, store.grant(workspace))
	start := volumeStart(e, serveSource(t, "testdata/volumes"), workspace, volume, false)
	start.GetStart().GetFunction().Slots = int32(len(names) - 1)
	id := start.GetStart().GetContainerId()
	s.send(t, start)
	s.phase(t, id, ready)

	if got := result(t, e.completion(e.task(id, `{"args": ["sum", "/volumes/data/alone"]}`))); got != sums["alone"] {
		t.Fatal("alone reads other bytes than were stored")
	}
	reading := map[string]string{}
	for _, name := range names[1:] {
		reading[e.task(id, `{"args": ["sum", "/volumes/data/`+name+`"]}`)] = name
	}
	for range reading {
		select {
		case r := <-e.server.completions:
			if name := reading[r.GetAttemptId()]; result(t, r) != sums[name] {
				t.Fatalf("%s reads other bytes than were stored", name)
			}
		case <-time.After(testkit.WaitLimit):
			t.Fatal("the files were not read")
		}
	}

	inspect, err := e.docker.ContainerInspect(t.Context(), e.mounter(id).ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if state := inspect.Container.State; !state.Running || state.OOMKilled {
		t.Fatalf("the mounter is running %v, killed for memory %v", state.Running, state.OOMKilled)
	}
}

func (e *env) list(container, path string) []string {
	e.t.Helper()
	var names []string
	if err := json.Unmarshal([]byte(result(e.t, e.completion(e.task(container, `{"args": ["list", "`+path+`"]}`)))), &names); err != nil {
		e.t.Fatal(err)
	}
	return names
}

type dockerProxy struct {
	mu    sync.Mutex
	conns []net.Conn
}

func proxyDocker(t *testing.T) *dockerProxy {
	t.Helper()
	daemon := strings.TrimPrefix(cmp.Or(os.Getenv("DOCKER_HOST"), "unix:///var/run/docker.sock"), "unix://")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(testkit.ShortDir(t), "docker.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	t.Setenv("DOCKER_HOST", "unix://"+listener.Addr().String())
	p := &dockerProxy{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			upstream, err := (&net.Dialer{}).DialContext(context.Background(), "unix", daemon)
			if err != nil {
				_ = conn.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, conn, upstream)
			p.mu.Unlock()
			go pipe(conn, upstream)
			go pipe(upstream, conn)
		}
	}()
	return p
}

func pipe(dst, src net.Conn) {
	_, _ = io.Copy(dst, src)
	_ = dst.Close()
	_ = src.Close()
}

func (p *dockerProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, conn := range p.conns {
		_ = conn.Close()
	}
	p.conns = nil
}

func TestAMountThatDiesFailsOnlyItsContainer(t *testing.T) {
	var docker *dockerProxy
	e, s, store := volumeEnv(t, func(*Config) { docker = proxyDocker(t) })
	source := serveSource(t, "testdata/volumes")
	workspace, volume := uuid.NewString(), uuid.NewString()
	s.send(t, store.grant(workspace))
	heavy := e.startVolume(s, source, workspace, volume)
	other := e.startVolume(s, source, workspace, volume)
	e.write(heavy, "/volumes/data/shared.txt", "shared")

	docker.cut()
	e.killGeeseFS(e.mounter(heavy).ID)
	if exit := s.phase(t, heavy, exited).GetExit(); !strings.Contains(exit.GetMessage(), "volume mount") {
		t.Fatalf("exit of the container on the dead mount: %v", exit)
	}
	e.write(other, "/volumes/data/still.txt", "still here")
	if got := e.read(other, "/volumes/data/shared.txt"); got != `"shared"` {
		t.Fatalf("the other container reads %s", got)
	}
	testkit.Eventually(e.t, "the dead mount and its slice go", func() bool {
		_, err := os.Stat(e.sliceDir(heavy))
		return len(e.mounters(true, heavy)) == 0 && os.IsNotExist(err)
	})

	s.send(t, stopCommand(other, 1))
	s.phase(t, other, exited)
	testkit.Eventually(e.t, "the mount and slice go with their container", func() bool {
		_, err := os.Stat(e.sliceDir(other))
		return len(e.mounters(true, other)) == 0 && os.IsNotExist(err)
	})

	// The second mount waits for a grant that never comes, so the first
	// dies while the start is still under way.
	start := e.startCommand("app:handle", 1)
	start.GetStart().Source = source
	start.GetStart().Volumes = []*hostproto.VolumeMount{
		store.bucketMount("/models", "test-buckets/"+uuid.NewString()+"/"),
		platformVolume(uuid.NewString(), uuid.NewString(), "/volumes/data", false),
	}
	reserveMounters(start, 2)
	starting := start.GetStart().GetContainerId()
	s.send(t, start)
	testkit.Eventually(e.t, "the bucket mounts", func() bool {
		return mounted(filepath.Join(e.stateDir, "mounts", mounterName(starting, 0)))
	})
	e.killGeeseFS(e.mounter(starting).ID)
	if r := s.settle(t, starting); r.GetPhase() != exited || r.GetExit().GetReason() != hostproto.ExitReason_EXIT_REASON_START_FAILED ||
		!strings.Contains(r.GetExit().GetMessage(), "exited") {
		t.Fatalf("a start whose mount died: %v", r)
	}
}

func TestMountsVerifyTheirStoreAgainstTheTrustBundle(t *testing.T) {
	t.Parallel()
	geesefs := testGeeseFS(t)
	store := newTestStore(t)
	target, err := url.Parse(store.endpoint)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(target))
	t.Cleanup(proxy.Close)
	store.endpoint = proxy.URL
	bundle, _, _ := writeCertificate(t)
	e := newEnv(t)
	t.Cleanup(e.stopMounts)
	e.geesefs = geesefs
	e.startAgent(func(c *Config) { c.TrustBundle = bundle })
	s := e.session()
	prefix := "test-buckets/" + uuid.NewString() + "/"
	if _, err := storagetest.Client().PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(store.bucket), Key: aws.String(prefix + "hello.txt"), Body: strings.NewReader("over https"),
	}); err != nil {
		t.Fatal(err)
	}

	untrusted := cloudBucketStart(e, store.bucketMount("/bucket", prefix))
	s.send(t, untrusted)
	exit := s.phase(t, untrusted.GetStart().GetContainerId(), exited).GetExit()
	// GeeseFS retries every failed request; the start ends at the first
	// certificate failure it prints, not when the mount's wait runs out.
	if exit.GetReason() != hostproto.ExitReason_EXIT_REASON_START_FAILED || !strings.Contains(exit.GetMessage(), "cannot verify its store's certificate") {
		t.Fatalf("start on an untrusted store: %v", exit)
	}
	testkit.Eventually(e.t, "the mount that never mounted is removed", func() bool {
		return len(e.mounters(true, untrusted.GetStart().GetContainerId())) == 0
	})

	if err := os.WriteFile(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: proxy.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	trusted := cloudBucketStart(e, store.bucketMount("/bucket", prefix))
	s.send(t, trusted)
	s.phase(t, trusted.GetStart().GetContainerId(), ready)
	if got := e.read(trusted.GetStart().GetContainerId(), "/bucket/hello.txt"); got != `"over https"` {
		t.Fatalf("read: %s", got)
	}
}

func TestVolumeMountsSurviveAnAgentUpgrade(t *testing.T) {
	t.Parallel()
	var before string
	e, s, store := volumeEnv(t, func(c *Config) {
		before = copyFile(t, c.GeeseFSPath, "")
		c.GeeseFSPath, c.TrustBundle = before, copyFile(t, HostTrustBundle(), "")
	})
	first, after := e.running, copyFile(t, e.geesefs, "")
	source := serveSource(t, "testdata/volumes")
	workspace, volume := uuid.NewString(), uuid.NewString()
	s.send(t, store.grant(workspace))
	old := e.startVolume(s, source, workspace, volume)
	e.write(old, "/volumes/data/before.txt", "before")
	first.stop()

	e.startAgent(func(c *Config) {
		c.GeeseFSPath, c.TrustBundle = after, copyFile(t, HostTrustBundle(), "\n")
	})
	s = e.session()
	s.adoptedReady(t, old)
	e.write(old, "/volumes/data/after.txt", "after")
	if got := e.read(old, "/volumes/data/before.txt"); got != `"before"` {
		t.Fatalf("the old workload reads %s", got)
	}
	current := e.startVolume(s, source, workspace, volume)
	if got := e.read(current, "/volumes/data/after.txt"); got != `"after"` {
		t.Fatalf("the new workload reads %s", got)
	}
	binds := func(id, path string) bool {
		return slices.ContainsFunc(e.mounter(id).Mounts, func(m containertypes.MountPoint) bool { return m.Source == path })
	}
	if !binds(old, before) || !binds(current, after) {
		t.Fatal("a mount does not run the GeeseFS of the agent that started it")
	}

	s.send(t, stopCommand(old, 1))
	s.phase(t, old, exited)
	testkit.Eventually(e.t, "the old mount stops with its workload", func() bool { return len(e.mounters(true, old)) == 0 })
	e.write(current, "/volumes/data/later.txt", "later")
	if got := e.read(current, "/volumes/data/before.txt"); got != `"before"` {
		t.Fatalf("the new workload reads %s after the old mount stopped", got)
	}
}

func (s testStore) bucketMount(path, prefix string) *hostproto.VolumeMount {
	return &hostproto.VolumeMount{
		MountPath: path, ReadOnly: true,
		Source: &hostproto.VolumeMount_CloudBucket{CloudBucket: &hostproto.CloudBucket{
			Bucket: s.bucket, Prefix: prefix, Region: s.region, Endpoint: s.endpoint, ForcePathStyle: true,
			AccessKeyId: s.accessKey, SecretAccessKey: s.secretKey,
		}},
	}
}

func cloudBucketStart(e *env, mounts ...*hostproto.VolumeMount) *hostproto.ServerMessage {
	start := e.startCommand("app:handle", 1)
	start.GetStart().Source = serveSource(e.t, "testdata/volumes")
	start.GetStart().Volumes = mounts
	reserveMounters(start, 1)
	return start
}

func (s *serverSession) settle(t *testing.T, container string) *hostproto.ContainerReport {
	t.Helper()
	return s.until(t, func(m *hostproto.HostMessage) bool {
		r := m.GetContainer()
		return r.GetContainerId() == container && (r.GetPhase() == ready || r.GetPhase() == exited)
	}).GetContainer()
}

func TestABucketPrefixStaysInsideItsMount(t *testing.T) {
	t.Parallel()
	e, s, store := volumeEnv(t)
	prefix := "test-buckets/" + uuid.NewString() + "/"
	if _, err := storagetest.Client().PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(store.bucket), Key: aws.String(prefix + "link"), Body: strings.NewReader(""),
		Metadata: map[string]string{"--symlink-target": "/"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, escape := range []struct{ inside, outside string }{
		{"a/", "a/../../"},
		{prefix + "inside/", prefix + "link/"},
	} {
		start := cloudBucketStart(e, store.bucketMount("/inside", escape.inside), store.bucketMount("/outside", escape.outside))
		s.send(t, start)
		r := s.settle(t, start.GetStart().GetContainerId())
		if r.GetPhase() != exited || r.GetExit().GetReason() != hostproto.ExitReason_EXIT_REASON_START_FAILED ||
			!strings.Contains(r.GetExit().GetMessage(), "beneath the mount") {
			t.Fatalf("a start with prefix %s: %v", escape.outside, r)
		}
	}
}

func TestAdoptKeepsLiveMountsAndRemovesOrphans(t *testing.T) {
	t.Parallel()
	e, s, store := volumeEnv(t)
	first := e.running
	source := serveSource(t, "testdata/volumes")
	workspace, volume := uuid.NewString(), uuid.NewString()
	s.send(t, store.grant(workspace))
	kept := e.startVolume(s, source, workspace, volume)
	e.write(kept, "/volumes/data/kept.txt", "kept")
	lost := e.startVolume(s, source, workspace, volume)
	bucket := cloudBucketStart(e, store.bucketMount("/models", "test-buckets/"+uuid.NewString()+"/"))
	gone := bucket.GetStart().GetContainerId()
	s.send(t, bucket)
	s.phase(t, gone, ready)
	keys := filepath.Join(e.stateDir, "storage", "buckets", mounterName(gone, 0))
	if _, err := os.Stat(keys); err != nil {
		t.Fatalf("the bucket's keys: %v", err)
	}
	first.stop()
	e.killGeeseFS(e.mounter(lost).ID)
	if _, err := e.docker.ContainerRemove(t.Context(), "lazycloud-"+gone, client.ContainerRemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(e.stateDir, "mounts", "stray")
	if err := os.Mkdir(stray, 0o700); err != nil {
		t.Fatal(err)
	}
	planted := e.plantSlice()

	e.geesefs = ""
	e.startAgent()
	s = e.session()
	s.adoptedReady(t, kept)
	e.write(kept, "/volumes/data/again.txt", "again")
	if got := e.read(kept, "/volumes/data/kept.txt"); got != `"kept"` {
		t.Fatalf("the adopted container reads %s", got)
	}
	if exit := s.adoptedExit(t, lost); !strings.Contains(exit.GetMessage(), "volume mount") {
		t.Fatalf("exit of a container whose mount died while the agent was away: %v", exit)
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Fatalf("%s was left: %v", stray, err)
	}
	testkit.Eventually(e.t, "the orphaned mount, its keys, binds and slice and the planted slice go", func() bool {
		for _, left := range []string{keys, e.sliceDir(gone), filepath.Join(e.stateDir, "binds", mounterName(gone, 0)), planted} {
			if _, err := os.Stat(left); !os.IsNotExist(err) {
				return false
			}
		}
		return len(e.mounters(true, gone)) == 0
	})
	testkit.Eventually(e.t, "the dead mount goes with its container", func() bool { return len(e.mounters(true, lost)) == 0 })
}

func (e *env) stopMounts() {
	ctx := context.Background()
	binds, _ := os.ReadDir(filepath.Join(e.stateDir, "binds"))
	for _, entry := range binds {
		if err := unbind(filepath.Join(e.stateDir, "binds", entry.Name())); err != nil {
			e.t.Errorf("remove binds: %v", err)
		}
	}
	list, err := e.docker.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "lazycloud.agent="+e.id)})
	if err != nil {
		e.t.Errorf("list containers: %v", err)
		return
	}
	var mounts []string
	for _, c := range list.Items {
		if c.Labels[labelKind] == kindMount {
			mounts = append(mounts, c.ID)
			continue
		}
		if _, err := e.docker.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) && !cerrdefs.IsConflict(err) {
			e.t.Errorf("remove test container: %v", err)
		}
	}
	timeout := 10
	for _, id := range mounts {
		if _, err := e.docker.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &timeout}); err != nil {
			e.t.Errorf("stop mount container: %v", err)
		}
	}
	v := newVolumes(&Agent{identity: identity{HostID: e.server.hostID}})
	defer v.close()
	sliced, err := v.hostSlices(ctx)
	if err != nil {
		e.t.Errorf("list slices: %v", err)
		return
	}
	if err := v.stopSlices(ctx, sliced...); err != nil {
		e.t.Errorf("stop slices: %v", err)
	}
}

func testVolumeCacheLib(t *testing.T) string {
	t.Helper()
	src, err := filepath.Abs("../../deploy/agent/volume-cache/volume_cache.c")
	if err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(t.TempDir(), "volume-cache.so")
	if out, err := exec.CommandContext(t.Context(), "cc", "-shared", "-fPIC", "-O2", "-o", lib, src, "-ldl").CombinedOutput(); err != nil {
		t.Fatalf("build the volume cache library: %v: %s", err, out)
	}
	return lib
}

func TestPlatformVolumesMountThroughTheSnapshotter(t *testing.T) {
	e, s, store := volumeEnv(t, func(c *Config) { c.VolumeCacheLib = testVolumeCacheLib(t) })
	source := serveSource(t, "testdata/volumes")
	workspace, volume := uuid.NewString(), uuid.NewString()
	s.send(t, store.grant(workspace))
	writer := e.startVolume(s, source, workspace, volume)
	inspect, err := e.docker.ContainerInspect(t.Context(), e.mounter(writer).ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	keys := 0
	for _, m := range inspect.Container.Mounts {
		if m.Destination != "/creds" {
			continue
		}
		entries, err := os.ReadDir(m.Source)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			body, err := os.ReadFile(filepath.Join(m.Source, entry.Name()))
			if err != nil || strings.Contains(string(body), store.accessKey) || strings.Contains(string(body), store.secretKey) {
				t.Fatalf("the mount container holds %s: %s (%v)", entry.Name(), body, err)
			}
		}
		keys++
	}
	if keys != 1 {
		t.Fatalf("the mount container has %d key directories", keys)
	}

	sum := result(t, e.completion(e.task(writer, `{"args": ["large", "/volumes/data/model.bin", "4"]}`)))
	if got := result(t, e.completion(e.task(writer, `{"args": ["symlink", "/volumes/data/link", "model.bin"]}`))); got != `"model.bin"` {
		t.Fatalf("symlink: %s", got)
	}
	reader := e.startVolume(s, source, workspace, volume)
	if got := result(t, e.completion(e.task(reader, `{"args": ["sum", "/volumes/data/model.bin"]}`))); got != sum {
		t.Fatalf("the other container reads %s, written %s", got, sum)
	}
	if got := result(t, e.completion(e.task(reader, `{"args": ["readlink", "/volumes/data/link"]}`))); got != `"model.bin"` {
		t.Fatalf("readlink: %s", got)
	}
	linked := filepath.Join(layersource.VolumeLinkDir, workspace, volume, "model.bin")
	var body []byte
	testkit.Eventually(t, linked+" is linked once read whole", func() bool {
		var err error
		body, err = os.ReadFile(linked)
		return err == nil
	})
	if got := sha256.Sum256(body); `"`+hex.EncodeToString(got[:])+`"` != sum {
		t.Fatal("the linked file differs from the volume's")
	}
	if got := result(t, e.completion(e.task(reader, `{"args": ["opened", "/volumes/data/model.bin"]}`))); got != "true" {
		t.Fatalf("a read of the linked file opens the mount's copy: %s", got)
	}

	rewritten := make([]byte, 3<<20)
	_, _ = rand.NewChaCha8([32]byte{9}).Read(rewritten)
	if _, err := storagetest.Client().PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(store.bucket), Key: aws.String("volumes/" + volume + "/model.bin"), Body: bytes.NewReader(rewritten),
	}); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(rewritten)
	sum = `"` + hex.EncodeToString(want[:]) + `"`
	testkit.Await(t, "the container reads the overwrite "+sum, func() (string, bool) {
		if names := e.list(reader, "/volumes/data"); !slices.Contains(names, "model.bin") {
			t.Fatalf("the volume lists %v", names)
		}
		got := result(t, e.completion(e.task(reader, `{"args": ["sum", "/volumes/data/model.bin"]}`)))
		return got, got == sum
	})
}

// A stopping mount has its flush window, longer than testkit's limit,
// before Docker kills it.
func (e *env) mountStops(container string) {
	e.t.Helper()
	defer func() {
		if e.t.Failed() {
			e.dumpMounts()
		}
	}()
	testkit.EventuallyWithin(e.t, 2*mounterFlushSeconds*time.Second, "the mount stops", func() bool {
		return len(e.mounters(true, container)) == 0
	})
}

func (e *env) dumpMounts() {
	if e.geesefs == "" {
		return
	}
	ctx := context.Background()
	list, err := e.docker.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.
		Add("label", "lazycloud.agent="+e.id).Add("label", labelKind+"="+kindMount)})
	if err != nil {
		e.t.Log(err)
		return
	}
	for _, c := range list.Items {
		e.t.Logf("mount container %s: %s", c.Names, c.Status)
		if top, err := e.docker.ContainerTop(ctx, c.ID, client.ContainerTopOptions{Arguments: []string{"-o", "pid,stat,wchan:32,args"}}); err == nil {
			for _, process := range top.Processes {
				e.t.Log(strings.Join(process, " "))
			}
		}
		logs, err := e.docker.ContainerLogs(ctx, c.ID, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "50"})
		if err != nil {
			continue
		}
		var out bytes.Buffer
		_, _ = stdcopy.StdCopy(&out, &out, logs)
		_ = logs.Close()
		e.t.Log(out.String())
	}
	_ = pprof.Lookup("goroutine").WriteTo(os.Stderr, 1)
}

func TestWritesJustBeforeAStopAreStored(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		mount func(store testStore, workspace, prefix string) *hostproto.VolumeMount
	}{
		{"platform volume", func(_ testStore, workspace, prefix string) *hostproto.VolumeMount {
			volume := strings.TrimSuffix(strings.TrimPrefix(prefix, "volumes/"), "/")
			return platformVolume(workspace, volume, "/volumes/data", false)
		}},
		{"cloud bucket", func(store testStore, _, prefix string) *hostproto.VolumeMount {
			m := store.bucketMount("/volumes/data", prefix)
			m.ReadOnly = false
			return m
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e, s, store := volumeEnv(t)
			target, err := url.Parse(store.endpoint)
			if err != nil {
				t.Fatal(err)
			}
			forward := httputil.NewSingleHostReverseProxy(target)
			distant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					time.Sleep(200 * time.Millisecond)
				}
				forward.ServeHTTP(w, r)
			}))
			t.Cleanup(distant.Close)
			store.endpoint = distant.URL
			workspace := uuid.NewString()
			s.send(t, store.grant(workspace))
			prefix := "volumes/" + uuid.NewString() + "/"
			start := cloudBucketStart(e, c.mount(store, workspace, prefix))
			id := start.GetStart().GetContainerId()
			s.send(t, start)
			s.phase(t, id, ready)
			const files = 200
			if got := result(t, e.completion(e.task(id, `{"args": ["many", "/volumes/data/shards", "200"]}`))); got != strconv.Itoa(files) {
				t.Fatalf("wrote %s files", got)
			}
			sum := result(t, e.completion(e.task(id, `{"args": ["large", "/volumes/data/model.bin", "64"]}`)))
			s.send(t, stopCommand(id, 1))
			s.phase(t, id, exited)
			e.mountStops(id)
			stored := 0
			pages := s3.NewListObjectsV2Paginator(storagetest.Client(), &s3.ListObjectsV2Input{
				Bucket: aws.String(store.bucket), Prefix: aws.String(prefix + "shards/f"),
			})
			for pages.HasMorePages() {
				page, err := pages.NextPage(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				stored += len(page.Contents)
			}
			if stored != files {
				t.Fatalf("%d of %d files written before the stop are in the bucket", stored, files)
			}
			object, err := storagetest.Client().GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(store.bucket), Key: aws.String(prefix + "model.bin")})
			if err != nil {
				t.Fatalf("the renamed file is not in the bucket: %v", err)
			}
			defer func() { _ = object.Body.Close() }()
			digest := sha256.New()
			if _, err := io.Copy(digest, object.Body); err != nil {
				t.Fatal(err)
			}
			if got := `"` + hex.EncodeToString(digest.Sum(nil)) + `"`; got != sum {
				t.Fatalf("the bucket holds %s, written %s", got, sum)
			}
		})
	}
}
