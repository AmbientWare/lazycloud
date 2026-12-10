package hostproto

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// PlaceFile writes r to a temporary file beside path, syncs it, places it
// at path with place and syncs the directory. os.Rename replaces path;
// os.Link keeps a file already there and fails with fs.ErrExist.
func PlaceFile(path string, r io.Reader, mode os.FileMode, place func(tmp, path string) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".lazycloud-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	err = tmp.Chmod(mode)
	if err == nil {
		_, err = io.Copy(tmp, r)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := place(tmp.Name(), path); err != nil {
		return fmt.Errorf("place %s: %w", path, err)
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open %s: %w", filepath.Dir(path), err)
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return fmt.Errorf("sync %s: %w", filepath.Dir(path), err)
	}
	return nil
}

// AnyUserSocketMode lets every user in a container connect to a socket.
const AnyUserSocketMode os.FileMode = 0o666

// WriteFile replaces path with data as PlaceFile does.
func WriteFile(path string, data []byte, mode os.FileMode) error {
	return PlaceFile(path, bytes.NewReader(data), mode, os.Rename)
}

// FileMode is the permission, setuid, setgid and sticky bits of the POSIX
// mode posix.
func FileMode(posix uint32) fs.FileMode {
	m := fs.FileMode(posix & 0o777)
	if posix&0o4000 != 0 {
		m |= fs.ModeSetuid
	}
	if posix&0o2000 != 0 {
		m |= fs.ModeSetgid
	}
	if posix&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	return m
}

// PosixMode is FileMode's inverse: the POSIX permission, setuid, setgid and
// sticky bits of m.
func PosixMode(m fs.FileMode) uint32 {
	posix := uint32(m.Perm())
	if m&fs.ModeSetuid != 0 {
		posix |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		posix |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		posix |= 0o1000
	}
	return posix
}
