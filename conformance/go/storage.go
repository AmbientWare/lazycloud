package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud-go"
)

func orNull(value any, ok bool, err error) any {
	if check(err); !ok {
		return nil
	}
	return value
}

var _ = app.Function("queues", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	queue := lazycloud.Queue[any]{Name: "conformance/jobs one"}
	before := []any{orNull(queue.Pop(ctx)), orNull(queue.Peek(ctx)), must(queue.Empty(ctx)), must(queue.Len(ctx))}
	check(queue.Put(ctx, map[string]any{"kind": "train", "shape": []int{1, 2}}))
	check(queue.Put(ctx, []any{"deploy", 9007199254740993}))
	check(queue.Put(ctx, nil))
	held := []any{must(queue.Len(ctx)), must(queue.Empty(ctx)), orNull(queue.Peek(ctx))}
	taken := []any{orNull(queue.Pop(ctx)), orNull(queue.Pop(ctx)), orNull(queue.Pop(ctx))}
	check(queue.Put(ctx, nil))
	_, stored, err := queue.Pop(ctx)
	check(err)
	_, empty, err := queue.Pop(ctx)
	check(err)
	refused := []string{refusal(queue.Put(ctx, math.NaN())), refusal(queue.Put(ctx, map[string]any{"raw": []byte("raw")}))}
	check(queue.Put(ctx, "left over"))
	check(queue.Delete(ctx))
	return map[string]any{
		"before": before, "held": held, "taken": taken, "found": []bool{stored, empty}, "refused": refused, "deleted": must(queue.Len(ctx)),
	}, nil
}, standard)

var _ = app.Function("maps", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	values := lazycloud.Map[any]{Name: "conformance/cache"}
	check(values.Set(ctx, "a/b", map[string]any{"value": []int{1, 2}}))
	check(values.Set(ctx, "plain", "text"))
	check(values.SetTTL(ctx, "kept", 1, time.Hour))
	read := []any{
		orNull(values.Get(ctx, "a/b")), orNull(values.Get(ctx, "plain")), orNull(values.Get(ctx, "missing")),
		must(values.Has(ctx, "missing")),
	}
	held := []any{slices.Sorted(slices.Values(all(values.Keys(ctx)))), must(values.Len(ctx))}
	refused := refusal(values.Set(ctx, "raw", []any{[]byte("raw")}))
	check(values.DeleteKey(ctx, "a/b"))
	items := map[string]any{}
	for _, key := range all(values.Keys(ctx)) {
		items[key] = orNull(values.Get(ctx, key))
	}
	check(values.SetTTL(ctx, "brief", 1, time.Second))
	for polls := 0; must(values.Has(ctx, "brief")) && polls < 200; polls++ {
		<-time.After(50 * time.Millisecond)
	}
	expired := !must(values.Has(ctx, "brief"))
	check(values.Delete(ctx))
	return map[string]any{
		"read": read, "held": held, "items": items, "refused": refused, "expired": expired, "deleted": must(values.Len(ctx)),
	}, nil
}, standard)

func refusal(err error) string {
	if refused, ok := errors.AsType[*lazycloud.APIError](err); ok {
		return cmp.Or(string(refused.Code), strconv.Itoa(refused.StatusCode))
	}
	switch {
	case isA[*lazycloud.APIConnectionError](err):
		return "unanswered"
	case err != nil:
		return "refused"
	}
	return "accepted"
}

func names(ctx context.Context, volume lazycloud.Volume) []string {
	found := []string{}
	for _, file := range all(volume.Files().List(ctx, "")) {
		found = append(found, file.Path)
	}
	return found
}

