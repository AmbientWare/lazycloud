//go:build hostruntime

package agenttest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/snapshots"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/google/nftables"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefstest"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
	"github.com/AmbientWare/lazycloud/internal/supervisor/supervisortest"
)

// Marker is the file that declares a machine one the host suites may reset.
// A suite holds a lock on it while it runs.
const Marker = "/etc/lazycloud-host-test"

const geesefsUnmountSeconds = 10

// Suite is one suite's hold on its machine, from StartSuite to Close.
type Suite struct {
	// GeeseFS is the binary volume mounts run and Supervisor the supervisor
	// built for this run.
	GeeseFS, Supervisor string
	// Dir is the run's scratch directory, which Close removes.
	Dir string

	marker *os.File
}

// StartSuite takes this machine for one run of a suite on a host: it checks
// the machine, resets it and builds the supervisor. repository is the
// checkout's root.
//
// It refuses, before it changes anything, a machine without Marker, one
// another suite is running on, and one where a container no suite started
// runs on a lazily pulled layer. Otherwise it leaves nothing an earlier run
// can pass to this one: no suite container, no build cache, no lazily pulled
// layer, no image on one and no image no container runs, under a
// snapshotter that holds no grant. Other containers and the images they run
// stay, such as the test stack's services.
func StartSuite(ctx context.Context, repository string) (_ *Suite, err error) {
	if os.Geteuid() != 0 {
		return nil, errors.New("the host suites run as root")
	}
	marker, err := lockMarker()
	if err != nil {
		return nil, err
	}
	suite := &Suite{marker: marker}
	defer func() {
		if err != nil {
			err = errors.Join(err, suite.Close())
		}
	}()
	if suite.GeeseFS, err = filepath.Abs(filepath.Join(repository, "bin", "geesefs")); err != nil {
		return nil, fmt.Errorf("resolve the checkout: %w", err)
	}
	if _, err := os.Stat(suite.GeeseFS); err != nil {
		return nil, fmt.Errorf("volume mounts need GeeseFS (deploy/local/fetch-geesefs.sh): %w", err)
	}
	docker, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	defer func() { _ = docker.Close() }()
	info, err := docker.Info(ctx, client.InfoOptions{})
	if err != nil {
		return nil, fmt.Errorf("docker is not reachable: %w", err)
	}
	if info.Info.Driver != layersource.Snapshotter && !slices.Contains(info.Info.SecurityOptions, "name=userns") {
		return nil, fmt.Errorf("docker's storage driver is %q, not the %s snapshotter (deploy/local/install-snapshotter.sh)", info.Info.Driver, layersource.Snapshotter)
	}
	if err := reset(ctx, docker); err != nil {
		return nil, fmt.Errorf("reset this machine: %w", err)
	}
	if suite.Dir, err = os.MkdirTemp("", "lcsuite"); err != nil {
		return nil, fmt.Errorf("create the scratch directory: %w", err)
	}
	if suite.Supervisor, err = supervisortest.Build(ctx, suite.Dir); err != nil {
		return nil, err
	}
	return suite, nil
}

// Close removes the scratch directory and the bridge tables of the suite's
// agents, and lets the next suite have the machine.
func (s *Suite) Close() error {
	var removed error
	if s.Dir != "" {
		removed = os.RemoveAll(s.Dir)
	}
	return errors.Join(removed, removeBridgeTables(), s.marker.Close())
}

// A suite stops an agent while its containers run and then removes the
// containers itself. The agent leaves its tables to keep those containers
// from the host until the next agent takes them, and none follows on a
// machine that is the suite's, so every agent's table is the suite's to
// remove, whichever process the agent ran in.
func removeBridgeTables() error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	const own = "lazycloud-bridge-"
	for _, family := range []nftables.TableFamily{nftables.TableFamilyIPv4, nftables.TableFamilyBridge, nftables.TableFamilyIPv6} {
		tables, err := conn.ListTablesOfFamily(family)
		if err != nil {
			// A kernel without IPv6 has no tables of that family.
			continue
		}
		for _, table := range tables {
			if strings.HasPrefix(table.Name, own) {
				conn.DelTable(table)
			}
		}
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("remove the suite's bridge tables: %w", err)
	}
	return nil
}

