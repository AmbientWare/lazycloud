package lazycloud

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const (
	cliName        = "lazycloud"
	cliOutputBytes = 64 << 10
	cliStopWait    = 10 * time.Second
	maxRecordBytes = 1 << 20
)

// preview is a running `lazycloud serve`, from the record it keeps.
type preview struct {
	ID        uuid.UUID `json:"preview_id"`
	URL       string    `json:"url"`
	ExpiresAt float64   `json:"expires_at"`
}

// previewRecord is where `lazycloud serve` records a preview: the digest of
// its key as Python writes JSON.
func previewRecord(c platform, app string, kind api.PreviewKind, name string) (string, error) {
	home, err := stateHome()
	if err != nil {
		return "", err
	}
	key := fmt.Sprintf(`{"app": %s, "endpoint": %s, "kind": %s, "name": %s, "workspace": %s}`,
		strconv.QuoteToASCII(app), strconv.QuoteToASCII(c.endpoint), strconv.QuoteToASCII(string(kind)),
		strconv.QuoteToASCII(name), strconv.QuoteToASCII(c.workspace))
	digest := sha256.Sum256([]byte(key))
	return filepath.Join(home, "serve-previews", hex.EncodeToString(digest[:])+".json"), nil
}

// runningPreview finds a preview this machine serves, or nil. The record of
// one that ended is removed.
func (c platform) runningPreview(ctx context.Context, app string, kind api.PreviewKind, name string) (*preview, error) {
	path, err := previewRecord(c, app, kind, name)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(path) //nolint:gosec // G304: the path is a digest in the user's own directory.
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil //nolint:nilnil // No record is no preview.
	}
	if err != nil {
		return nil, fmt.Errorf("read the preview record: %w", err)
	}
	data, err := readBounded(file, maxRecordBytes)
	_ = file.Close()
	if err != nil {
		return nil, fmt.Errorf("read the preview record: %w", err)
	}
	var recorded preview
	running := json.Unmarshal(data, &recorded) == nil && recorded.ExpiresAt > float64(time.Now().Unix())
	if running {
		state, err := fetch[api.Preview](ctx, c, apiRequest{method: http.MethodGet, path: []string{"previews", recorded.ID.String()}})
		if err != nil && !hasCode(err, CodeNotFound) {
			return nil, err
		}
		running = err == nil && state.State != api.PreviewStateStopped
	}
	if running {
		return &recorded, nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove an ended preview's record: %w", err)
	}
	return nil, nil //nolint:nilnil // The preview ended.
}

// preparedReleases keeps the release each reference was prepared as, so that
// a process prepares what it runs once.
type preparedReleases struct {
	mu       sync.Mutex
	releases map[releaseKey]*preparedRelease
}

type releaseKey struct{ endpoint, workspace, reference string }

type preparedRelease struct {
	// turn holds one value while somebody prepares.
	turn chan struct{}
	id   uuid.UUID
}

//nolint:gochecknoglobals // A process prepares its own program once, whichever App value or call asks.
var prepared preparedReleases

func (p *preparedReleases) entry(key releaseKey) *preparedRelease {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.releases == nil {
		p.releases = map[releaseKey]*preparedRelease{}
	}
	if p.releases[key] == nil {
		p.releases[key] = &preparedRelease{turn: make(chan struct{}, 1)}
	}
	return p.releases[key]
}

// release returns the reference's release, preparing it the first time.
func (p *preparedReleases) release(ctx context.Context, c platform, reference string, prepare func() (uuid.UUID, error)) (uuid.UUID, error) {
	entry := p.entry(releaseKey{endpoint: c.endpoint, workspace: c.workspace, reference: reference})
	select {
	case entry.turn <- struct{}{}:
	case <-ctx.Done():
		return uuid.Nil, cause(ctx)
	}
	defer func() { <-entry.turn }()
	if entry.id == uuid.Nil {
		id, err := prepare()
		if err != nil {
			return uuid.Nil, err
		}
		entry.id = id
	}
	return entry.id, nil
}

// workingTree is the release of what the app's package holds now.
func (a *App) workingTree(ctx context.Context, c platform, name string) (uuid.UUID, error) {
	if a.Package == "" {
		return uuid.Nil, &ConfigurationError{Message: fmt.Sprintf(
			"app %s does not know its package: start the program with lazycloud.Main, or set App.Package to the main package that defines it", a.name)}
	}
	reference := a.Package + ":" + name
	return prepared.release(ctx, c, reference, func() (uuid.UUID, error) { return prepareWithCLI(ctx, c, reference) })
}

