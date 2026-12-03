//go:build hostruntime

package snapshotter

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
)

type storedDisk struct {
	id    string
	index imagefs.DiskIndex
	sum   string
}

func (sd storedDisk) serveRequest(t *testing.T, prefetch bool) *imagefsproto.ServeDiskRequest {
	t.Helper()
	return &imagefsproto.ServeDiskRequest{DiskId: sd.id, Generation: 1, IndexSha256: sd.sum, IndexPath: filepath.Join(t.TempDir(), "index"), Prefetch: prefetch}
}

func (ts *testStore) disk(t *testing.T, id string, frames [][]byte, start []uint32) storedDisk {
	t.Helper()
	enc, err := imagefs.NewDiskFrameEncoder(1)
	if err != nil {
		t.Fatal(err)
	}
	ix := imagefs.DiskIndex{Size: int64(len(frames)) * imagefs.FrameSize, Start: start}
	for _, data := range frames {
		if data == nil {
			data = make([]byte, imagefs.FrameSize)
		}
		f, packed := enc.Encode(data)
		ix.Frames = append(ix.Frames, f)
		if packed != nil {
			ts.putRoot(t, hostproto.DiskPrefix(id)+f.Name(), packed)
		}
	}
	raw, err := ix.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	ts.putRoot(t, hostproto.DiskIndexKey(id, 1, hex.EncodeToString(sum[:])), raw)
	return storedDisk{id: id, index: ix, sum: hex.EncodeToString(sum[:])}
}

func (ts *testStore) putRoot(t *testing.T, key string, body []byte) {
	t.Helper()
	if _, err := ts.client.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(ts.bucket), Key: aws.String(key), Body: bytes.NewReader(body)}); err != nil {
		t.Fatal(err)
	}
}

func serveDisks(t *testing.T, transport http.RoundTripper) *disks {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Fatal("the snapshotter tests mount FUSE filesystems and run as root")
	}
	c := newTestCache(t, transport, 64*imagefs.FrameSize)
	d := newDisks(t.TempDir(), c, &http.Client{Transport: transport}, slog.New(slog.DiscardHandler))
	t.Cleanup(func() {
		if d.server != nil {
			if err := d.server.Unmount(); err != nil {
				t.Error(err)
			}
		}
	})
	return d
}

func (d *disks) grantTest(t *testing.T, ts *testStore, id string) {
	t.Helper()
	cfg := storagetest.Config(t)
	if err := d.grant(id, &imagefsproto.BucketGrant{
		Endpoint: cfg.Endpoint, Region: cfg.Region, Bucket: ts.bucket, ForcePathStyle: true,
		AccessKeyId: cfg.AccessKeyID, SecretAccessKey: cfg.SecretAccessKey, ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
	}); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string, off int64, n int) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	p := make([]byte, n)
	if _, err := f.ReadAt(p, off); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestServedDisksReadTheirStoredBytes(t *testing.T) {
	t.Parallel()
	ts := newTestStore(t)
	frames := [][]byte{bytes.Repeat([]byte{1}, imagefs.FrameSize), nil, bytes.Repeat([]byte{2}, imagefs.FrameSize), bytes.Repeat([]byte{3}, imagefs.FrameSize/2)}
	frames[3] = append(frames[3], make([]byte, imagefs.FrameSize/2)...)
	stored := ts.disk(t, "d1", frames, nil)
	d := serveDisks(t, http.DefaultTransport)
	d.grantTest(t, ts, stored.id)
	g, err := d.serve(t.Context(), stored.serveRequest(t, false))
	if err != nil {
		t.Fatal(err)
	}
	path := d.path(g)

	if got := readFile(t, path, 2*imagefs.FrameSize+100, 10); !bytes.Equal(got, bytes.Repeat([]byte{2}, 10)) {
		t.Fatalf("frame 2 read %v", got)
	}
	if got := readFile(t, path, imagefs.FrameSize, 4096); !bytes.Equal(got, make([]byte, 4096)) {
		t.Fatal("a frame of zeros read non-zero bytes")
	}
	if got := readFile(t, path, 2*imagefs.FrameSize, imagefs.FrameSize); !bytes.Equal(got, frames[2]) {
		t.Fatal("frame 2 read whole differs from the stored frame")
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	hole, err := unix.Seek(int(f.Fd()), 0, unix.SEEK_HOLE)
	if err != nil || hole != imagefs.FrameSize {
		t.Fatalf("the first hole is at %d, %v; want frame 1", hole, err)
	}
	data, err := unix.Seek(int(f.Fd()), imagefs.FrameSize, unix.SEEK_DATA)
	if err != nil || data != 2*imagefs.FrameSize {
		t.Fatalf("data after the hole is at %d, %v; want frame 2", data, err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	reads, err := d.reads(stored.id)
	if err != nil || !slices.Equal(reads.GetRecentFrames(), []uint32{2}) {
		t.Fatalf("the disk reports %+v, %v; want the one stored frame it read", reads, err)
	}
	d.release(stored.id, 0)
	if _, err := os.Stat(filepath.Join(d.dir, g.name)); !os.IsNotExist(err) {
		t.Fatalf("a released generation's file: %v", err)
	}
}

func TestStaleDiskDirectoryIsDetached(t *testing.T) {
	t.Parallel()
	ts := newTestStore(t)
	stored := ts.disk(t, "d5", [][]byte{bytes.Repeat([]byte{1}, imagefs.FrameSize)}, nil)
	root := t.TempDir()
	d := newDisks(filepath.Join(root, disksDir), newTestCache(t, http.DefaultTransport, 64*imagefs.FrameSize), http.DefaultClient, slog.New(slog.DiscardHandler))
	d.grantTest(t, ts, stored.id)
	if _, err := d.serve(t.Context(), stored.serveRequest(t, false)); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Stat(d.dir, &st); err != nil {
		t.Fatal(err)
	}
	abort := fmt.Sprintf("/sys/fs/fuse/connections/%d/abort", unix.Minor(st.Dev))
	if err := os.WriteFile(abort, []byte("1"), 0o200); err != nil {
		t.Fatal(err)
	}
	if err := clearStale(root); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(d.dir, &st); err != nil {
		t.Fatalf("the disk directory after detaching: %v", err)
	}
}
