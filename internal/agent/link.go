package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
)

const (
	maxLinkQueue       = 1024
	anyUserLinkDirMode = os.ModeSticky | 0o777
	anyUserSocketMode  = 0o666
	// A link directory holds two sockets and no data.
	databaseLinkDirBytes  = 64 << 10
	databaseLinkDirInodes = 16
)

type linkInputs struct {
	container string
	// database marks the link of a database container, whose engine is a
	// tenant's process. Only the supervisor, which is container root,
	// reaches its socket or writes its directory, and the directory is a
	// tmpfs of its own so nothing in the container can fill the host's.
	database    bool
	log         *slog.Logger
	payload     hostproto.HostServiceClient
	configure   func() *hostproto.Configure
	onMessage   func(context.Context, *hostproto.SupervisorMessage)
	taskContext func(ctx context.Context, task string) context.Context
}

type link struct {
	hostproto.UnimplementedContainerLinkServer
	linkInputs
	path     string
	listener net.Listener
	server   *grpc.Server
	apiCalls chan struct{}

	mu       sync.Mutex
	queue    []*hostproto.SupervisorCommand
	stream   *linkStream
	nodeCall *databaseNodeCall
	served   bool
	closed   bool

	goroutines sync.WaitGroup
}

func listenLink(ctx context.Context, dir string, inputs linkInputs) (*link, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create link directory: %w", err)
	}
	if inputs.database {
		if err := mountDatabaseLinkDir(dir); err != nil {
			return nil, err
		}
	} else if err := os.Chmod(dir, anyUserLinkDirMode); err != nil {
		return nil, fmt.Errorf("chmod link directory: %w", err)
	}
	l := &link{linkInputs: inputs, path: filepath.Join(dir, linkSocketName), apiCalls: make(chan struct{}, maxContainerAPICalls)}
	listener, err := l.listen(ctx)
	if err != nil {
		return nil, err
	}
	l.listener, l.server = listener, l.newServer()
	return l, nil
}

func (l *link) listen(ctx context.Context) (net.Listener, error) {
	if err := os.Remove(l.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove stale link socket: %w", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", l.path)
	if err != nil {
		return nil, fmt.Errorf("listen on link socket: %w", err)
	}
	if err := l.admit(); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}