var _ = app.Function("volumes", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	volume := lazycloud.Volume{Name: "conformance-files"}
	must(volume.Create(ctx))
	check(volume.Files().Write(ctx, "notes/a.txt", []byte("alpha")))
	check(volume.Files().Write(ctx, "notes/b.bin", []byte{0, 1}))
	var listed []any
	for _, file := range all(volume.Files().List(ctx, "notes")) {
		listed = append(listed, []any{file.Path, file.SizeBytes, file.IsDir})
	}
	must(volume.Files().Move(ctx, "notes/a.txt", "moved/a.txt"))
	_, err := volume.Files().Stat(ctx, "notes/a.txt")
	missing := refusal(err)
	var outside []string
	for _, path := range []string{"/etc/outside.txt", "../outside.txt", "a/../../outside.txt"} {
		outside = append(outside, refusal(volume.Files().Write(ctx, path, nil)))
	}
	_, removed := volume.Files().Delete(ctx, "../outside.txt")
	outside = append(outside, refusal(removed))
	var whole []string
	for _, path := range []string{"", ".", "./", "notes/..", "/", ".."} {
		_, kept := volume.Files().Delete(ctx, path)
		whole = append(whole, refusal(kept))
	}
	local := must(os.MkdirTemp("", ""))
	check(volume.Files().Download(ctx, "moved/a.txt", filepath.Join(local, "a.txt")))
	tree := filepath.Join(local, "tree")
	check(os.MkdirAll(filepath.Join(tree, "sub"), 0o755))
	check(os.WriteFile(filepath.Join(tree, "one.txt"), []byte("1"), 0o644))
	check(os.WriteFile(filepath.Join(tree, "sub", "two.txt"), []byte("2"), 0o644))
	check(os.Symlink("removed", filepath.Join(tree, "gone")))
	check(volume.Files().Upload(ctx, tree, "tree"))
	large, fetched := filepath.Join(local, "large.bin"), filepath.Join(local, "fetched.bin")
	file := must(os.Create(large))
	for n := range 65 {
		must(file.Write(bytes.Repeat([]byte{byte(n)}, 1<<20)))
	}
	check(file.Close())
	check(volume.Files().Upload(ctx, large, "large.bin"))
	check(volume.Files().Download(ctx, "large.bin", fetched))
	seen := map[string]any{
		"listed":  listed,
		"root":    names(ctx, volume),
		"large":   []any{must(os.Stat(fetched)).Size(), digest(large) == digest(fetched)},
		"read":    []any{string(must(volume.Files().Read(ctx, "moved/a.txt"))), numbers(must(volume.Files().Read(ctx, "notes/b.bin")))},
		"size":    must(volume.Files().Stat(ctx, "notes/b.bin")).SizeBytes,
		"missing": missing,
		"outside": outside,
		"whole":   whole,
		"copied":  string(must(os.ReadFile(filepath.Join(local, "a.txt")))),
		"removed": slices.Sorted(slices.Values(must(volume.Files().Delete(ctx, "tree")))),
	}
	return seen, volume.Delete(ctx)
}, standard)

func digest(path string) string {
	hash := sha256.New()
	must(io.Copy(hash, must(os.Open(path))))
	return string(hash.Sum(nil))
}

func numbers(data []byte) []int {
	var values []int
	for _, value := range data {
		values = append(values, int(value))
	}
	return values
}

func send(ctx context.Context, url string, body []byte) string {
	return exchange(ctx, http.MethodPut, url, body).Header.Get("ETag")
}

func exchange(ctx context.Context, method, url string, body []byte) *http.Response {
	response := must(http.DefaultClient.Do(must(http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body)))))
	if response.StatusCode != http.StatusOK {
		check(fmt.Errorf("%s answered %s", method, response.Status))
	}
	return response
}

func fetch(ctx context.Context, url string) []byte {
	return must(io.ReadAll(exchange(ctx, http.MethodGet, url, nil).Body))
}

