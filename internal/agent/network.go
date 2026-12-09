package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/pkg/stdcopy"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
)

const (
	kindNetfilter      = "netfilter"
	netfilterTimeout   = time.Minute
	maxNetfilterRuns   = 8
	networkPendingFile = "network.json"
	netfilterMemory    = 64 << 20
	netfilterPids      = 64
	maxNetfilterOutput = 2 << 10
	stopUnheldEvery    = 5 * time.Second
	// adoptedFilterAttempts bounds how long a restarted agent retries an
	// adopted container's filter before stopping the container.
	adoptedFilterAttempts = 8
)

type networkState struct {
	mu       sync.Mutex
	want     *hostproto.NetworkPolicy
	progress networkProgress
	applying bool
	started  bool
	failure  string
}

type networkProgress struct {
	wantedGeneration, appliedGeneration uint64
	wantedVersion, reportedVersion      int32
}

func (n *networkState) reportedVersion() int32 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.progress.reportedVersion
}

func (n *networkState) reportedFailure() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.failure
}

func restricts(policy *hostproto.NetworkPolicy) bool {
	return policy.GetBlock() || len(policy.GetAllow()) > 0
}

// databaseEgress is all a database host's containers send: connections to
// pod addresses, which the host's pod endpoint takes and which carry a
// standby's replication from its primary. Everything they receive arrives
// through their link directory's sockets.
func databaseEgress() *hostproto.NetworkPolicy {
	return &hostproto.NetworkPolicy{Allow: []string{hostproto.PodAddresses().String()}}
}

// egress is the policy the container is held to: a database host's
// containers keep databaseEgress whatever the server asks.
func (c *container) egress(policy *hostproto.NetworkPolicy) *hostproto.NetworkPolicy {
	if c.a.cfg.DatabaseHost {
		return databaseEgress()
	}
	return policy
}

func (c *container) applyStartNetwork(ctx context.Context, policy *hostproto.NetworkPolicy) error {
	if err := c.a.isolate(ctx, c); err != nil {
		return err
	}
	policy = c.egress(policy)
	n := &c.network
	n.mu.Lock()
	if n.progress.wantedGeneration == 0 && (restricts(policy) || c.holdsRawSockets()) {
		n.want, n.progress.wantedGeneration = policy, 1
	}
	n.started, n.applying = true, true
	n.mu.Unlock()
	return c.drainNetwork(ctx, true)
}

func (c *container) updateNetwork(policy *hostproto.NetworkPolicy, version int32) {
	if c.hasExited() {
		c.log.Info("ignoring a network policy update for an exited container")
		return
	}
	policy = c.egress(policy)
	n := &c.network
	n.mu.Lock()
	if version > 0 && version <= n.progress.reportedVersion {
		n.mu.Unlock()
		c.report()
		return
	}
	n.want, n.progress.wantedVersion = policy, version
	n.progress.wantedGeneration++
	if !n.started || n.applying {
		n.mu.Unlock()
		return
	}
	n.applying = true
	n.mu.Unlock()
	c.a.goOwned(func(context.Context) { _ = c.drainNetwork(c.work, false) }) //nolint:contextcheck // updates last as long as the container's work
}

func (c *container) drainNetwork(ctx context.Context, starting bool) error {
	n := &c.network
	for {
		n.mu.Lock()
		if n.progress.appliedGeneration >= n.progress.wantedGeneration {
			n.applying = false
			n.mu.Unlock()
			return nil
		}
		policy, generation, version := n.want, n.progress.wantedGeneration, n.progress.wantedVersion
		n.mu.Unlock()
		err := c.applyNetwork(ctx, policy)
		n.mu.Lock()
		n.progress.appliedGeneration = generation
		if err != nil && starting {
			n.applying = false
		}
		reported := version > n.progress.reportedVersion
		if reported {
			n.progress.reportedVersion, n.failure = version, ""
			if err != nil {
				n.failure = err.Error()
			}
		}
		n.mu.Unlock()
		if reported {
			c.report()
		}
		switch {
		case err == nil:
		case starting, c.hasExited(), ctx.Err() != nil:
			return fmt.Errorf("apply network policy: %w", err)
		default:
			c.log.Error("applying a network policy update failed; the container keeps its previous policy", "error", err)
		}
	}
}

func (c *container) applyNetwork(ctx context.Context, policy *hostproto.NetworkPolicy) error {
	encoded, err := protojson.Marshal(policy)
	if err != nil {
		return fmt.Errorf("encode network policy: %w", err)
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return fmt.Errorf("create container directory: %w", err)
	}
	pending := filepath.Join(c.dir, networkPendingFile)
	if err := hostproto.WriteFile(pending, encoded, 0o600); err != nil {
		return fmt.Errorf("record network policy: %w", err)
	}
	if err := c.a.runNetfilter(ctx, c, policy); err != nil {
		return err
	}
	if err := os.Remove(pending); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear network policy record: %w", err)
	}
	c.log.Info("network policy applied", "block", policy.GetBlock(), "allow", len(policy.GetAllow()))
	return nil
}

func (c *container) resumeNetwork() {
	c.network.mu.Lock()
	c.network.started = true
	c.network.mu.Unlock()
	data, err := os.ReadFile(filepath.Join(c.dir, networkPendingFile))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	policy := &hostproto.NetworkPolicy{}
	if err == nil {
		err = protojson.Unmarshal(data, policy)
	}
	if err != nil {
		c.log.Error("reading the pending network policy failed", "error", err)
		return
	}
	c.updateNetwork(policy, 0)
}

