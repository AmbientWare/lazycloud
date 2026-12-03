package diskengine

import (
	"errors"
	"testing"
)

func TestAttachRefusesMalformedRequests(t *testing.T) {
	t.Parallel()
	e := New(t.TempDir(), nil, nil)
	escaping := AttachRequest{DiskID: "../etc", SizeBytes: 1 << 30, Mountpoint: "/mnt/d"}
	if err := e.Attach(t.Context(), escaping); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a disk id that leaves the disk root: got %v, want ErrInvalid", err)
	}
}
