package diskengine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	exportID          = "disk"
	exportName        = "disk"
	daemonStopTimeout = 30 * time.Second
)

type qmpClient struct {
	daemon  served
	conn    net.Conn
	scanner *bufio.Scanner
}

type qmpError struct {
	Class string `json:"class"`
	Desc  string `json:"desc"`
}

// dialMonitor connects to the daemon's monitor. A daemon that has stopped
// accepting leaves its few places for waiting connections to callers that
// gave up, and refuses the next one for as long: that one waits for a place,
// as it would for the greeting.
func (d served) dialMonitor(ctx context.Context) (*qmpClient, error) {
	var conn net.Conn
	err := d.ask(ctx, func(ctx context.Context) error {
		for {
			var dialer net.Dialer
			c, err := dialer.DialContext(ctx, "unix", d.p.qmpSocket())
			switch {
			case err == nil:
				conn = c
				return nil
			case !errors.Is(err, syscall.EAGAIN):
				return fmt.Errorf("dial: %w", err)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(daemonWatch):
			}
		}
	})
	if err != nil {
		return nil, fmt.Errorf("connect to qemu-storage-daemon monitor %s: %w", d.p.qmpSocket(), err)
	}
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	client := &qmpClient{daemon: d, conn: conn, scanner: scanner}
	if err := client.readGreeting(ctx); err != nil {
		return nil, errors.Join(err, client.close())
	}
	if err := client.execute(ctx, "qmp_capabilities", nil, nil); err != nil {
		return nil, errors.Join(err, client.close())
	}
	return client, nil
}

func (c *qmpClient) close() error {
	if err := c.conn.Close(); err != nil {
		return fmt.Errorf("close monitor connection: %w", err)
	}
	return nil
}

func (c *qmpClient) execute(ctx context.Context, name string, args, out any) error {
	request := map[string]any{"execute": name}
	if args != nil {
		request["arguments"] = args
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("monitor %s: encode: %w", name, err)
	}
	return c.roundTrip(ctx, name, append(payload, '\n'), out)
}

func (c *qmpClient) readGreeting(ctx context.Context) error {
	return c.converse(ctx, "greeting", func() error {
		_, err := c.readMessage()
		return err
	})
}

func (c *qmpClient) roundTrip(ctx context.Context, name string, payload []byte, out any) error {
	return c.converse(ctx, name, func() error {
		if _, err := c.conn.Write(payload); err != nil {
			return fmt.Errorf("send: %w", err)
		}
		for {
			message, err := c.readMessage()
			if err != nil {
				return err
			}
			if _, isEvent := message["event"]; isEvent {
				continue
			}
			if raw, failed := message["error"]; failed {
				var qerr qmpError
				if err := json.Unmarshal(raw, &qerr); err != nil {
					return fmt.Errorf("parse error reply: %w", err)
				}
				return fmt.Errorf("%s: %s", qerr.Class, qerr.Desc)
			}
			raw, ok := message["return"]
			if !ok {
				return fmt.Errorf("unexpected reply %s", c.scanner.Bytes())
			}
			if out != nil {
				if err := json.Unmarshal(raw, out); err != nil {
					return fmt.Errorf("parse reply: %w", err)
				}
			}
			return nil
		}
	})
}

func (c *qmpClient) converse(ctx context.Context, name string, exchange func() error) error {
	err := c.daemon.ask(ctx, func(ctx context.Context) error {
		stop := context.AfterFunc(ctx, func() { _ = c.conn.SetDeadline(time.Unix(1, 0)) })
		defer stop()
		return exchange()
	})
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("monitor %s: %w", name, ctx.Err())
		}
		return fmt.Errorf("monitor %s: %w", name, err)
	}
	return nil
}

func (c *qmpClient) readMessage() (map[string]json.RawMessage, error) {
	if !c.scanner.Scan() {
		if err := c.scanner.Err(); err != nil {
			return nil, fmt.Errorf("read: %w", err)
		}
		return nil, errors.New("monitor closed the connection")
	}
	var message map[string]json.RawMessage
	if err := json.Unmarshal(c.scanner.Bytes(), &message); err != nil {
		return nil, fmt.Errorf("parse monitor message: %w", err)
	}
	return message, nil
}

func baseBlockdev(generation int64, path string) map[string]any {
	return map[string]any{
		"driver": "raw", "node-name": baseNode(generation), "read-only": true,
		"file": map[string]any{"driver": "file", "filename": path, "node-name": baseNode(generation) + "-file", "read-only": true},
	}
}