func (c *container) holdsRawSockets() bool { return c.docker }

func (c *container) holdAdopted(ctx context.Context) {
	retry := hostproto.NewBackoff(callRetryFirst, callRetryLimit)
	for attempt := 1; ; attempt++ {
		err := c.reapplyFilter(ctx)
		switch {
		case err == nil, c.hasExited(), ctx.Err() != nil:
			return
		case attempt == adoptedFilterAttempts:
			c.failUnheld(ctx, err)
			return
		}
		c.log.Warn("re-applying an adopted container's network filter failed; trying again", "error", err)
		if !hostproto.Sleep(ctx, retry.Next()) {
			return
		}
	}
}

func (c *container) reapplyFilter(ctx context.Context) error {
	if err := c.a.isolate(ctx, c); err != nil {
		return err
	}
	switch {
	case c.a.cfg.DatabaseHost:
		return c.a.runNetfilter(ctx, c, databaseEgress())
	case c.holdsRawSockets():
		return c.a.runNetfilter(ctx, c, nil)
	}
	return nil
}

func (c *container) failUnheld(ctx context.Context, err error) {
	c.log.Error("an adopted container could not be isolated and held to its network filter; stopping it", "error", err)
	retry := time.NewTicker(stopUnheldEvery)
	defer retry.Stop()
	for {
		c.fail(ctx, "the host could not confirm the container's network filter after its agent restarted")
		select {
		case <-ctx.Done():
			return
		case <-retry.C:
		}
	}
}

func (a *Agent) runNetfilter(ctx context.Context, c *container, policy *hostproto.NetworkPolicy) error {
	image, err := a.platformImage(ctx, platformimages.Mount)
	if err != nil {
		return err
	}
	select {
	case a.netfilters <- struct{}{}:
		defer func() { <-a.netfilters }()
	case <-ctx.Done():
		return fmt.Errorf("wait for a network policy helper: %w", ctx.Err())
	}
	ctx, cancel := context.WithTimeout(ctx, netfilterTimeout)
	defer cancel()
	endpoint, err := c.endpoint(ctx)
	if err != nil {
		return err
	}
	filter := supervisor.NetworkRules{Interfaces: []string{endpoint.hardware.String()}}
	if policy != nil {
		filter.Policy = &supervisor.NetworkPolicy{Block: policy.GetBlock(), Allow: append([]string{}, policy.GetAllow()...)}
	}
	if c.holdsRawSockets() {
		sources := make([]string, len(endpoint.addresses))
		for i, address := range endpoint.addresses {
			sources[i] = address.String()
		}
		filter.Sources = &sources
	}
	rules, err := json.Marshal(filter)
	if err != nil {
		return fmt.Errorf("encode netfilter rules: %w", err)
	}
	labels := a.hostLabels()
	labels[hostproto.KindLabel] = kindNetfilter
	name := "lazycloud-net-" + c.id + "-" + uuid.NewString()[:8]
	pids := int64(netfilterPids)
	options := client.ContainerCreateOptions{
		Name: name,
		Config: &containertypes.Config{
			Image:      image,
			Entrypoint: []string{containerSupervisor},
			Cmd:        []string{"netfilter", string(rules)},
			Labels:     labels,
			User:       "0",
		},
		HostConfig: &containertypes.HostConfig{
			NetworkMode: containertypes.NetworkMode("container:" + c.networkTarget()),
			UsernsMode:  hostUserNamespace,
			CapDrop:     []string{"ALL"},
			CapAdd:      []string{"NET_ADMIN"},
			SecurityOpt: []string{"no-new-privileges"},
			Mounts: []mount.Mount{
				{Type: mount.TypeBind, Source: a.cfg.SupervisorPath, Target: containerSupervisor, ReadOnly: true},
			},
			Resources: containertypes.Resources{Memory: netfilterMemory, PidsLimit: &pids},
		},
	}
	if _, err := a.docker.ContainerCreate(ctx, options); err != nil {
		return fmt.Errorf("create network policy helper: %w", err)
	}
	defer func() {
		if err := a.removeContainer(context.WithoutCancel(ctx), name); err != nil {
			a.log.Warn("removing a network policy helper failed", "name", name, "error", err)
		}
	}()
	if err := a.startDocker(ctx, name, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("network policy helper: %w", err)
	}
	wait := a.docker.ContainerWait(ctx, name, client.ContainerWaitOptions{Condition: containertypes.WaitConditionNotRunning})
	var code int64
	select {
	case result := <-wait.Result:
		code = result.StatusCode
	case err := <-wait.Error:
		return fmt.Errorf("wait for the network policy helper: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("the network policy helper exited with code %d: %s", code, a.containerOutput(ctx, name))
	}
	return nil
}

func (a *Agent) containerOutput(ctx context.Context, name string) string {
	logs, err := a.docker.ContainerLogs(ctx, name, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "10"})
	if err != nil {
		return err.Error()
	}
	defer func() { _ = logs.Close() }()
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, logs)
	text := strings.TrimSpace(strings.ToValidUTF8(out.String(), ""))
	if len(text) > maxNetfilterOutput {
		text = text[len(text)-maxNetfilterOutput:]
	}
	return text
}
