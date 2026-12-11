package supervisor

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func mountSet(mounts []hostproto.Mount) map[string]bool {
	set := make(map[string]bool, len(mounts))
	for _, m := range mounts {
		if m.Path != "/" {
			set[m.Path] = true
		}
	}
	return set
}

func (c *control) archiveFilesystem(w http.ResponseWriter, _ *http.Request) error {
	mounts, err := hostproto.ReadMounts()
	if err != nil {
		return err
	}
	skip := mountSet(mounts)
	// gVisor mounts a tmpfs at /tmp when the image's is empty; what the
	// workload wrote there is its own, as under runc. So is the workspace,
	// which the host mounts for a container started with a source.
	delete(skip, "/tmp")
	delete(skip, workspaceDir)
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(http.StatusOK)
	if err := writeArchive(w, "/", skip); err != nil {
		c.log.Error("filesystem archive failed", "error", err)
		panic(http.ErrAbortHandler)
	}
	return nil
}

func writeArchive(w io.Writer, root string, skip map[string]bool) error {
	archive := tar.NewWriter(w)
	hardlinks := make(map[[2]uint64]string)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) || errors.Is(walkErr, fs.ErrPermission) {
				return nil
			}
			return walkErr
		}
		if path == root {
			return nil
		}
		if skip[path] {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("stat %s: %w", path, err)
		}
		if info.Mode()&os.ModeSocket != 0 {
			return nil
		}
		return archiveEntry(archive, root, path, info, hardlinks)
	})
	if err != nil {
		return fmt.Errorf("walk %s: %w", root, err)
	}
	if err := archive.Close(); err != nil {
		return fmt.Errorf("finish archive: %w", err)
	}
	return nil
}

func archiveEntry(archive *tar.Writer, root, path string, info fs.FileInfo, hardlinks map[[2]uint64]string) error {
	link := ""
	if info.Mode()&os.ModeSymlink != 0 {
		var err error
		if link, err = os.Readlink(path); err != nil {
			return fmt.Errorf("read link %s: %w", path, err)
		}
	}
	header, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return fmt.Errorf("archive header for %s: %w", path, err)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return fmt.Errorf("archive path for %s: %w", path, err)
	}
	header.Name = filepath.ToSlash(rel)
	if info.IsDir() {
		header.Name += "/"
	}
	header.Uname, header.Gname = "", ""
	if info.Mode()&os.ModeSymlink == 0 {
		if header.PAXRecords, err = extendedAttributes(path); err != nil {
			return err
		}
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && info.Mode().IsRegular() {
		key := [2]uint64{st.Dev, st.Ino}
		if first, seen := hardlinks[key]; seen {
			header.Typeflag, header.Linkname, header.Size = tar.TypeLink, first, 0
		} else if st.Nlink > 1 {
			hardlinks[key] = header.Name
		}
	}
	var file *os.File
	if header.Typeflag == tar.TypeReg {
		file, err = os.Open(path)
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("open %s: %w", path, err)
		}
		defer func() { _ = file.Close() }()
	}
	if err := archive.WriteHeader(header); err != nil {
		return fmt.Errorf("write archive header for %s: %w", path, err)
	}
	if file == nil {
		return nil
	}
	if _, err := io.CopyN(archive, file, header.Size); err != nil {
		return fmt.Errorf("archive %s: %w", path, err)
	}
	return nil
}

func extendedAttributes(path string) (map[string]string, error) {
	size, err := unix.Llistxattr(path, nil)
	if errors.Is(err, unix.ENOTSUP) || size == 0 {
		return nil, nil // no attributes
	}
	if err != nil {
		return nil, fmt.Errorf("list attributes of %s: %w", path, err)
	}
	names := make([]byte, size)
	if size, err = unix.Llistxattr(path, names); err != nil {
		return nil, fmt.Errorf("list attributes of %s: %w", path, err)
	}
	records := make(map[string]string)
	for name := range strings.SplitSeq(string(names[:size]), "\x00") {
		if name == "" {
			continue
		}
		n, err := unix.Lgetxattr(path, name, nil)
		if err != nil {
			return nil, fmt.Errorf("read attribute %s of %s: %w", name, path, err)
		}
		value := make([]byte, n)
		if n, err = unix.Lgetxattr(path, name, value); err != nil {
			return nil, fmt.Errorf("read attribute %s of %s: %w", name, path, err)
		}
		records["SCHILY.xattr."+name] = string(value[:n])
	}
	return records, nil
}
