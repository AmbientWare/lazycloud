package supervisor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	ipForwardPath      = "/proc/sys/net/ipv4/ip_forward"
	nestedMTU          = "65535"
	dockerSocket       = "/var/run/docker.sock"
	dockerStartTimeout = time.Minute
	dockerStopGrace    = 10 * time.Second
	dockerMaxBackoff   = 30 * time.Second
)

type dockerDaemon struct {
	s      *Supervisor
	cancel context.CancelFunc
	done   sync.WaitGroup
}

// The sandbox kernel has only the legacy tables, and a newer host kernel
// has only the nft ones.
func (s *Supervisor) routeNestedContainers(ctx context.Context) error {
	address, err := hostproto.RouteSource(ctx, "udp4", "192.0.2.1:9")
	if err != nil {
		return fmt.Errorf("find the container's outbound address: %w", err)
	}
	device, err := deviceOf(address)
	if err != nil {
		return err
	}
	if err := os.WriteFile(ipForwardPath, []byte("1\n"), 0o644); err != nil {
		return fmt.Errorf("enable forwarding: %w", err)
	}
	var failures []error
	for _, name := range []string{"iptables-legacy", "iptables-nft"} {
		iptables, err := exec.LookPath(name)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if err = s.translateNestedAddresses(iptables, device, address); err == nil {
			return nil
		}
		failures = append(failures, fmt.Errorf("%s: %w", name, err))
	}
	return fmt.Errorf("translate nested containers' addresses, which needs the iptables an image built with docker has: %w", errors.Join(failures...))
}

func (s *Supervisor) translateNestedAddresses(iptables, device string, address netip.Addr) error {
	// The sandbox kernel's tables translate TCP and UDP and nothing else.
	for _, protocol := range []string{"tcp", "udp"} {
		var out bytes.Buffer
		cmd := exec.Command(iptables, "-t", "nat", "-A", "POSTROUTING", "-o", device, "-p", protocol, "-j", "SNAT", "--to-source", address.String())
		cmd.Env = containerEnvironment()
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := s.children.start(cmd); err != nil {
			return err
		}
		if err := s.children.wait(cmd, func() {}); err != nil {
			return fmt.Errorf("%w: %s", err, bytes.TrimSpace(out.Bytes()))
		}
	}
	return nil
}

func deviceOf(address netip.Addr) (string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", fmt.Errorf("list interfaces: %w", err)
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			return "", fmt.Errorf("read the addresses of %s: %w", iface.Name, err)
		}
		for _, addr := range addrs {
			if ipnet, ok := addr.(*net.IPNet); ok && ipnet.IP.Equal(address.AsSlice()) {
				return iface.Name, nil
			}
		}
	}
	return "", fmt.Errorf("no interface holds %s", address)
}

func (s *Supervisor) startDocker(ctx context.Context) (*dockerDaemon, error) {
	if err := s.routeNestedContainers(ctx); err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	d := &dockerDaemon{s: s, cancel: cancel}
	started := make(chan error, 1)
	d.done.Go(func() { d.supervise(runCtx, started) })
	if err := <-started; err != nil {
		d.stop()
		return nil, err
	}
	waitCtx, stopWait := context.WithTimeout(runCtx, dockerStartTimeout)
	defer stopWait()
	for {
		conn, err := (&net.Dialer{}).DialContext(waitCtx, "unix", dockerSocket)
		if err == nil {
			_ = conn.Close()
			s.log.Info("docker daemon ready")
			return d, nil
		}
		select {
		case <-waitCtx.Done():
			d.stop()
			return nil, fmt.Errorf("the docker daemon did not answer on %s: %w", dockerSocket, err)
		case <-time.After(readinessInterval):
		}
	}
}

func (d *dockerDaemon) supervise(ctx context.Context, started chan<- error) {
	retry := hostproto.NewBackoff(time.Second, dockerMaxBackoff)
	for first := true; ; first = false {
		// The daemon's own rules use matches the sandbox kernel lacks. The
		// host hands the container segments of up to 64 KiB, and a
		// forwarding container cannot split them for a smaller bridge.
		cmd := exec.Command("dockerd", "--iptables=false", "--ip6tables=false", "--storage-driver=vfs",
			"--mtu="+nestedMTU, "--default-network-opt=bridge=com.docker.network.driver.mtu="+nestedMTU)
		cmd.Env = containerEnvironment()
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		err := d.s.children.start(cmd)
		if first {
			started <- err
		}
		if err != nil {
			if first {
				return
			}
			d.s.log.Error("docker daemon did not start", "error", err)
		} else {
			leader := &groupLeader{pid: cmd.Process.Pid}
			exited := make(chan error, 1)
			go func() { exited <- d.s.children.wait(cmd, leader.markExited) }()
			ranAt := time.Now()
			select {
			case err = <-exited:
				d.s.log.Warn("docker daemon exited", "code", exitCode(err))
				if time.Since(ranAt) > dockerMaxBackoff {
					retry.Reset()
				}
			case <-ctx.Done():
				leader.signalGroup(unix.SIGTERM)
				kill := time.AfterFunc(dockerStopGrace, func() { leader.signalGroup(unix.SIGKILL) })
				d.s.log.Info("docker daemon stopped", "code", exitCode(<-exited))
				kill.Stop()
				return
			}
		}
		if !hostproto.Sleep(ctx, retry.Next()) {
			return
		}
	}
}

func (d *dockerDaemon) stop() {
	d.cancel()
	d.done.Wait()
}