func lockMarker() (*os.File, error) {
	marker, err := os.Open(Marker)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("this machine is not marked for the host suites, which delete its build cache and every image no container uses: `sudo touch %s` marks it, as deploy/local/test-vm.sh and CI do", Marker)
	}
	if err != nil {
		return nil, fmt.Errorf("open the host-test marker: %w", err)
	}
	if err := unix.Flock(int(marker.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = marker.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errors.New("another host suite is running on this machine, and each resets it: run them one at a time")
		}
		return nil, fmt.Errorf("lock %s: %w", Marker, err)
	}
	return marker, nil
}

func reset(ctx context.Context, docker *client.Client) error {
	if err := RemoveContainers(ctx, docker, imagefstest.Label); err != nil {
		return err
	}
	ctrd, err := containerd.New(layersource.ContainerdSocket, containerd.WithDefaultNamespace(layersource.DockerNamespace))
	if err != nil {
		return fmt.Errorf("containerd client: %w", err)
	}
	defer func() { _ = ctrd.Close() }()
	if err := refuseStrangers(ctx, docker, ctrd); err != nil {
		return err
	}
	if _, err := docker.BuildCachePrune(ctx, client.BuildCachePruneOptions{All: true}); err != nil {
		return fmt.Errorf("prune the build cache: %w", err)
	}
	if err := removeImages(ctx, docker, ctrd); err != nil {
		return err
	}
	return forgetGrants(ctx)
}

// RemoveContainers removes the containers with label, a key or key=value:
// the workloads, then the volume mounts, each unbound and stopped so that it
// unmounts. It then detaches what is still mounted under dirs.
func RemoveContainers(ctx context.Context, docker *client.Client, label string, dirs ...string) error {
	list, err := docker.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", label)})
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	remove := func(c containertypes.Summary) error {
		_, err := docker.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true})
		if err != nil && !cerrdefs.IsNotFound(err) && !cerrdefs.IsConflict(err) {
			return fmt.Errorf("remove container %s: %w", strings.Join(c.Names, ","), err)
		}
		return nil
	}
	var errs []error
	var mounts []containertypes.Summary
	var binds []string
	for _, c := range list.Items {
		if c.Labels[hostproto.KindLabel] != hostproto.MountKind {
			errs = append(errs, remove(c))
			continue
		}
		mounts = append(mounts, c)
		for _, name := range c.Names {
			binds = append(binds, "/binds/"+strings.TrimPrefix(name, "/")+"/")
		}
	}
	under := func(path string) bool {
		return slices.ContainsFunc(dirs, func(dir string) bool { return strings.HasPrefix(path, dir+"/") })
	}
	// GeeseFS unmounts on SIGTERM, and cannot while its mount is bound
	// elsewhere.
	errs = append(errs, detach(func(path string) bool {
		return slices.ContainsFunc(binds, func(bind string) bool { return strings.Contains(path, bind) }) ||
			under(path) && strings.Contains(path, "/binds/")
	}))
	var stops errgroup.Group
	for _, c := range mounts {
		stops.Go(func() error {
			timeout := geesefsUnmountSeconds
			if _, err := docker.ContainerStop(ctx, c.ID, client.ContainerStopOptions{Timeout: &timeout}); err != nil && !cerrdefs.IsNotFound(err) {
				return fmt.Errorf("stop container %s: %w", strings.Join(c.Names, ","), err)
			}
			return remove(c)
		})
	}
	errs = append(errs, stops.Wait(), detach(under))
	return errors.Join(errs...)
}

func detach(matches func(path string) bool) error {
	table, err := hostproto.ReadMounts()
	if err != nil {
		return err
	}
	var errs []error
	for _, m := range table {
		if !matches(m.Path) {
			continue
		}
		if err := unix.Unmount(m.Path, unix.MNT_DETACH); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
			errs = append(errs, fmt.Errorf("unmount %s: %w", m.Path, err))
		}
	}
	return errors.Join(errs...)
}

func refuseStrangers(ctx context.Context, docker *client.Client, ctrd *containerd.Client) error {
	lazy, err := onLazyLayers(ctx, ctrd)
	if err != nil {
		return err
	}
	list, err := docker.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	var strangers []string
	for _, c := range list.Items {
		// Docker names a container's writable snapshot by the container's ID.
		if _, ok := lazy[c.ID]; ok {
			strangers = append(strangers, strings.TrimPrefix(strings.Join(c.Names, ","), "/"))
		}
	}
	if len(strangers) > 0 {
		return fmt.Errorf("%d containers no host suite started run on lazily pulled layers, which the reset removes; remove them first: %s",
			len(strangers), strings.Join(strangers, ", "))
	}
	return nil
}

