package diskengine

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

func TestAProcessWhoseCommandLineCannotBeReadIsTakenForTheDaemon(t *testing.T) {
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	none := limit
	none.Cur = 0
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &none); err != nil {
		t.Fatal(err)
	}
	alive := daemonAlive(diskPaths{root: "/disks", id: "disk"}, os.Getpid())
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	if !alive {
		t.Fatal("a process that could open no file took a daemon it could not read for gone")
	}
	if daemonAlive(diskPaths{root: "/disks", id: "disk"}, os.Getpid()) {
		t.Fatal("this test's process was taken for a disk's daemon")
	}
}

func TestAttachRefusesMalformedRequests(t *testing.T) {
	t.Parallel()
	e := New(t.TempDir(), nil, nil)
	escaping := AttachRequest{DiskID: "../etc", SizeBytes: 1 << 30, Mountpoint: "/mnt/d"}
	if err := e.Attach(t.Context(), escaping); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a disk id that leaves the disk root: got %v, want ErrInvalid", err)
	}
}
