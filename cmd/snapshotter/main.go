// Command lazycloud-snapshotter serves containerd's snapshotter API with
// lazily read image layers, the disk engine its disks' published
// generations, and volume mounts an S3 endpoint, on a host. It runs as root
// in its own systemd unit, which the agent restarts only on a host that
// runs no container: the FUSE mounts it serves die with it.
//
//	lazycloud-snapshotter
package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
	"github.com/AmbientWare/lazycloud/internal/imagefs/snapshotter"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	fetches   = 64
	fillBytes = 256 << 20
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) > 0 {
		fmt.Fprintln(os.Stderr, "usage: lazycloud-snapshotter")
		return 2
	}
	logger, err := telemetry.LoggerFromEnv("snapshotter", telemetry.LogText)
	if err != nil {
		fmt.Fprintln(os.Stderr, "snapshotter:", err)
		return 2
	}
	if os.Geteuid() != 0 {
		logger.Error("the snapshotter mounts layers and needs root")
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	tel, err := telemetry.StartOnHost(ctx, "snapshotter", "", nil)
	if err != nil {
		logger.Error("telemetry failed", "error", err)
		return 1
	}
	defer func() { _ = tel.Shutdown(context.WithoutCancel(ctx)) }()
	transport := http.DefaultTransport.(*http.Transport).Clone() // the standard library's transport
	transport.MaxIdleConnsPerHost = fetches
	reserve, err := wipeFrameCacheAndReserveDiskSlots()
	if err != nil {
		logger.Error("preparing the frame cache failed", "error", err)
		return 1
	}
	cfg := snapshotter.Config{
		Root: layersource.Root, CacheDir: layersource.CacheDir, CacheBytes: hostproto.FrameCacheBytes,
		ReserveBytes: reserve, Fetches: fetches, FillBytes: fillBytes, VolumeAddr: layersource.VolumeEndpoint,
		PeerAddr: ":" + strconv.Itoa(hostproto.VolumePeerPort), LinkDir: layersource.VolumeLinkDir,
		MetadataCopyUp: os.Getenv(hostproto.DatabaseHostEnv) == "1",
		HTTP:           &http.Client{Transport: transport}, Logger: logger, Tracer: tel.Tracer(),
	}
	err = snapshotter.Serve(ctx, cfg, layersource.Socket, func() {
		logger.Info("serving", "socket", layersource.Socket)
		if err := notifyReady(); err != nil {
			logger.Warn("telling systemd the snapshotter is ready failed", "error", err)
		}
	})
	if err != nil {
		logger.Error("snapshotter failed", "error", err)
		return 1
	}
	return 0
}

func wipeFrameCacheAndReserveDiskSlots() (int64, error) {
	if err := os.RemoveAll(layersource.CacheDir); err != nil {
		return 0, fmt.Errorf("clear the frame cache: %w", err)
	}
	if err := os.MkdirAll(layersource.CacheDir, 0o700); err != nil {
		return 0, fmt.Errorf("create the frame cache directory: %w", err)
	}
	var volume unix.Statfs_t
	if err := unix.Statfs(layersource.CacheDir, &volume); err != nil {
		return 0, fmt.Errorf("read the data volume's free space: %w", err)
	}
	return hostproto.DiskSlots(int64(volume.Bavail)*volume.Bsize) * hostproto.DiskDirtyBytes, nil //nolint:gosec // Block counts fit an int64.
}

// notifyReady tells systemd the socket accepts calls, so containerd and
// Docker start after it.
func notifyReady() error {
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" {
		return nil
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		return fmt.Errorf("dial systemd: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte("READY=1")); err != nil {
		return fmt.Errorf("notify systemd: %w", err)
	}
	return nil
}
