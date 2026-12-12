package agent

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	labelStorage        = "lazycloud.storage"
	maxStorageEndpoints = 8
	maxStorageForwards  = 256
	storageHelloTimeout = 10 * time.Second
	storageDialTimeout  = 10 * time.Second
)

type storageForwards map[netip.AddrPort][]string

func parseStorageForwards(endpoints []string) (storageForwards, error) {
	if len(endpoints) > maxStorageEndpoints {
		return nil, fmt.Errorf("the start names %d storage endpoints, more than %d", len(endpoints), maxStorageEndpoints)
	}
	forwards := storageForwards{}
	for _, endpoint := range endpoints {
		host, service, err := net.SplitHostPort(endpoint)
		if err != nil {
			return nil, fmt.Errorf("storage endpoint %q is not a host and port: %w", endpoint, err)
		}
		port, err := strconv.ParseUint(service, 10, 16)
		if err != nil || port == 0 {
			return nil, fmt.Errorf("storage endpoint %q has no port", endpoint)
		}
		if address, err := netip.ParseAddr(host); err == nil {
			if !address.Is4() || hostproto.PodAddresses().Contains(address) {
				return nil, fmt.Errorf("storage endpoint %q is not an IPv4 address outside the pod addresses", endpoint)
			}
			forwards[netip.AddrPortFrom(address, uint16(port))] = nil
			continue
		}
		host = strings.ToLower(host)
		if !isHostName(host) {
			return nil, fmt.Errorf("storage endpoint %q names no host", endpoint)
		}
		at := netip.AddrPortFrom(hostproto.StorageForwardAddress(), uint16(port))
		if !slices.Contains(forwards[at], host) {
			forwards[at] = append(forwards[at], host)
		}
	}
	return forwards, nil
}

func isHostName(name string) bool {
	if name == "" || len(name) > 253 || name[0] == '.' || name[0] == '-' {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '.' && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

func (s storageForwards) endpoints() []string {
	var out []string
	for at, names := range s {
		if len(names) == 0 {
			out = append(out, at.String())
		}
		for _, name := range names {
			out = append(out, net.JoinHostPort(name, strconv.Itoa(int(at.Port()))))
		}
	}
	slices.Sort(out)
	return out
}

func (s storageForwards) hosts() []string {
	names := map[string]struct{}{}
	for _, named := range s {
		for _, name := range named {
			names[name+":"+hostproto.StorageForwardAddress().String()] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(names))
}

func (s storageForwards) ranges() []string {
	ranges := map[string]struct{}{}
	for at := range s {
		ranges[netip.PrefixFrom(at.Addr(), at.Addr().BitLen()).String()] = struct{}{}
	}
	return slices.Sorted(maps.Keys(ranges))
}

func (p *podEndpoint) forwarder(source netip.Addr, destination netip.AddrPort) (names []string, done func(), ok bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.sources[source]
	if c == nil {
		return nil, nil, false, nil
	}
	network := c.podNetwork.Load()
	if network == nil || network.address != source {
		return nil, nil, false, nil
	}
	names, ok = network.storage[destination]
	if !ok {
		return nil, nil, false, nil
	}
	if network.forwards >= maxStorageForwards {
		return nil, nil, true, fmt.Errorf("container %s holds %d connections to storage open", c.id, maxStorageForwards)
	}
	network.forwards++
	return names, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		network.forwards--
	}, true, nil
}

type storeReach struct {
	log *slog.Logger

	mu      sync.Mutex
	failing map[string]string
}

func newStoreReach(log *slog.Logger) *storeReach {
	return &storeReach{log: log, failing: map[string]string{}}
}

func (s *storeReach) forward(ctx context.Context, conn *net.TCPConn, destination netip.AddrPort, names []string) error {
	target := destination.String()
	var hello []byte
	if len(names) > 0 {
		name, read, err := helloName(ctx, conn)
		if err != nil {
			return fmt.Errorf("read the name a storage connection asks for: %w", err)
		}
		if !slices.Contains(names, name) {
			return fmt.Errorf("a storage connection asks for %q, which the platform's storage does not answer at", name)
		}
		target, hello = net.JoinHostPort(name, strconv.Itoa(int(destination.Port()))), read
	}
	dialing, cancel := context.WithTimeout(ctx, storageDialTimeout)
	defer cancel()
	raw, err := (&net.Dialer{}).DialContext(dialing, "tcp", target)
	s.reached(target, err)
	if err != nil {
		return fmt.Errorf("reach the platform's storage: %w", err)
	}
	store, ok := raw.(*net.TCPConn)
	if !ok {
		_ = raw.Close()
		return fmt.Errorf("the connection to %s is not TCP", target)
	}
	if _, err := store.Write(hello); err != nil {
		_ = store.Close()
		return fmt.Errorf("send the platform's storage the connection's hello: %w", err)
	}
	hostproto.Splice(ctx, conn, store)
	return nil
}

func (s *storeReach) reached(target string, err error) {
	failure := ""
	if err != nil {
		failure = err.Error()
	}
	s.mu.Lock()
	changed := s.failing[target] != failure
	if failure == "" {
		delete(s.failing, target)
	} else {
		s.failing[target] = failure
	}
	s.mu.Unlock()
	if changed && failure != "" {
		s.log.Warn("the platform's storage was not reached", "destination", target, "error", err)
	}
}

var errHelloRead = errors.New("the hello was read")

func helloName(ctx context.Context, conn net.Conn) (string, []byte, error) {
	_ = conn.SetReadDeadline(time.Now().Add(storageHelloTimeout))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	reading := &helloReader{Conn: conn}
	name := ""
	err := tls.Server(reading, &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			name = strings.ToLower(hello.ServerName)
			return nil, errHelloRead
		},
	}).HandshakeContext(ctx)
	if !errors.Is(err, errHelloRead) {
		return "", nil, fmt.Errorf("the connection opens with no TLS hello: %w", err)
	}
	return name, reading.read, nil
}

// helloReader keeps what is read through it and sends nothing: the alert a
// refused hello is answered with is not the host's to send.
type helloReader struct {
	net.Conn
	read []byte
}

func (h *helloReader) Read(p []byte) (int, error) {
	n, err := h.Conn.Read(p)
	h.read = append(h.read, p[:n]...)
	return n, err //nolint:wrapcheck // TLS reads the connection's own error
}

func (h *helloReader) Write(p []byte) (int, error) { return len(p), nil }