var _ = app.Function("presigned", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	volume := lazycloud.Volume{Name: "conformance-links"}
	must(volume.Create(ctx))
	send(ctx, must(volume.PresignedURL(ctx, "put.txt", lazycloud.PresignOptions{Method: lazycloud.PresignPut})).URL, []byte("sent"))
	body := append(bytes.Repeat([]byte("p"), 5<<20), "tail"...)
	plan := must(volume.CreateMultipartUpload(ctx, "parts.bin", int64(len(body)), 5<<20))
	var parts []lazycloud.CompletedPart
	for _, part := range plan.Parts {
		content := body[part.Offset : part.Offset+part.SizeBytes]
		parts = append(parts, lazycloud.CompletedPart{Number: part.Number, ETag: send(ctx, part.URL, content)})
	}
	must(volume.CompleteMultipartUpload(ctx, "parts.bin", plan.UploadID, parts))
	dropped := must(volume.CreateMultipartUpload(ctx, "dropped.bin", 1, 0))
	check(volume.AbortMultipartUpload(ctx, "dropped.bin", dropped.UploadID))
	seen := map[string]any{
		"read":  string(must(volume.Files().Read(ctx, "put.txt"))),
		"parts": len(parts),
		"whole": bytes.Equal(fetch(ctx, must(volume.PresignedURL(ctx, "parts.bin", lazycloud.PresignOptions{})).URL), body),
		"files": names(ctx, volume),
	}
	return seen, volume.Delete(ctx)
}, standard)

var shared = lazycloud.Volume{Name: "conformance", MountPath: "/data"}

var _ = app.Function("mounted", func(ctx context.Context, in text) (map[string]string, error) {
	check(os.WriteFile("/data/inside.txt", []byte(in.Text), 0o644))
	return map[string]string{
		"mount": string(must(os.ReadFile("/data/inside.txt"))), "api": string(must(shared.Files().Read(ctx, "inside.txt"))),
	}, nil
}, lazycloud.FunctionOptions{
	Resources: small, KeepWarm: warm, Environment: lazycloud.Environment{Volumes: []lazycloud.VolumeMount{shared}},
})

var mountedBucket = lazycloud.CloudBucket{
	Name: "conformance-bucket", MountPath: "/bucket", AccessKey: "BUCKET_KEY", SecretKey: "BUCKET_SECRET",
	Endpoint: cmp.Or(os.Getenv("CONFORMANCE_BUCKET_ENDPOINT"), "https://bucket.example"),
	Region:   cmp.Or(os.Getenv("CONFORMANCE_BUCKET_REGION"), "us-east-1"),
	Bucket:   cmp.Or(os.Getenv("CONFORMANCE_BUCKET"), "conformance"), Prefix: "conformance/", ForcePathStyle: true,
}

var _ = app.Function("bucket", func(_ context.Context, in text) (string, error) {
	check(os.WriteFile("/bucket/inside.txt", []byte(in.Text), 0o644))
	return string(must(os.ReadFile("/bucket/inside.txt"))), nil
}, lazycloud.FunctionOptions{
	Resources: small, KeepWarm: warm,
	Environment: lazycloud.Environment{
		Secrets: []string{"BUCKET_KEY", "BUCKET_SECRET"}, Volumes: []lazycloud.VolumeMount{mountedBucket},
	},
})

var _ = app.Function("artifacts", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	folder := filepath.Join(must(os.MkdirTemp("", "")), "plots")
	check(os.Mkdir(folder, 0o755))
	path := filepath.Join(folder, "report.txt")
	check(os.WriteFile(path, []byte("quarterly"), 0o644))
	artifact := must(lazycloud.Artifact{Path: path}.Save(ctx))
	saved := must(artifact.Info(ctx))
	zipped := must(must(lazycloud.Artifact{Path: folder}.Save(ctx)).Info(ctx))
	seen := map[string]any{
		"saved":  []any{saved.Filename, *saved.TaskID == lazycloud.CurrentTaskID(ctx)},
		"size":   saved.SizeBytes,
		"public": string(fetch(ctx, must(artifact.PublicURL(ctx, time.Minute)).URL)),
		"folder": zipped.Filename,
		"exists": must(artifact.Exists(ctx)),
	}
	types := map[string]string{}
	for _, name := range []string{"notes.md", "table.csv", "all.tar", "all.gz", "data.parquet", "clip.mkv", "PAGE.HTML", "blob"} {
		stored := must(lazycloud.Artifact{Reader: strings.NewReader("x"), Name: name}.Save(ctx))
		types[name] = must(stored.Info(ctx)).ContentType
	}
	seen["types"] = types
	check(artifact.Delete(ctx))
	seen["deleted"] = !must(artifact.Exists(ctx))
	seen["gone"] = isA[*lazycloud.ArtifactNotFoundError](artifact.Delete(ctx))
	return seen, nil
}, standard)

