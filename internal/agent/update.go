package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
)

const (
	// AgentExecutable is the agent's name inside a release.
	AgentExecutable = "lazycloud-agent"
	// ReleasesDir in the agent root holds one directory per release.
	ReleasesDir = "releases"
	// CurrentLink and PreviousLink in the agent root point into ReleasesDir
	// at the release the service runs and the one it rolls back to.
	CurrentLink  = "current"
	PreviousLink = "previous"
	// TrialFile in the state directory names a release on trial; the wrapper
	// appends a line per start.
	TrialFile = "update-trial"
	// RejectedFile in the state directory names the release the wrapper
	// rolled back from.
	RejectedFile = "update-rejected"

	maxReleaseBytes   = 2 << 30
	maxReleaseEntries = 50_000
	smokeTimeout      = 30 * time.Second
	trialTimeout      = 5 * time.Minute
	installAttempts   = 3
	installBackoff    = 2 * time.Second
	quietWait         = 90 * time.Second
	quietPoll         = time.Second
)

// ErrUpdateInstalled ends Run after a new release is installed; the service
// restarts into it.
var ErrUpdateInstalled = errors.New("agent update installed")

// ExitRestart is the agent process's exit status after ErrUpdateInstalled.
const ExitRestart = 75

var errTrialExpired = errors.New("the release on trial opened no session")

var releaseVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

func updatable(root, executable string) bool {
	if root == "" || executable == "" {
		return false
	}
	releases, err := filepath.EvalSymlinks(filepath.Join(root, ReleasesDir))
	if err != nil {
		return false
	}
	exe, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(releases, exe)
	return err == nil && filepath.IsLocal(rel) && filepath.Dir(rel) != "." && filepath.Dir(filepath.Dir(rel)) == "."
}

func readMarker(stateDir, name string) string {
	data, err := os.ReadFile(filepath.Join(stateDir, name)) //nolint:gosec // Callers pass constant names in the operator's state directory.
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(data), "\n")
	return strings.TrimSpace(line)
}

func (a *Agent) update(offer *hostproto.UpdateAgent) {
	version := offer.GetVersion()
	if !a.updatable {
		a.log.Info("ignoring an update; this agent does not run under its service", "version", version)
		return
	}
	if version == a.cfg.Version || version == readMarker(a.cfg.StateDir, RejectedFile) {
		return
	}
	a.mu.Lock()
	busy := a.updating
	a.updating = true
	a.mu.Unlock()
	if busy {
		return
	}
	a.goOwned(func(ctx context.Context) {
		err := a.installWithRetry(ctx, offer)
		if err == nil {
			a.awaitQuiet(ctx)
		}
		a.mu.Lock()
		a.updating = false
		a.mu.Unlock()
		if err != nil {
			a.log.Error("agent update failed", "version", version, "error", err)
			return
		}
		a.log.Info("agent update installed; restarting", "from", a.cfg.Version, "to", version)
		a.restart(ErrUpdateInstalled)
	})
}

func (a *Agent) installWithRetry(ctx context.Context, offer *hostproto.UpdateAgent) error {
	return imagefs.Retry(ctx, installAttempts, installBackoff, func(error) bool { return false }, func() error {
		err := installRelease(ctx, a.http, a.cfg.AgentRoot, a.cfg.StateDir, offer)
		if err != nil {
			a.log.Warn("agent update attempt failed", "version", offer.GetVersion(), "error", err)
		}
		return err
	})
}

func (a *Agent) awaitQuiet(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, quietWait)
	defer cancel()
	for slices.ContainsFunc(a.trackedContainers(), (*container).startingOrBuilding) && hostproto.Sleep(ctx, quietPoll) {
	}
	a.data.closeWhenIdle(ctx)
}