func layerBlockdev(p diskPaths, l layer, below any, head bool) map[string]any {
	node := map[string]any{
		"driver":    "qcow2",
		"node-name": l.node(),
		"file":      map[string]any{"driver": "file", "filename": p.layerPath(l), "node-name": l.fileNode()},
		"backing":   below,
	}
	if head {
		node["discard"] = "unmap"
	} else {
		node["read-only"] = true
	}
	return node
}

func stackBlockdevs(p diskPaths, state *diskState, basePath string) []map[string]any {
	var nodes []map[string]any
	var below any
	if state.Base != nil {
		nodes = append(nodes, baseBlockdev(state.Base.Generation, basePath))
		below = baseNode(state.Base.Generation)
	}
	for i, l := range state.Layers {
		nodes = append(nodes, layerBlockdev(p, l, below, i == len(state.Layers)-1))
		below = l.node()
	}
	return nodes
}

func startDaemon(ctx context.Context, p diskPaths, state *diskState, basePath string) (int, error) {
	if err := p.checkSocketPaths(); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(p.runDir(), 0o700); err != nil {
		return 0, fmt.Errorf("create run directory: %w", err)
	}
	for _, stale := range []string{p.qmpSocket(), p.nbdSocket(), p.pidFile()} {
		if err := removeIfExists(stale); err != nil {
			return 0, err
		}
	}
	args := append(outsideCallerCgroup(p), "--", toolDaemon,
		"--daemonize",
		"--pidfile", p.pidFile(),
		"--chardev", "socket,id=monitor,path="+p.qmpSocket()+",server=on,wait=off",
		"--monitor", "chardev=monitor",
	)
	for _, node := range stackBlockdevs(p, state, basePath) {
		spec, err := json.Marshal(node)
		if err != nil {
			return 0, fmt.Errorf("encode blockdev: %w", err)
		}
		args = append(args, "--blockdev", string(spec))
	}
	args = append(args,
		"--nbd-server", "addr.type=unix,addr.path="+p.nbdSocket(),
		"--export", "type=nbd,id="+exportID+",node-name="+state.head().node()+",name="+exportName+",writable=on",
	)
	if _, err := runTool(ctx, toolRunUnit, args...); err != nil {
		return 0, err
	}
	pid, err := readPID(p.pidFile())
	if err != nil {
		return 0, fmt.Errorf("qemu-storage-daemon started without a pid file: %w", err)
	}
	return pid, nil
}

func outsideCallerCgroup(p diskPaths) []string {
	uniquePerStart := fmt.Sprintf("lazycloud-disk-%s-%d", p.id, time.Now().UnixNano())
	return []string{"--scope", "--collect", "--quiet", "--unit=" + uniquePerStart}
}

func (e *Engine) stopUnrecordedDaemon(ctx context.Context, p diskPaths) error {
	pid, err := readPID(p.pidFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return e.served(p, &attachment{DaemonPID: pid}).stop(ctx)
}

func readPID(path string) (int, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", path, err)
	}
	return pid, nil
}

// daemonAlive reports whether pid is this disk's daemon. After a restart the
// kernel may have handed the pid to another process, so its command line must
// name this disk's monitor socket. A process whose command line cannot be
// read is taken to be the daemon: a device is disconnected under its
// filesystem once its daemon is gone, and a process out of file descriptors
// must not take a working disk for one.
func daemonAlive(p diskPaths, pid int) bool {
	args, err := processArgs(pid)
	return err != nil || isDaemon(p, args)
}

func isDaemon(p diskPaths, args []string) bool {
	return slices.ContainsFunc(args, func(arg string) bool { return strings.Contains(arg, p.qmpSocket()) })
}

// killDaemon kills the process when its command line shows it to be this
// disk's daemon, and reports whether it did. A daemon that answers nothing
// handles neither a monitor command nor a signal it may catch.
func killDaemon(p diskPaths, pid int) bool {
	args, err := processArgs(pid)
	return err == nil && isDaemon(p, args) && syscall.Kill(pid, syscall.SIGKILL) == nil
}