var _ = app.Function("secrets", func(ctx context.Context, _ lazycloud.None) (map[string]bool, error) {
	value := os.Getenv("CONFORMANCE_SECRET")
	fmt.Println("the secret is " + value)
	return map[string]bool{"same": must(lazycloud.Secret{Name: "CONFORMANCE_SECRET"}.Get(ctx)) == value}, nil
}, lazycloud.FunctionOptions{
	Resources: small, KeepWarm: warm, Environment: lazycloud.Environment{Secrets: []string{"CONFORMANCE_SECRET"}},
})

var _ = app.Function("pods", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	created := must(worker.Create(ctx, lazycloud.PodRun{KeepWarm: new(10 * time.Minute)}))
	ran := must(worker.Create(ctx, lazycloud.PodRun{Command: []string{"sh", "-c", "echo ran; exit 3"}}))
	var output bytes.Buffer
	ended := must(lazycloud.Container{ID: ran.ID}.Attach(lazycloud.WithRemoteOutput(ctx, &output), lazycloud.AttachOptions{}))
	return map[string]any{
		"terminated": created.Stop(ctx) == nil,
		"ran":        []any{output.String(), ended.ExitCode},
	}, nil
}, standard)

var _ = app.Function("sandboxes", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	box := must(scratch.Create(ctx, lazycloud.SandboxRun{}))
	defer func() { check(box.Stop(ctx)) }()
	ran := must(box.Run(ctx, lazycloud.SandboxCommand{
		Command: []string{"sh", "-c", "echo out; echo err >&2; exit 3"}, Env: map[string]string{"A": "b"},
	}))
	sleeper := must(box.Start(ctx, lazycloud.SandboxCommand{Command: []string{"sleep", "infinity"}}))
	listed := slices.ContainsFunc(must(box.Processes(ctx)),
		func(process *lazycloud.SandboxProcess) bool { return process.PID == sleeper.PID })
	check(sleeper.Kill(ctx))
	local := filepath.Join(must(os.MkdirTemp("", "")), "notes.txt")
	check(os.WriteFile(local, []byte("alpha beta\nbeta\n"), 0o644))
	check(box.Files.CreateDir(ctx, "data/nested", 0))
	check(box.Files.Upload(ctx, local, "data/notes.txt"))
	found := must(box.Files.Find(ctx, "data", "beta"))
	must(box.Files.Replace(ctx, "data", "beta", "gamma"))
	check(box.Files.Download(ctx, "data/notes.txt", local))
	var entries [][]any
	for _, file := range must(box.Files.List(ctx, "data")) {
		entries = append(entries, []any{file.Name, file.IsDir})
	}
	size := must(box.Files.Stat(ctx, "data/notes.txt")).SizeBytes
	check(box.Files.Delete(ctx, "data/notes.txt"))
	_, missing := box.Files.Read(ctx, "data/notes.txt")
	check(box.Files.DeleteDir(ctx, "data"))
	left := slices.ContainsFunc(must(box.Files.List(ctx, ".")), func(file lazycloud.FileInfo) bool { return file.Name == "data" })
	url := must(box.ExposePort(ctx, 8000))
	connected := must(lazycloud.ConnectSandbox(ctx, box.ID, 0))
	return map[string]any{
		"ran":       []any{ran.Stdout, ran.Stderr, ran.ExitCode},
		"killed":    []any{listed, must(sleeper.Wait(ctx)).ExitCode},
		"entries":   entries,
		"size":      size,
		"found":     []int{len(found.Matches)},
		"replaced":  string(must(os.ReadFile(local))),
		"deleted":   !left,
		"missing":   refusal(missing),
		"urls":      must(box.URLs(ctx))[8000] == url,
		"connected": must(connected.Run(ctx, lazycloud.SandboxCommand{Command: []string{"echo", "again"}})).Stdout,
	}, nil
}, standard)
