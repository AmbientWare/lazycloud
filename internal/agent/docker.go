package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/moby/moby/api/types/blkiodev"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
)

const (
	labelContainer       = "lazycloud.container-id"
	labelHost            = "lazycloud.host-id"
	labelHandler         = "lazycloud.handler"
	labelSlots           = "lazycloud.slots"
	labelHTTPKind        = "lazycloud.http-kind"
	labelHTTPConcurrency = "lazycloud.http-concurrency"
	labelRuntime         = "lazycloud.runtime"
	labelAdmits          = "lazycloud.admits"
)

func (a *Agent) hostLabels() map[string]string {
	labels := map[string]string{}
	maps.Copy(labels, a.cfg.Labels)
	labels[labelHost] = a.identity.HostID
	return labels
}

func httpLabels(labels map[string]string, h *hostproto.HttpServing) {
	if h == nil {
		return
	}
	labels[labelHTTPKind] = h.GetKind().String()
	labels[labelHTTPConcurrency] = strconv.Itoa(int(h.GetConcurrency()))
}

func httpFromLabels(labels map[string]string) *hostproto.HttpServing {
	kind, ok := hostproto.HttpKind_value[labels[labelHTTPKind]]
	if !ok {
		return nil
	}
	concurrency, _ := strconv.ParseInt(labels[labelHTTPConcurrency], 10, 32)
	return &hostproto.HttpServing{
		Kind:        hostproto.HttpKind(kind),
		Concurrency: int32(max(1, concurrency)),
	}
}

const pidsLimit = 4096

const hostUserNamespace containertypes.UsernsMode = "host"

const (
	// relinkWait outlasts the longest a supervisor waits between attempts
	// to link to the agent.
	relinkWait = 3 * time.Second
	relinkPoll = 10 * time.Millisecond
)

const (
	runtimeRunc        = "runc"
	runtimeRunsc       = "runsc"
	runtimeRunscDocker = "runsc-docker"
)

func (a *Agent) ociRuntimeOf(c *container) string {
	if c.docker && a.cfg.OCIRuntime == runtimeRunsc {
		return runtimeRunscDocker
	}
	return a.cfg.OCIRuntime
}

