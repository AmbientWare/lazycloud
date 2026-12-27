package lazycloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const maxRecordBytes = 1 << 20

type preview struct {
	ID        uuid.UUID `json:"preview_id"`
	URL       string    `json:"url"`
	ExpiresAt float64   `json:"expires_at"`
}

func previewRecord(c platform, app string, kind api.PreviewKind, name string) (string, error) {
	home, err := stateHome()
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(strings.Join([]string{c.endpoint, c.workspace, app, string(kind), name}, "\n")))
	return filepath.Join(home, "serve-previews", hex.EncodeToString(digest[:])+".json"), nil
}

func (c platform) runningPreview(ctx context.Context, app string, kind api.PreviewKind, name string) (found preview, running bool, err error) {
	path, err := previewRecord(c, app, kind, name)
	if err != nil {
		return found, false, err
	}
	file, err := os.Open(path) //nolint:gosec // G304: the path is a digest in the user's own directory.
	if errors.Is(err, os.ErrNotExist) {
		return found, false, nil
	}
	if err != nil {
		return found, false, fmt.Errorf("read the preview record: %w", err)
	}
	data, err := readBounded(file, maxRecordBytes)
	_ = file.Close()
	if err != nil {
		return found, false, fmt.Errorf("read the preview record: %w", err)
	}
	running = json.Unmarshal(data, &found) == nil && found.ExpiresAt > float64(time.Now().Unix())
	if running {
		state, err := fetch[api.Preview](ctx, c, apiRequest{method: http.MethodGet, path: []string{"previews", found.ID.String()}})
		if err != nil && !hasCode(err, CodeNotFound) {
			return found, false, err
		}
		ended := state.State == api.PreviewStateStopped && state.ExpiresAt == nil
		running = err == nil && !ended
	}
	if running {
		return found, true, nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return found, false, fmt.Errorf("remove an ended preview's record: %w", err)
	}
	return found, false, nil
}

type preparedReleases struct {
	mu       sync.Mutex
	releases map[releaseKey]*preparedRelease
}

type releaseKey struct{ endpoint, workspace, reference string }

type preparedRelease struct {
	turn chan struct{}
	id   uuid.UUID
}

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

func (p *preparedReleases) release(ctx context.Context, c platform, reference string, again bool, prepare func() (uuid.UUID, error)) (uuid.UUID, error) {
	entry := p.entry(releaseKey{endpoint: c.endpoint, workspace: c.workspace, reference: reference})
	select {
	case entry.turn <- struct{}{}:
	case <-ctx.Done():
		return uuid.Nil(), cause(ctx)
	}
	defer func() { <-entry.turn }()
	if again || entry.id == uuid.Nil() {
		id, err := prepare()
		if err != nil {
			return uuid.Nil(), err
		}
		entry.id = id
	}
	return entry.id, nil
}

func (a *App) reference(selected string) (string, error) {
	if a.File == "" {
		return "", &ConfigurationError{Message: fmt.Sprintf(
			"app %s does not know its file: start the program with lazycloud.Main, or set App.File to the file that defines it", a.name)}
	}
	return a.File + ":" + a.name + "." + selected, nil
}

func (a *App) workingTree(ctx context.Context, c platform, selected string, again bool) (uuid.UUID, error) {
	reference, err := a.reference(selected)
	if err != nil {
		return uuid.Nil(), err
	}
	return a.prepared.release(ctx, c, reference, again, func() (uuid.UUID, error) {
		release, err := askCLI[struct {
			ID uuid.UUID `json:"release_id"`
		}](ctx, "prepare", reference)
		if err == nil && release.ID == uuid.Nil() {
			err = &CLIError{Command: "prepare " + reference, Message: "it gave no release id; update the CLI"}
		}
		return release.ID, err
	})
}

type containerWorkload struct {
	app       *App
	workload  workload
	image     *Image
	databases []DatabaseUse
	sync      bool
}

func (w containerWorkload) release(ctx context.Context, c platform, again bool) (uuid.UUID, error) {
	defined, err := define(w.app, w.workload)
	if err != nil {
		return uuid.Nil(), err
	}
	reference := w.app.name + ":" + string(defined.spec.Kind) + ":" + defined.name
	return w.app.prepared.release(ctx, c, reference, again, func() (uuid.UUID, error) { return w.prepare(ctx, c, defined.spec) })
}

func (w containerWorkload) prepare(ctx context.Context, c platform, spec api.WorkloadSpec) (uuid.UUID, error) {
	if err := ensureDatabases(ctx, w.databases); err != nil {
		return uuid.Nil(), err
	}
	image, err := w.machineImage(ctx, spec.Placement)
	if err != nil {
		return uuid.Nil(), err
	}
	built, err := image.build(ctx, c)
	if err != nil {
		return uuid.Nil(), err
	}
	spec.Image.ImageID = &built.ID
	if built.PythonVersion != nil {
		major, rest, _ := strings.Cut(*built.PythonVersion, ".")
		minor, _, _ := strings.Cut(rest, ".")
		spec.Image.PythonVersion = new(api.ImageSpecPythonVersion(major + "." + minor))
	}
	directory, err := os.Getwd()
	if err != nil {
		return uuid.Nil(), fmt.Errorf("find the working directory: %w", err)
	}
	var files []string
	if w.sync {
		if files, err = sourceFiles(directory); err != nil {
			return uuid.Nil(), err
		}
	}
	if spec.Source.Sha256, err = c.storeFiles(ctx, directory, files); err != nil {
		return uuid.Nil(), err
	}
	release, err := fetch[Release](ctx, c, apiRequest{method: http.MethodPost, path: []string{"apps", w.app.name, "releases"}, body: spec})
	return release.ID, err
}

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
