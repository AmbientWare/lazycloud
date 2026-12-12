// Package rootdisk sizes a devbox's root disk, which holds the image's
// unpacked root once the first start copies it there, and measures directory
// trees on host disks. The deploy check and the supervisor's seed both
// suggest sizes by it, and the supervisor may not import the control plane,
// so the rule lives here.
package rootdisk

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/arith"
)

const (
	gib = int64(1) << 30
	// MinBytes is the smallest root disk a devbox takes.
	MinBytes      = 10 * gib
	headroomBytes = 2 * gib
)

// Needed is the root disk size to suggest for an image whose unpacked root
// is imageBytes: the image rounded up to whole GiB plus headroom, and at
// least MinBytes.
func Needed(imageBytes int64) int64 {
	return max(arith.CeilDiv(imageBytes, gib)*gib+headroomBytes, MinBytes)
}

// GiB is bytes in GiB to one decimal place, without a trailing ".0".
func GiB(bytes int64) string {
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(bytes)/float64(gib)), ".0")
}

// Tree is what a directory tree holds: Bytes of regular file content,
// Allocated bytes of the blocks its entries take on disk, and its Entries.
type Tree struct {
	Bytes, Allocated, Entries int64
}

// MeasureTree measures the tree under base without the paths in skip.
// Entries removed during the walk count nothing. On error the tree holds
// what was measured before it.
func MeasureTree(base string, skip map[string]bool) (Tree, error) {
	var tree Tree
	err := filepath.WalkDir(base, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return err
		case skip[path] && entry.IsDir():
			return filepath.SkipDir
		case skip[path]:
			return nil
		}
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); errors.Is(err, unix.ENOENT) {
			return nil
		} else if err != nil {
			return fmt.Errorf("stat %s: %w", path, err)
		}
		tree.Allocated += st.Blocks * 512
		tree.Entries++
		if entry.Type().IsRegular() {
			tree.Bytes += st.Size
		}
		return nil
	})
	if err != nil {
		return tree, fmt.Errorf("measure %s: %w", base, err)
	}
	return tree, nil
}