func (a *Agent) createAndStart(ctx context.Context, c *container, spec *hostproto.StartContainer, runtime, slice string, binds []mount.Mount, gpus []string, restore *restorePoint) error {
	env := make([]string, 0, len(spec.GetEnvironment())+len(spec.GetSecrets())+8)
	for _, key := range slices.Sorted(maps.Keys(spec.GetEnvironment())) {
		env = append(env, key+"="+spec.GetEnvironment()[key])
	}
	for _, key := range slices.Sorted(maps.Keys(spec.GetSecrets())) {
		env = append(env, key+"="+spec.GetSecrets()[key])
	}
	if runtime != "" {
		env = append(env, "PYTHONPATH="+containerRuntimeDir)
	}
	env = append(env,
		"PYTHONUNBUFFERED=1",
		supervisor.SocketEnv+"="+containerLinkDir+"/"+linkSocketName,
		supervisor.APISocketEnv+"="+containerAPISocket,
		"LAZYCLOUD_WORKSPACE="+spec.GetWorkspace(),
		"WORKSPACE_NAME="+spec.GetWorkspace(),
		"CONTAINER_ID="+c.id,
	)
	cacheMounts, cacheEnv := a.volumes.cacheLibrary(spec)
	env = append(env, cacheEnv...)
	runtimeLabel, err := json.Marshal(c.runtime)
	if err != nil {
		return fmt.Errorf("encode runtime label: %w", err)
	}
	labels := a.hostLabels()
	labels[labelContainer] = c.id
	labels[labelHandler] = c.handler
	labels[labelSlots] = strconv.Itoa(c.attempts.slots)
	httpLabels(labels, c.http)
	labels[labelAdmits] = strconv.FormatBool(c.admits)
	if err := c.podLabels(labels); err != nil {
		return err
	}
	labels[labelRuntime] = string(runtimeLabel)
	if len(c.storage) > 0 {
		labels[labelStorage] = strings.Join(c.storage.endpoints(), ",")
	}
	if len(gpus) > 0 {
		labels[labelGPUs] = strings.Join(gpus, ",")
	}

	mounts := []mount.Mount{
		{Type: mount.TypeBind, Source: a.cfg.SupervisorPath, Target: containerSupervisor, ReadOnly: true},
		{Type: mount.TypeBind, Source: c.linkDir(), Target: containerLinkDir},
		{Type: mount.TypeTmpfs, Target: containerAPIDir, TmpfsOptions: &mount.TmpfsOptions{SizeBytes: 1 << 20, Mode: 0o1777}},
	}
	if runtime != "" {
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: runtime, Target: containerRuntimeDir, ReadOnly: true})
	}
	mounts = append(mounts, cacheMounts...)
	workingDir, user := containerWorkspace, ""
	var capAdd, securityOpt []string
	capDrop := []string{"NET_RAW"}
	database := spec.GetPod().GetDatabase()
	if database {
		identity, err := c.databaseIdentity(spec.GetPod().GetDatabaseNode())
		if err != nil {
			return err
		}
		mounts = append(mounts, identity...)
		mounts = append(mounts, mount.Mount{Type: mount.TypeTmpfs, Target: "/tmp", TmpfsOptions: &mount.TmpfsOptions{SizeBytes: hostproto.DatabaseTmpBytes, Mode: 0o1777}})
		covers, err := a.databaseImageVolumes(ctx, spec.GetImage(), append(slices.Clone(mounts), binds...))
		if err != nil {
			return err
		}
		mounts = append(mounts, covers...)
		capDrop, capAdd = []string{"ALL"}, hostproto.DatabaseCapabilities()
		securityOpt = append(securityOpt, "no-new-privileges")
	}
	if spec.GetPod().GetDevbox() {
		// The supervisor binds the system directories into the root disk
		// and switches into it, which takes root and CAP_SYS_ADMIN, and an
		// AppArmor profile that allows mounts.
		workingDir, user = "/", "0"
		capAdd = append(capAdd, "SYS_ADMIN")
		securityOpt = append(securityOpt, "apparmor=unconfined")
	}
	withWorkspace := func(held bool) []mount.Mount {
		all := slices.Clone(mounts)
		if held {
			all = append(all, mount.Mount{Type: mount.TypeBind, Source: c.workspaceDir(), Target: containerWorkspace})
		}
		return append(all, binds...)
	}
	privileged := false
	if c.holdsRawSockets() {
		capDrop = nil
		// A Docker daemon needs mounts, cgroups and device nodes. Under
		// runsc every capability stays inside the sandbox kernel; gVisor
		// cannot start a privileged container. Under runc only a privileged
		// container has them, which gives the workload the host kernel's
		// full privilege, so prepare refuses it unless the operator allowed
		// it.
		user = "0"
		if a.cfg.OCIRuntime == runtimeRunsc {
			capAdd = []string{"ALL"}
		} else {
			privileged = true
		}
	}
	resources := containerResources(spec.GetResources(), a.capacity, a.topology, pidsLimit, gpus)
	resources.CgroupParent = slice
	if database {
		withoutSwap(&resources)
	}
	if limit := spec.GetBlockVolume().GetIoMax(); limit != nil && c.blockDevice != "" {
		limitIO(&resources, c.blockDevice, limit)
	}
	options := client.ContainerCreateOptions{
		Name: c.dockerName(),
		Config: &containertypes.Config{
			Image:      spec.GetImage(),
			Entrypoint: []string{containerSupervisor},
			Cmd:        []string{},
			Env:        env,
			Labels:     labels,
			WorkingDir: workingDir,
			User:       user,
			// The supervisor runs everything an image runs. Docker would
			// run an image's health check beside it, from the moment the
			// container starts.
			Healthcheck: &containertypes.HealthConfig{Test: []string{"NONE"}},
		},
		HostConfig: &containertypes.HostConfig{
			NetworkMode:    networkMode(c),
			ExtraHosts:     extraHosts(c),
			Runtime:        a.ociRuntimeOf(c),
			Privileged:     privileged,
			CapAdd:         capAdd,
			CapDrop:        capDrop,
			SecurityOpt:    securityOpt,
			ReadonlyRootfs: database,
			Mounts:         withWorkspace(mountsWorkspace(spec)),
			Resources:      resources,
			StorageOpt:     a.diskLimit(spec.GetResources()),
		},
	}
	restoring := options
	if restore != nil && restore.hostWorkspace(spec) != mountsWorkspace(spec) {
		// The snapshot's container had other mounts than a container of
		// this start has, and restores only into its own.
		if err := os.MkdirAll(c.workspaceDir(), 0o755); err != nil {
			return fmt.Errorf("create workspace: %w", err)
		}
		host := *options.HostConfig
		host.Mounts = withWorkspace(restore.hostWorkspace(spec))
		restoring.HostConfig = &host
	}
	id, err := a.createContainer(ctx, c.dockerName(), restoring)
	if err != nil {
		return err
	}
	if restore != nil {
		err := a.restoreInto(ctx, id, restore)
		if err == nil {
			c.log.Info("container restored from a snapshot", "snapshot_id", restore.snapshot)
			return nil
		}
		if !restore.automatic {
			return fmt.Errorf("restore snapshot %s: %w", restore.snapshot, err)
		}
		c.coldStart(restore.snapshot, err)
		if err := a.removeContainer(ctx, c.dockerName()); err != nil {
			return err
		}
		if _, err := a.createContainer(ctx, c.dockerName(), options); err != nil {
			return err
		}
	}
	return a.startDocker(ctx, c.dockerName(), client.ContainerStartOptions{})
}