func prepareWithCLI(ctx context.Context, c platform, reference string) (uuid.UUID, error) {
	command := exec.CommandContext(ctx, cliName, "prepare", reference, "--json") //nolint:gosec // G204: the reference is one argument, read by no shell.
	command.Env = append(os.Environ(), "LAZYCLOUD_WORKSPACE="+c.workspace)
	command.Cancel = func() error { return command.Process.Signal(os.Interrupt) }
	command.WaitDelay = cliStopWait
	answer, problems := &tail{}, &tail{}
	command.Stdout, command.Stderr = answer, io.MultiWriter(remoteOutput(ctx), problems)
	err := command.Run()
	if errors.Is(err, exec.ErrNotFound) {
		return uuid.Nil, &ConfigurationError{Message: "the lazycloud CLI is not installed, and Remote needs it to run this machine's code: " +
			"install it with `uv tool install lazycloud-client`, or call deployed functions through Lookup"}
	}
	if ctx.Err() != nil {
		return uuid.Nil, cause(ctx)
	}
	if err != nil {
		detail := strings.TrimSpace(problems.String())
		return uuid.Nil, &FunctionOperationError{Message: "lazycloud prepare " + reference + " failed: " + cmp.Or(detail, "it said nothing"), Err: err}
	}
	var release struct {
		ID uuid.UUID `json:"release_id"`
	}
	if err := json.Unmarshal(answer.data, &release); err != nil || release.ID == uuid.Nil {
		return uuid.Nil, &FunctionOperationError{Message: "lazycloud prepare " + reference + " gave no release id; update the CLI", Err: err}
	}
	return release.ID, nil
}

// tail keeps the end of what is written to it.
type tail struct{ data []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.data = append(t.data, p...)
	if over := len(t.data) - cliOutputBytes; over > 0 {
		t.data = bytes.Clone(t.data[over:])
	}
	return len(p), nil
}

func (t *tail) String() string { return string(t.data) }

// containerWorkload is a pod or sandbox a container starts, prepared without
// the CLI, which containers do not have.
type containerWorkload struct {
	app, name string
	spec      func() (api.WorkloadSpec, error)
	image     *Image
	databases []DatabaseUse
	// sync stores the files of this container's working directory for it.
	sync bool
}

func (w containerWorkload) release(ctx context.Context, c platform) (uuid.UUID, error) {
	spec, err := w.spec()
	if err != nil {
		return uuid.Nil, err
	}
	reference := w.app + ":" + string(spec.Kind) + ":" + w.name
	return prepared.release(ctx, c, reference, func() (uuid.UUID, error) { return w.prepare(ctx, c, spec) })
}

func (w containerWorkload) prepare(ctx context.Context, c platform, spec api.WorkloadSpec) (uuid.UUID, error) {
	if err := ensureDatabases(ctx, w.databases); err != nil {
		return uuid.Nil, err
	}
	image, err := w.machineImage(ctx, spec.Placement)
	if err != nil {
		return uuid.Nil, err
	}
	built, err := image.build(ctx, c)
	if err != nil {
		return uuid.Nil, err
	}
	spec.Image.ImageId = &built.Id
	if built.PythonVersion != nil {
		major, rest, _ := strings.Cut(*built.PythonVersion, ".")
		minor, _, _ := strings.Cut(rest, ".")
		spec.Image.PythonVersion = new(api.ImageSpecPythonVersion(major + "." + minor))
	}
	directory, err := os.Getwd()
	if err != nil {
		return uuid.Nil, fmt.Errorf("find the working directory: %w", err)
	}
	var files []string
	if w.sync {
		// .lazycloud holds the program this container runs, not a file of the
		// user's.
		files, err = filesUnder(directory, func(name string) bool { return name == ".lazycloud" }, func(string) bool { return true })
		if err != nil {
			return uuid.Nil, err
		}
	}
	if spec.Source.Sha256, err = c.storeFiles(ctx, directory, files); err != nil {
		return uuid.Nil, err
	}
	release, err := fetch[api.Release](ctx, c, apiRequest{method: http.MethodPost, path: []string{"apps", w.app, "releases"}, body: spec})
	return release.Id, err
}

// machineImage is the workload's image, for the architecture of the machine it
// is placed on when it names none.
func (w containerWorkload) machineImage(ctx context.Context, placement *api.Placement) (*Image, error) {
	image := w.image
	if image == nil {
		image = &Image{}
	}
	if placement == nil || placement.Machine == nil || image.Architecture != "" || image.ID != "" {
		return image, nil
	}
	for machine, err := range list(ctx, apiRequest{method: http.MethodGet, path: []string{"machines"}},
		func(page api.MachinePage) ([]api.Machine, *string) { return page.Machines, page.NextCursor }) {
		if err != nil {
			return nil, err
		}
		if machine.Name == *placement.Machine && machine.Architecture != nil {
			placed := *image
			placed.Architecture = Architecture(*machine.Architecture)
			return &placed, nil
		}
	}
	return image, nil
}
