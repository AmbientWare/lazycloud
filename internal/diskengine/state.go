package diskengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

// maxSocketPath is sun_path's capacity less the terminating NUL.
const maxSocketPath = 107

type diskPaths struct {
	root string
	id   string
}

func (p diskPaths) dir() string       { return filepath.Join(p.root, p.id) }
func (p diskPaths) statePath() string { return filepath.Join(p.dir(), "state.json") }
func (p diskPaths) layerDir() string  { return filepath.Join(p.dir(), "layers") }
func (p diskPaths) runDir() string    { return filepath.Join(p.dir(), "run") }
func (p diskPaths) qmpSocket() string { return filepath.Join(p.runDir(), "qmp.sock") }
func (p diskPaths) nbdSocket() string { return filepath.Join(p.runDir(), "nbd.sock") }
func (p diskPaths) pidFile() string   { return filepath.Join(p.runDir(), "qsd.pid") }

// silencedFile says why the disk's daemon was killed for answering nothing.
func (p diskPaths) silencedFile() string { return filepath.Join(p.runDir(), "silenced") }

func (p diskPaths) baseIndex() string    { return filepath.Join(p.dir(), "base.index") }
func (p diskPaths) pendingIndex() string { return filepath.Join(p.dir(), "pending.index") }

func (p diskPaths) framesDir() string { return filepath.Join(p.dir(), "frames") }
func (p diskPaths) layerPath(l layer) string {
	return filepath.Join(p.layerDir(), l.file())
}

const (
	lockDir     = ".locks"
	nbdLockName = "nbd.lock"
)

func (p diskPaths) lockPath() string    { return filepath.Join(p.root, lockDir, p.id) }
func (p diskPaths) nbdLockPath() string { return filepath.Join(p.root, lockDir, nbdLockName) }

func (p diskPaths) checkSocketPaths() error {
	for _, path := range []string{p.qmpSocket(), p.nbdSocket()} {
		if len(path) > maxSocketPath {
			return fmt.Errorf("%w: socket path %s is %d bytes, over the %d a unix socket allows; use a shorter root",
				ErrInvalid, path, len(path), maxSocketPath)
		}
	}
	return nil
}

type layer struct {
	Seq int `json:"seq"`
}

func (l layer) file() string { return fmt.Sprintf("%06d.qcow2", l.Seq) }
func (l layer) node() string { return fmt.Sprintf("layer%d", l.Seq) }
func (l layer) fileNode() string {
	return fmt.Sprintf("file%d", l.Seq)
}

func baseNode(generation int64) string { return fmt.Sprintf("base%d", generation) }

type attachment struct {
	Mountpoint string `json:"mountpoint"`
	DaemonPID  int    `json:"daemon_pid"`
	Device     string `json:"device,omitempty"`
	Mounted    bool   `json:"mounted"`
	BasePath   string `json:"base_path,omitempty"`
	BaseMount  uint64 `json:"base_device,omitempty"`
}

type collectKey struct {
	Key   string `json:"key"`
	Bytes int64  `json:"bytes"`
}

type collection struct {
	Generation int64        `json:"generation"`
	Keys       []collectKey `json:"keys"`
	Orphans    []Generation `json:"orphans,omitempty"`
}

type pendingPublish struct {
	Generation  int64        `json:"generation"`
	IndexSHA256 string       `json:"index_sha256"`
	AddedBytes  int64        `json:"added_bytes"`
	Through     int          `json:"through"`
	Collect     []collectKey `json:"collect"`
}

func (p *pendingPublish) published() *Published {
	return &Published{Generation: p.Generation, IndexSHA256: p.IndexSHA256, AddedBytes: p.AddedBytes}
}

func (p *pendingPublish) generation() Generation {
	return Generation{Generation: p.Generation, IndexSHA256: p.IndexSHA256}
}