func (a *Agent) createContainer(ctx context.Context, name string, options client.ContainerCreateOptions) (string, error) {
	created, err := a.docker.ContainerCreate(ctx, options)
	if cerrdefs.IsConflict(err) {
		if err := a.removeContainer(ctx, name); err != nil {
			return "", err
		}
		created, err = a.docker.ContainerCreate(ctx, options)
	}
	if err != nil {
		return "", fmt.Errorf("create container: %w", err)
	}
	return created.ID, nil
}

func (a *Agent) startDocker(ctx context.Context, name string, options client.ContainerStartOptions) error {
	if _, err := a.docker.ContainerStart(ctx, name, options); err != nil {
		return fmt.Errorf("start container: %w", err)
	}
	return nil
}

func (a *Agent) waitNotRunning(ctx context.Context, name string) error {
	wait := a.docker.ContainerWait(ctx, name, client.ContainerWaitOptions{Condition: containertypes.WaitConditionNotRunning})
	select {
	case <-wait.Result:
		return nil
	case err := <-wait.Error:
		if cerrdefs.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("wait for container: %w", err)
	}
}

func (a *Agent) exitState(ctx context.Context, name string) (*containertypes.State, error) {
	inspect, err := a.docker.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("inspect exited container: %w", err)
	}
	if inspect.Container.State == nil {
		return nil, fmt.Errorf("container %s has no state", name)
	}
	return inspect.Container.State, nil
}

func (a *Agent) stopDocker(ctx context.Context, name string, killAfterSeconds int) error {
	if _, err := a.docker.ContainerStop(ctx, name, client.ContainerStopOptions{Timeout: &killAfterSeconds}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("stop container: %w", err)
	}
	return nil
}

func (a *Agent) removeContainer(ctx context.Context, name string) error {
	if _, err := a.docker.ContainerRemove(ctx, name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove container: %w", err)
	}
	return nil
}

func (a *Agent) hostContainers(ctx context.Context, all bool) ([]containertypes.Summary, error) {
	list, err := a.docker.ContainerList(ctx, client.ContainerListOptions{
		All:     all,
		Filters: client.Filters{}.Add("label", labelHost+"="+a.identity.HostID),
	})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	return list.Items, nil
}