func installRelease(ctx context.Context, httpClient *http.Client, root, stateDir string, offer *hostproto.UpdateAgent) error {
	version := offer.GetVersion()
	if !releaseVersion.MatchString(version) {
		return fmt.Errorf("release version %q is not a version name", version)
	}
	if !hostproto.IsSHA256(offer.GetSha256()) {
		return fmt.Errorf("release digest %q is not a lowercase SHA-256", offer.GetSha256())
	}
	releases := filepath.Join(root, ReleasesDir)
	archive, err := downloadFile(ctx, httpClient, offer.GetUrl(), offer.GetSha256(), maxReleaseBytes, releases, ".download-")
	if err != nil {
		return fmt.Errorf("download release: %w", err)
	}
	defer func() { _ = os.Remove(archive) }()
	staging, err := os.MkdirTemp(releases, ".release-")
	if err != nil {
		return fmt.Errorf("create release directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(staging) }()
	if err := extractRelease(archive, staging); err != nil {
		return err
	}
	if err := smokeRun(ctx, filepath.Join(staging, AgentExecutable), version); err != nil {
		return err
	}
	target := filepath.Join(releases, version)
	if err := removeTree(target); err != nil {
		return err
	}
	if err := os.Rename(staging, target); err != nil {
		return fmt.Errorf("install release: %w", err)
	}
	current, err := os.Readlink(filepath.Join(root, CurrentLink))
	if err != nil {
		return fmt.Errorf("read current release: %w", err)
	}
	if err := replaceLink(filepath.Join(root, PreviousLink), current); err != nil {
		return err
	}
	if err := hostproto.WriteFile(filepath.Join(stateDir, TrialFile), []byte(version+"\n"), 0o600); err != nil {
		return fmt.Errorf("write update trial: %w", err)
	}
	return replaceLink(filepath.Join(root, CurrentLink), filepath.Join(ReleasesDir, version))
}

func extractRelease(archive, dir string) error {
	f, err := os.Open(archive) //nolint:gosec // The temporary file downloadFile created in the releases directory.
	if err != nil {
		return fmt.Errorf("open release archive: %w", err)
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("read release archive: %w", err)
	}
	reader := tar.NewReader(gz)
	var total int64
	for entries := 0; ; entries++ {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read release archive: %w", err)
		}
		if entries >= maxReleaseEntries {
			return fmt.Errorf("release archive has more than %d entries", maxReleaseEntries)
		}
		name := filepath.Clean(strings.TrimPrefix(header.Name, "./"))
		if name == "." {
			continue
		}
		if !filepath.IsLocal(name) {
			return fmt.Errorf("release archive entry %q leaves the release directory", header.Name)
		}
		path := filepath.Join(dir, name)
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(path, 0o755); err != nil {
				return fmt.Errorf("unpack release: %w", err)
			}
		case tar.TypeReg:
			total += header.Size
			if total > maxReleaseBytes {
				return fmt.Errorf("release archive unpacks to more than %d bytes", maxReleaseBytes)
			}
			if err := writeReleaseFile(path, reader, header.Size, header.FileInfo().Mode().Perm()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("release archive entry %q is not a file or directory", header.Name)
		}
	}
	return nil
}

func writeReleaseFile(path string, r io.Reader, size int64, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("unpack release: %w", err)
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode&0o755) //nolint:gosec // extractRelease checks filepath.IsLocal and unpacks only files and directories into a fresh directory, so no link leads out.
	if err != nil {
		return fmt.Errorf("unpack release: %w", err)
	}
	if _, err := io.CopyN(out, r, size); err != nil {
		_ = out.Close()
		return fmt.Errorf("unpack release: %w", err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("unpack release: %w", err)
	}
	return nil
}

func smokeRun(ctx context.Context, executable, version string) error {
	ctx, cancel := context.WithTimeout(ctx, smokeTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, executable, "--version").Output()
	if err != nil {
		return fmt.Errorf("run new agent --version: %w", err)
	}
	if got := string(bytes.TrimSpace(out)); got != version {
		return fmt.Errorf("new agent reports version %q, expected %q", got, version)
	}
	return nil
}

func replaceLink(link, target string) error {
	tmp := link + ".new"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return fmt.Errorf("link %s: %w", link, err)
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("link %s: %w", link, err)
	}
	return nil
}

func removeTree(path string) error {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	doomed := filepath.Join(filepath.Dir(path), fmt.Sprintf(".removing-%s-%d", filepath.Base(path), time.Now().UnixNano()))
	if err := os.Rename(path, doomed); err != nil {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	if err := os.RemoveAll(doomed); err != nil {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

func (a *Agent) watchTrial(ctx context.Context) {
	timer := time.NewTimer(trialTimeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-a.committed:
	case <-timer.C:
		a.log.Error("the release on trial opened no session; exiting so the service can roll back", "version", a.cfg.Version)
		a.restart(errTrialExpired)
	}
}

// DefaultCommitAfter is Config.CommitAfter in production.
const DefaultCommitAfter = 10 * time.Second

func (a *Agent) commitAfterSession(ctx context.Context) {
	if !hostproto.Sleep(ctx, a.cfg.CommitAfter) {
		return
	}
	a.mu.Lock()
	if a.trial == "" || a.updating {
		a.mu.Unlock()
		return
	}
	a.trial = ""
	a.updating = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.updating = false
		a.mu.Unlock()
	}()
	if err := os.Remove(filepath.Join(a.cfg.StateDir, TrialFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		a.log.Error("committing the agent update failed", "error", err)
		return
	}
	close(a.committed)
	a.log.Info("agent update committed", "version", a.cfg.Version)
	if err := a.pruneReleases(ctx); err != nil {
		a.log.Warn("pruning old agent releases failed", "error", err)
	}
}

func (a *Agent) pruneReleases(ctx context.Context) error {
	root := a.cfg.AgentRoot
	releases := filepath.Join(root, ReleasesDir)
	keep := []string{}
	for _, link := range []string{CurrentLink, PreviousLink} {
		if target, err := filepath.EvalSymlinks(filepath.Join(root, link)); err == nil {
			keep = append(keep, target)
		}
	}
	list, err := a.hostContainers(ctx, true)
	if err != nil {
		return err
	}
	var mounted []string
	for _, summary := range list {
		for _, m := range summary.Mounts {
			mounted = append(mounted, m.Source)
		}
	}
	resolved, err := filepath.EvalSymlinks(releases)
	if err != nil {
		return fmt.Errorf("resolve releases: %w", err)
	}
	entries, err := os.ReadDir(resolved)
	if err != nil {
		return fmt.Errorf("list releases: %w", err)
	}
	for _, entry := range entries {
		path := filepath.Join(resolved, entry.Name())
		inUse := slices.Contains(keep, path) || slices.ContainsFunc(mounted, func(source string) bool {
			return source == path || strings.HasPrefix(source, path+string(filepath.Separator))
		})
		if inUse {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("remove release %s: %w", entry.Name(), err)
		}
	}
	return nil
}