type diskState struct {
	DiskID         string          `json:"disk_id"`
	SizeBytes      int64           `json:"size_bytes"`
	Base           *Generation     `json:"base,omitempty"`
	Layers         []layer         `json:"layers"`
	NextSeq        int             `json:"next_seq"`
	Head           headContents    `json:"head_fresh"`
	Unformatted    bool            `json:"unformatted,omitempty"`
	GrowFilesystem bool            `json:"grow_filesystem,omitempty"`
	Stalled        bool            `json:"stalled,omitempty"`
	Pending        *pendingPublish `json:"pending_publish,omitempty"`
	Collect        *collection     `json:"collect,omitempty"`
	Attachment     *attachment     `json:"attachment,omitempty"`
	// Lost is what the disk's owner reads of why its last attachment stopped
	// working before it was released, which the disk's last writes may not
	// have survived.
	Lost string `json:"lost,omitempty"`
}

type headContents bool

const (
	headEmpty         headContents = true
	headMayHoldWrites headContents = false
)

func (s *diskState) head() layer { return s.Layers[len(s.Layers)-1] }

func (s *diskState) sealed() []layer { return s.Layers[:len(s.Layers)-1] }

func (s *diskState) newLayer() layer {
	s.NextSeq++
	return layer{Seq: s.NextSeq}
}

func (s *diskState) commitPending(p diskPaths) ([]layer, error) {
	pending := s.Pending
	if err := os.Rename(p.pendingIndex(), p.baseIndex()); err != nil {
		return nil, fmt.Errorf("keep the index of generation %d: %w", pending.Generation, err)
	}
	var held, kept []layer
	for _, l := range s.Layers {
		if l.Seq <= pending.Through {
			held = append(held, l)
		} else {
			kept = append(kept, l)
		}
	}
	s.Layers = kept
	base := pending.generation()
	s.Base = &base
	var keys []collectKey
	if s.Collect != nil {
		keys = s.Collect.Keys
	}
	s.Collect = &collection{Generation: pending.Generation, Keys: append(keys, pending.Collect...)}
	s.Pending = nil
	return held, nil
}

func loadState(p diskPaths) (*diskState, error) {
	data, err := os.ReadFile(p.statePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read disk state: %w", err)
	}
	var state diskState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parse %s: %w", p.statePath(), err)
	}
	if state.DiskID != p.id || len(state.Layers) == 0 {
		return nil, fmt.Errorf("%s does not describe disk %s", p.statePath(), p.id)
	}
	return &state, nil
}

func requireState(p diskPaths) (*diskState, error) {
	state, err := loadState(p)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, fmt.Errorf("%w: %w: disk %s under %s", ErrInvalid, ErrNoLocalState, p.id, p.root)
	}
	return state, nil
}

func saveState(p diskPaths, state *diskState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode disk state: %w", err)
	}
	return hostproto.WriteFile(p.statePath(), data, 0o600)
}

const lockPoll = 50 * time.Millisecond

type fileLock struct{ file *os.File }

// lockFile takes an exclusive flock on path, waiting until it is free or ctx
// ends. flock binds to the open file, so two goroutines of one process
// exclude each other as two processes do.
func lockFile(ctx context.Context, path string) (*fileLock, error) {
	for {
		lock, err := tryLockFile(path)
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for lock %s: %w", path, ctx.Err())
		case <-time.After(lockPoll):
		}
	}
}

func tryLockFile(path string) (*fileLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("lock %s: %w", path, err), file.Close())
	}
	return &fileLock{file: file}, nil
}

func (l *fileLock) release() { _ = l.file.Close() }

func (e *Engine) withDisk(ctx context.Context, diskID string, load func(diskPaths) (*diskState, error), fn func(diskPaths, *diskState) error) error {
	p, err := e.paths(diskID)
	if err != nil {
		return err
	}
	lock, err := lockFile(ctx, p.lockPath())
	if err != nil {
		return err
	}
	defer lock.release()
	state, err := load(p)
	if err != nil {
		return err
	}
	return fn(p, state)
}