func (a *Agent) adopt(ctx context.Context) ([]*container, error) {
	list, err := a.hostContainers(ctx, true)
	if err != nil {
		return nil, err
	}
	var holders []containertypes.Summary
	var adopted []*container
	var attached sync.WaitGroup
	for _, summary := range list {
		switch summary.Labels[hostproto.KindLabel] {
		case hostproto.MountKind:
			continue
		case kindHolder:
			holders = append(holders, summary)
			continue
		case kindNetfilter:
			if err := a.removeContainer(ctx, summary.ID); err != nil {
				return nil, err
			}
			continue
		}
		id := summary.Labels[labelContainer]
		if _, err := uuid.Parse(id); err != nil {
			continue
		}
		slots, _ := strconv.Atoi(summary.Labels[labelSlots])
		if summary.State == containertypes.StateRunning {
			c := a.newContainer(id, summary.Labels[labelHandler], slots, httpFromLabels(summary.Labels), hostproto.ContainerPhase_CONTAINER_PHASE_STARTING)
			c.admits = summary.Labels[labelAdmits] == "true"
			if err := json.Unmarshal([]byte(summary.Labels[labelRuntime]), &c.runtime); err != nil {
				c.log.Warn("container has no readable runtime label", "error", err)
			}
			if err := c.podFromLabels(summary.Labels); err != nil {
				c.log.Error("container has no readable pod configuration", "error", err)
			}
			if endpoints := summary.Labels[labelStorage]; endpoints != "" {
				if c.storage, err = parseStorageForwards(strings.Split(endpoints, ",")); err != nil {
					c.log.Error("the container reaches the platform's storage through no forward", "error", err)
				}
			}
			l, err := c.listenLink(ctx)
			if err != nil {
				return nil, err
			}
			c.link, c.started = l, true
			a.gpus.hold(c.id, parseGPULabel(summary.Labels[labelGPUs]))
			disks, err := a.loadLeases(c.id)
			if err != nil {
				c.log.Error("reading disk leases failed", "error", err)
			}
			c.disks.disks = disks
			if len(disks) > 0 {
				a.goOwned(func(context.Context) { c.publishLoop(c.work) }) //nolint:contextcheck // Publishing lasts as long as the container's work.
			}
			c.adoptBlockVolume()
			l.serve()
			c.resumeNetwork()
			adopted = append(adopted, c)
			c.watchUsage(ctx)
			a.track(c)
			attached.Add(1)
			a.goOwned(func(context.Context) {
				defer attached.Done()
				c.keepAdopted(c.work, func(ctx context.Context) error { return a.pods.attach(ctx, c) }) //nolint:contextcheck // attaching lasts as long as the container's work
			})
			a.goOwned(c.watch)
			continue
		}
		c := a.newContainer(id, summary.Labels[labelHandler], slots, httpFromLabels(summary.Labels), hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
		c.holdExitForBlockVolume()
		c.checkpointable = summary.Labels[labelCheckpointable] == "true"
		c.exitedAt = time.Now()
		c.exit = &hostproto.ContainerExit{Reason: hostproto.ExitReason_EXIT_REASON_CRASHED, Message: "exited while the agent was away"}
		if summary.State == containertypes.StateCreated {
			c.exit = &hostproto.ContainerExit{Reason: hostproto.ExitReason_EXIT_REASON_START_FAILED, Message: "the agent restarted before the container started"}
		} else if state, err := a.exitState(ctx, c.dockerName()); err == nil {
			c.exit.ExitCode = arith.ClampInt32(state.ExitCode)
			if state.OOMKilled {
				c.exit.Reason = hostproto.ExitReason_EXIT_REASON_OUT_OF_MEMORY
			}
		}
		a.track(c)
	}
	a.goOwned(func(ctx context.Context) {
		var held sync.WaitGroup
		for _, c := range adopted {
			held.Go(func() { c.keepAdopted(c.work, c.reapplyFilter) })
		}
		held.Wait()
		if ctx.Err() != nil {
			return
		}
		close(a.pods.adoptedHeld)
		// A stale table is all that keeps an adopted container from the
		// host until this agent's own holds it, so it stays until each
		// one is attached or has exited.
		attached.Wait()
		if a.pods.filter == nil || ctx.Err() != nil {
			return
		}
		if err := removeStaleTables(); err != nil {
			a.log.Error("the bridge tables of agents that are gone remain", "error", err)
		}
	})
	for _, h := range holders {
		if a.lookup(h.Labels[labelContainer]) == nil {
			if err := a.removeContainer(ctx, h.ID); err != nil {
				return nil, err
			}
		}
	}
	if err := a.volumes.adopt(ctx, list); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(a.cfg.StateDir, "containers"))
	if err != nil {
		return nil, fmt.Errorf("list container directories: %w", err)
	}
	for _, entry := range entries {
		if a.lookup(entry.Name()) == nil {
			_ = os.RemoveAll(filepath.Join(a.cfg.StateDir, "containers", entry.Name()))
		}
	}
	return adopted, nil
}