func (d served) stop(ctx context.Context) error {
	p, pid := d.p, d.a.DaemonPID
	if !daemonAlive(p, pid) {
		return nil
	}
	quitErr := func() error {
		client, err := d.dialMonitor(ctx)
		if err != nil {
			return err
		}
		return errors.Join(client.execute(ctx, "quit", nil, nil), client.close())
	}()
	if quitErr != nil {
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("stop qemu-storage-daemon %d: quit failed (%w) and SIGTERM failed: %w", pid, quitErr, err)
		}
	}
	deadline := time.Now().Add(daemonStopTimeout)
	for daemonAlive(p, pid) {
		if time.Now().After(deadline) {
			return fmt.Errorf("qemu-storage-daemon %d did not exit within %s", pid, daemonStopTimeout)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for qemu-storage-daemon %d to exit: %w", pid, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil
}

// headWritten reports whether the head took a write past the superblock since
// the daemon opened it. Every thaw rewrites the superblock, so each new head
// receives that one block within milliseconds of a seal; counting it would
// seal a layer every cycle on an idle disk. Any change a workload makes
// writes inodes, bitmaps or data beyond block 0. The export's own backend is
// anonymous and absent from the statistics, so this reads the node's
// high-water mark.
func headWritten(ctx context.Context, client *qmpClient, node string) (bool, error) {
	var stats []struct {
		NodeName string `json:"node-name"`
		Stats    struct {
			WrHighestOffset int64 `json:"wr_highest_offset"`
		} `json:"stats"`
	}
	if err := client.execute(ctx, "query-blockstats", map[string]any{"query-nodes": true}, &stats); err != nil {
		return false, err
	}
	for _, entry := range stats {
		if entry.NodeName == node {
			return entry.Stats.WrHighestOffset > hostproto.DiskBlockBytes, nil
		}
	}
	return false, fmt.Errorf("qemu-storage-daemon has no node %s", node)
}

func exportedNode(ctx context.Context, client *qmpClient) (string, error) {
	var exports []struct {
		ID       string `json:"id"`
		NodeName string `json:"node-name"`
	}
	if err := client.execute(ctx, "query-block-exports", nil, &exports); err != nil {
		return "", err
	}
	for _, export := range exports {
		if export.ID == exportID {
			return export.NodeName, nil
		}
	}
	return "", errors.New("qemu-storage-daemon has no disk export")
}

func reconcileHead(ctx context.Context, p diskPaths, state *diskState, client *qmpClient) error {
	exported, err := exportedNode(ctx, client)
	if err != nil {
		return err
	}
	head := state.head()
	if exported == head.node() {
		return nil
	}
	if len(state.Layers) < 2 || exported != state.Layers[len(state.Layers)-2].node() {
		return fmt.Errorf("qemu-storage-daemon exports %s but disk %s records head %s", exported, p.id, head.node())
	}
	state.Layers = state.Layers[:len(state.Layers)-1]
	state.Head = headMayHoldWrites
	if err := saveState(p, state); err != nil {
		return err
	}
	return removeIfExists(p.layerPath(head))
}

func (d served) recordHeadWrites(ctx context.Context, state *diskState) error {
	if state.Head == headMayHoldWrites {
		return nil
	}
	return d.monitor(ctx, state, func(client *qmpClient) error {
		written, err := headWritten(ctx, client, state.head().node())
		if written {
			state.Head = headMayHoldWrites
		}
		return err
	})
}

func (d served) monitor(ctx context.Context, state *diskState, fn func(*qmpClient) error) error {
	client, err := d.dialMonitor(ctx)
	if err != nil {
		return err
	}
	if err = reconcileHead(ctx, d.p, state, client); err == nil {
		err = fn(client)
	}
	return errors.Join(err, client.close())
}

func namedNodes(ctx context.Context, client *qmpClient) (map[string]bool, error) {
	var nodes []struct {
		NodeName string `json:"node-name"`
	}
	if err := client.execute(ctx, "query-named-block-nodes", map[string]any{"flat": true}, &nodes); err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		names[n.NodeName] = true
	}
	return names, nil
}

func (d served) rebase(ctx context.Context, state *diskState, path string) error {
	p, pending := d.p, state.Pending
	return d.monitor(ctx, state, func(client *qmpClient) error {
		names, err := namedNodes(ctx, client)
		if err != nil {
			return err
		}
		next := baseNode(pending.Generation)
		if !names[next] {
			if err := client.execute(ctx, "blockdev-add", baseBlockdev(pending.Generation, path), nil); err != nil {
				return err
			}
		}
		kept := slices.IndexFunc(state.Layers, func(l layer) bool { return l.Seq > pending.Through })
		above := layerBlockdev(p, state.Layers[kept], next, kept == len(state.Layers)-1)
		above["file"] = state.Layers[kept].fileNode()
		if err := client.execute(ctx, "blockdev-reopen", map[string]any{"options": []any{above}}, nil); err != nil {
			return fmt.Errorf("move disk %s onto generation %d: %w", p.id, pending.Generation, err)
		}
		gone := make([]string, 0, kept+1)
		for _, l := range slices.Backward(state.Layers[:kept]) {
			gone = append(gone, l.node())
		}
		if state.Base != nil {
			gone = append(gone, baseNode(state.Base.Generation))
		}
		for _, name := range gone {
			if names[name] {
				if err := client.execute(ctx, "blockdev-del", map[string]any{"node-name": name}, nil); err != nil {
					return fmt.Errorf("release node %s: %w", name, err)
				}
			}
		}
		return nil
	})
}