// removeImages removes every image on a lazily pulled layer and every image
// no container uses, with the snapshots only they held. A layer an earlier
// run left, however it was pulled, is one this run would find where it
// expects to pull its own.
func removeImages(ctx context.Context, docker *client.Client, ctrd *containerd.Client) error {
	lazy, err := onLazyLayers(ctx, ctrd)
	if err != nil {
		return err
	}
	list, err := docker.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	used := map[string]bool{}
	for _, c := range list.Items {
		used[c.Image], used[c.ImageID] = true, true
	}
	images, err := ctrd.ListImages(ctx)
	if err != nil {
		return fmt.Errorf("list images: %w", err)
	}
	for _, image := range images {
		// An image whose config is not here was never unpacked, so it
		// holds no layer.
		layers, err := image.RootFS(ctx)
		if err != nil && !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("read the layers of image %s: %w", image.Name(), err)
		}
		held := slices.ContainsFunc(identity.ChainIDs(layers), func(chain digest.Digest) bool {
			_, ok := lazy[chain.String()]
			return ok
		})
		if !held && (used[image.Name()] || used[image.Target().Digest.String()]) {
			continue
		}
		if err := ctrd.ImageService().Delete(ctx, image.Name()); err != nil && !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("remove image %s: %w", image.Name(), err)
		}
	}
	if err := releaseLeases(ctx, ctrd, lazy); err != nil {
		return err
	}
	// Deleting a lease synchronously runs the collector before it returns.
	lease, err := ctrd.LeasesService().Create(ctx, leases.WithRandomID())
	if err != nil {
		return fmt.Errorf("create a lease: %w", err)
	}
	if err := ctrd.LeasesService().Delete(ctx, lease, leases.SynchronousDelete); err != nil {
		return fmt.Errorf("collect unreferenced snapshots: %w", err)
	}
	left, err := onLazyLayers(ctx, ctrd)
	if err != nil {
		return err
	}
	if len(left) > 0 {
		names := slices.Sorted(maps.Keys(left))
		return fmt.Errorf("%d snapshots on lazily pulled layers outlived their images and leases: %s",
			len(names), strings.Join(names[:min(len(names), 5)], ", "))
	}
	return nil
}

func releaseLeases(ctx context.Context, ctrd *containerd.Client, lazy map[string]snapshots.Kind) error {
	held, err := ctrd.LeasesService().List(ctx)
	if err != nil {
		return fmt.Errorf("list leases: %w", err)
	}
	for _, lease := range held {
		resources, err := ctrd.LeasesService().ListResources(ctx, lease)
		if cerrdefs.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("list the resources of lease %s: %w", lease.ID, err)
		}
		holdsLazy, holdsActive := false, false
		for _, resource := range resources {
			if resource.Type != "snapshots/"+layersource.Snapshotter {
				continue
			}
			kind, ok := lazy[resource.ID]
			holdsLazy = holdsLazy || ok
			holdsActive = holdsActive || (ok && kind != snapshots.KindCommitted)
		}
		// A lease that holds an active snapshot protects a container's
		// writable layer.
		if !holdsLazy || holdsActive {
			continue
		}
		if err := ctrd.LeasesService().Delete(ctx, lease); err != nil && !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("delete lease %s: %w", lease.ID, err)
		}
	}
	return nil
}

func onLazyLayers(ctx context.Context, ctrd *containerd.Client) (map[string]snapshots.Kind, error) {
	all := map[string]snapshots.Info{}
	err := ctrd.SnapshotService(layersource.Snapshotter).Walk(ctx, func(_ context.Context, info snapshots.Info) error {
		all[info.Name] = info
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
	}
	lazy := map[string]snapshots.Kind{}
	for name, info := range all {
		for at, ok := info, true; ok; at, ok = all[at.Parent] {
			if at.Labels[layersource.LazyLabel] != "" {
				lazy[name] = info.Kind
				break
			}
		}
	}
	return lazy, nil
}

func forgetGrants(ctx context.Context) error {
	if out, err := exec.CommandContext(ctx, "systemctl", "restart", layersource.Unit).CombinedOutput(); err != nil {
		return fmt.Errorf("restart the snapshotter: %w: %s", err, out)
	}
	return nil
}