// awaitRelinked returns once every adopted container's supervisor has linked
// again and said whether it serves, or after relinkWait. Until then a
// request for one would be refused although the server holds it ready; held
// back, the request waits at the edge for this agent's streams instead.
func awaitRelinked(ctx context.Context, adopted []*container) {
	ctx, cancel := context.WithTimeout(ctx, relinkWait)
	defer cancel()
	for slices.ContainsFunc(adopted, (*container).relinking) && hostproto.Sleep(ctx, relinkPoll) {
	}
}

// A container on its holder's network has the holder's hosts file.
func extraHosts(c *container) []string {
	if c.checkpointable {
		return nil
	}
	return c.storage.hosts()
}

func networkMode(c *container) containertypes.NetworkMode {
	if c.checkpointable {
		return containertypes.NetworkMode("container:" + c.holderName())
	}
	return ""
}

func withoutSwap(r *containertypes.Resources) { r.MemorySwap = r.Memory }

func limitIO(r *containertypes.Resources, device string, limit *hostproto.IOMax) {
	throttle := func(rate int64) []*blkiodev.ThrottleDevice {
		if rate <= 0 {
			return nil
		}
		return []*blkiodev.ThrottleDevice{{Path: device, Rate: uint64(rate)}}
	}
	r.BlkioDeviceReadIOps, r.BlkioDeviceWriteIOps = throttle(limit.GetIops()), throttle(limit.GetIops())
	r.BlkioDeviceReadBps, r.BlkioDeviceWriteBps = throttle(limit.GetBytesPerSecond()), throttle(limit.GetBytesPerSecond())
}

func containerResources(r *hostproto.Resources, host *hostproto.Capacity, topology cpu.Topology, pids int64, gpus []string) containertypes.Resources {
	cpuLimit := cpu.Millis(r.GetCpuLimitMillis())
	if hostCPU := cpu.Millis(host.GetCpuMillis()); cpuLimit <= 0 || cpuLimit > hostCPU {
		cpuLimit = hostCPU
	}
	reservation := cpu.Millis(r.GetCpuMillis())
	reserved, ceiling := topology.VCPUs(reservation), topology.VCPUs(max(cpuLimit, reservation))
	memory := r.GetMemoryBytes() - r.GetMountReserveBytes()
	memoryLimit := max(r.GetMemoryLimitBytes(), memory)
	return containertypes.Resources{
		CPUShares:         max(int64(reserved)*1024/1000, 2),
		NanoCPUs:          int64(ceiling) * 1_000_000,
		MemoryReservation: memory,
		Memory:            memoryLimit,
		MemorySwap:        memoryLimit + memory,
		PidsLimit:         &pids,
		DeviceRequests:    gpuRequest(gpus),
	}
}
