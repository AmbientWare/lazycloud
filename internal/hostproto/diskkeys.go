package hostproto

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// DiskPrefix holds every object of disk id in its workspace bucket.
func DiskPrefix(id string) string { return "disks/" + id + "/" }

// DiskIndexName names generation's index by the sha256 of its bytes, so an
// upload never replaces a different index of the same generation.
func DiskIndexName(generation int64, sha256 string) string {
	return fmt.Sprintf("%012d-%s", generation, sha256)
}

// DiskIndexKey is where generation's index of disk id is stored.
func DiskIndexKey(id string, generation int64, sha256 string) string {
	return DiskPrefix(id) + "manifests/" + DiskIndexName(generation, sha256)
}

// DiskFrameName is where the frame with digest is stored under its disk's
// prefix.
func DiskFrameName(digest [sha256.Size]byte) string { return "frames/" + hex.EncodeToString(digest[:]) }

var diskIndexName = regexp.MustCompile(`^\d{12}-[0-9a-f]{64}$`)

// StoredDiskIndex is the DiskIndexName of the index stored at key, when key
// is an index of disk id.
func StoredDiskIndex(id, key string) (string, bool) {
	name, ok := strings.CutPrefix(key, DiskPrefix(id)+"manifests/")
	return name, ok && diskIndexName.MatchString(name)
}

// StoredDiskFrame is the digest of the frame stored at key, when key is a
// frame of disk id.
func StoredDiskFrame(id, key string) ([sha256.Size]byte, bool) {
	name, ok := strings.CutPrefix(key, DiskPrefix(id)+"frames/")
	digest, err := ParseSHA256(name)
	return digest, ok && err == nil
}