func (l *link) admit() error {
	root, err := os.OpenRoot(filepath.Dir(l.path))
	if err != nil {
		return fmt.Errorf("open link directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	mode := os.FileMode(anyUserSocketMode)
	if l.database {
		mode = 0o600
		if err := root.Lchown(linkSocketName, int(hostproto.DatabaseRemapRoot), int(hostproto.DatabaseRemapRoot)); err != nil {
			return fmt.Errorf("chown link socket: %w", err)
		}
	}
	if err := root.Chmod(linkSocketName, mode); err != nil {
		return fmt.Errorf("chmod link socket: %w", err)
	}
	return nil
}

// mountDatabaseLinkDir leaves a mount an earlier agent made in place: the
// container it serves still binds it.
func mountDatabaseLinkDir(dir string) error {
	var at, parent unix.Stat_t
	if err := unix.Stat(dir, &at); err != nil {
		return fmt.Errorf("stat link directory: %w", err)
	}
	if err := unix.Stat(filepath.Dir(dir), &parent); err != nil {
		return fmt.Errorf("stat link directory: %w", err)
	}
	if at.Dev != parent.Dev {
		return nil
	}
	options := fmt.Sprintf("size=%d,nr_inodes=%d,mode=0755,uid=%[3]d,gid=%[3]d", databaseLinkDirBytes, databaseLinkDirInodes, hostproto.DatabaseRemapRoot)
	if err := unix.Mount("tmpfs", dir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, options); err != nil {
		return fmt.Errorf("mount link directory: %w", err)
	}
	return nil
}

func removeLinkDir(dir string) error {
	if err := unix.Unmount(dir, unix.MNT_DETACH); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("unmount link directory: %w", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove link directory: %w", err)
	}
	return nil
}

func (l *link) newServer() *grpc.Server {
	server := grpc.NewServer(
		grpc.WaitForHandlers(true),
		grpc.MaxRecvMsgSize(supervisor.MaxMessageBytes),
		grpc.MaxSendMsgSize(supervisor.MaxMessageBytes),
	)
	hostproto.RegisterContainerLinkServer(server, l)
	return server
}

func (l *link) pause() {
	l.mu.Lock()
	server, serving := l.server, l.served && !l.closed
	l.mu.Unlock()
	if serving {
		server.Stop()
	}
}

func (l *link) resume(ctx context.Context) error {
	listener, err := l.listen(ctx)
	if err != nil {
		return err
	}
	server := l.newServer()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || !l.served {
		_ = listener.Close()
		return nil
	}
	l.listener, l.server = listener, server
	l.goroutines.Go(func() { _ = server.Serve(listener) })
	return nil
}

type linkStream struct {
	cancel context.CancelFunc
	wake   chan struct{}
}

func (l *link) serve() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	l.served = true
	server, listener := l.server, l.listener
	l.goroutines.Go(func() { _ = server.Serve(listener) })
}

func (l *link) close(timeout time.Duration) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	served, server, listener := l.served, l.server, l.listener
	l.mu.Unlock()
	if !served {
		_ = listener.Close()
	}
	stopped := make(chan struct{})
	l.goroutines.Go(func() {
		server.GracefulStop()
		close(stopped)
	})
	timer := time.NewTimer(timeout)
	select {
	case <-stopped:
	case <-timer.C:
		server.Stop()
	}
	timer.Stop()
	l.goroutines.Wait()
	_ = os.Remove(l.path)
}

func (l *link) enqueue(command *hostproto.SupervisorCommand) {
	l.mu.Lock()
	if l.closed || len(l.queue) >= maxLinkQueue {
		closed := l.closed
		l.mu.Unlock()
		l.log.Warn("dropping supervisor command", "closed", closed)
		return
	}
	l.queue = append(l.queue, command)
	if l.stream != nil {
		select {
		case l.stream.wake <- struct{}{}:
		default:
		}
	}
	l.mu.Unlock()
}

func (l *link) queuedAttempts() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var attempts []string
	for _, command := range l.queue {
		if run := command.GetRun(); run != nil {
			attempts = append(attempts, run.GetAttemptId())
		}
	}
	return attempts
}

func (l *link) next(s *linkStream) (*hostproto.SupervisorCommand, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stream != s {
		return nil, false
	}
	if len(l.queue) == 0 {
		return nil, true
	}
	return l.queue[0], true
}

func (l *link) dequeueIfCurrent(s *linkStream) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stream != s {
		return false
	}
	l.queue[0] = nil
	l.queue = l.queue[1:]
	return true
}

func (l *link) Connect(stream hostproto.ContainerLink_ConnectServer) error {
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	s := &linkStream{cancel: cancel, wake: make(chan struct{}, 1)}
	l.mu.Lock()
	if l.stream != nil {
		l.stream.cancel()
	}
	l.stream = s
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		if l.stream == s {
			l.stream = nil
		}
		l.mu.Unlock()
	}()

	if err := stream.Send(&hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Configure{Configure: l.configure()}}); err != nil {
		return fmt.Errorf("send configure: %w", err)
	}
	l.goroutines.Go(func() {
		defer cancel()
		for {
			message, err := stream.Recv()
			if err != nil {
				return
			}
			l.onMessage(ctx, message)
		}
	})
	for {
		command, current := l.next(s)
		if !current {
			return nil
		}
		if command == nil {
			select {
			case <-ctx.Done():
				return nil
			case <-s.wake:
			}
			continue
		}
		if err := stream.Send(command); err != nil {
			return fmt.Errorf("send supervisor command: %w", err)
		}
		if !l.dequeueIfCurrent(s) {
			return nil
		}
	}
}
