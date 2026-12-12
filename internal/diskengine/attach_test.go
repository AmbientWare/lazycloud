package diskengine

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestAProcessWhoseCommandLineCannotBeReadIsNeitherTakenForGoneNorSignalled(t *testing.T) {
	other := exec.CommandContext(t.Context(), "sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	p := diskPaths{root: "/disks", id: "disk"}
	if daemonMayRun(p, os.Getpid()) {
		t.Fatal("this test's process was taken for a disk's daemon")
	}
	disk := New(t.TempDir(), nil, slog.Default()).served(p, &attachment{DaemonPID: other.Process.Pid})
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	none := limit
	none.Cur = 0
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &none); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
			t.Error(err)
		}
	}()
	mayRun := daemonMayRun(p, os.Getpid())
	stopping, cancel := context.WithTimeout(t.Context(), time.Second)
	stopErr := disk.stop(stopping)
	cancel()
	if !mayRun {
		t.Fatal("a process that could open no file took a daemon it could not read for gone")
	}
	if err := other.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = other.Wait()
	if status, ok := other.ProcessState.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGKILL {
		t.Fatalf("a stop that could not read the process at the daemon's pid returned %v and ended it with %v; want an error and no signal", stopErr, other.ProcessState)
	}
	if stopErr == nil {
		t.Fatal("a stop that could not read the process at the daemon's pid returned no error to try again on")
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
