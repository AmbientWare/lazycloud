// Command scheduler runs execution planning, placement, recovery, email
// delivery, workspace deletion and the compute fleet against PostgreSQL. Replicas are safe to
// run together: advisory locks serialize the planner and the placer, a
// replica that finds a lock held skips the pass, and email and deletion
// steps are claimed or idempotent. Every replica runs passes when a
// notification wakes it; only the elected leader also runs them on timers,
// and while nothing is live its quiet loops wait for a wake or a slow safety
// tick, so idle cost stays flat as replicas are added.
//
// With LAZYCLOUD_HEALTH_ADDR set it serves /healthz, failing when a loop
// stops finishing passes, and /readyz, true once every loop finished one. On
// SIGTERM loops stop; a pass in flight is cancelled, its transaction rolls
// back and another replica or the next start repeats it.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/AmbientWare/lazycloud/internal/callbacks"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/notifications"
	"github.com/AmbientWare/lazycloud/internal/observability"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/schedules"
	"github.com/AmbientWare/lazycloud/internal/scheduling"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const leaderLock = "scheduler_leader"

type ticks struct {
	tick, safety, leaderCheck time.Duration
	// contendedRetry reruns a pass that found its lock held: the holder's
	// PostgreSQL snapshot may predate this replica's commit.
	contendedRetry                                         time.Duration
	hostLoss, buildRecovery, sweep, layerSweep, purge      time.Duration
	fleet, guard, connections, networks, quotas, reconcile time.Duration
	spendAlerts, rollup, email, housekeeping, deletion     time.Duration
	metering, payments, retention                          time.Duration
}

func productionTicks() ticks {
	return ticks{
		tick: time.Second, safety: 30 * time.Second, leaderCheck: 10 * time.Second, contendedRetry: 100 * time.Millisecond,
		hostLoss: 5 * time.Second, buildRecovery: 10 * time.Second, sweep: 30 * time.Second, layerSweep: 10 * time.Minute,
		purge: time.Minute, fleet: 5 * time.Second, guard: 10 * time.Second, connections: time.Second, networks: 15 * time.Second, quotas: 15 * time.Second, reconcile: time.Minute, spendAlerts: time.Minute, rollup: 30 * time.Second,
		email: 5 * time.Second, housekeeping: time.Minute, deletion: 2 * time.Second,
		metering: 15 * time.Second, payments: 5 * time.Second, retention: time.Minute,
	}
}

func (t ticks) validate() error {
	for _, tick := range []struct {
		name string
		d    time.Duration
	}{
		{"tick", t.tick}, {"safety", t.safety}, {"leader check", t.leaderCheck}, {"contended retry", t.contendedRetry},
		{"host loss", t.hostLoss}, {"build recovery", t.buildRecovery}, {"sweep", t.sweep}, {"layer sweep", t.layerSweep},
		{"purge", t.purge}, {"fleet", t.fleet}, {"fleet guard", t.guard}, {"connections", t.connections}, {"networks", t.networks}, {"quotas", t.quotas}, {"reconcile", t.reconcile}, {"spend alerts", t.spendAlerts}, {"rollup", t.rollup},
		{"email", t.email}, {"housekeeping", t.housekeeping}, {"deletion", t.deletion},
		{"metering", t.metering}, {"payments", t.payments}, {"retention", t.retention},
	} {
		if tick.d <= 0 {
			return fmt.Errorf("scheduler: the %s tick must be positive, not %s", tick.name, tick.d)
		}
	}
	return nil
}

// version is stamped by the image build with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	logger, err := telemetry.LoggerFromEnv("scheduler", telemetry.LogJSON)
	if err != nil {
		fmt.Fprintln(os.Stderr, "scheduler:", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err = run(ctx, logger, productionTicks())
	stop()
	if err != nil {
		logger.Error("scheduler stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, logger *slog.Logger, t ticks) error {
	if err := t.validate(); err != nil {
		return err
	}
	pool, session, closePools, err := database.OpenMigrated(ctx, os.Getenv("LAZYCLOUD_DATABASE_URL"), os.Getenv("LAZYCLOUD_DATABASE_SESSION_URL"))
	if err != nil {
		return err
	}
	defer closePools()
	tel, err := telemetry.StartFromEnv(ctx, "scheduler", "")
	if err != nil {
		return err
	}
	defer func() { _ = tel.Shutdown(context.WithoutCancel(ctx)) }()
	tel.RegisterPool(pool)
	timed := newPassTimer(tel)
	p := newPace(t)
	beats := newHeartbeats(p.isLeading)
	obs := observability.NewObservability(pool, nil, logger)

	fleet, err := compute.LoadFleet(ctx, os.Getenv)
	if err != nil {
		return err
	}
	objectStore, err := storage.ConfigFromEnv(fleet)
	if err != nil {
		return err
	}
	exec := execution.NewExecution(pool)
	sched := scheduling.NewScheduling(pool, exec, logger)
	computeConfig := compute.Config{
		InstallURL: strings.TrimRight(os.Getenv("LAZYCLOUD_INSTALL_URL"), "/"), ServerAddress: os.Getenv("LAZYCLOUD_AGENT_SERVER_ADDR"), Fleet: fleet, SessionPool: session,
		ServerPlaintext: false,
	}
	if version != "dev" {
		computeConfig.ServedRelease = version
	}
	if err := computeConfig.CheckFleet(); err != nil {
		return err
	}
	comp := compute.NewCompute(pool, exec, computeConfig)
	store := storage.NewStorage(pool, objectStore, comp)
	exec.RemoveArchive = store.DeleteSnapshot
	keyFile := os.Getenv("LAZYCLOUD_SECRETS_KEY_FILE")
	if keyFile == "" {
		return errors.New("LAZYCLOUD_SECRETS_KEY_FILE is required: callbacks are signed with workspace secrets")
	}
	masterKey, err := secrets.LoadFileKey(keyFile)
	if err != nil {
		return err
	}
	crons := schedules.NewSchedules(pool, exec)
	vault := secrets.NewSecrets(pool, masterKey)
	callbackConfig := callbacks.DefaultCallbackConfig()
	callbackConfig.AllowPrivateTargets = os.Getenv("LAZYCLOUD_CALLBACK_ALLOW_PRIVATE") == "1"
	deliverer, err := callbacks.NewCallbacks(pool, vault, callbackConfig, logger)
	if err != nil {
		return err
	}
	buildCPU, err := cpu.ParseCores(cmp.Or(os.Getenv("LAZYCLOUD_BUILD_CPU"), "4"))
	if err != nil {
		return fmt.Errorf("LAZYCLOUD_BUILD_CPU: %w", err)
	}
	imageConfig := images.ConfigFromEnv()
	imageConfig.BuildCPU = buildCPU
	imageConfig.PlatformTransferBackoff = images.PlatformTransferBackoff
	if err := imageConfig.LoadRegistryAuth(ctx); err != nil {
		return err
	}
	im, err := images.NewImages(pool, exec, vault, store, imageConfig)
	if err != nil {
		return err
	}
	listener := database.NewListener(session, logger, database.ChannelExecution, database.ChannelImageBuild,
		notifications.Channel, identity.ChannelWorkspace, compute.ChannelCompute, schedules.Channel, database.ChannelCallback,
		database.ChannelBlockVolume, databases.Channel)
	fleetWake, cancelFleetWake := listener.Subscribe(compute.ChannelCompute, "")
	defer cancelFleetWake()
	launchWake, cancelLaunchWake := listener.Subscribe(compute.ChannelCompute, "")
	defer cancelLaunchWake()
	connectionWake, cancelConnectionWake := listener.Subscribe(compute.ChannelCompute, "")
	defer cancelConnectionWake()
	hostWatchWake, cancelHostWatchWake := listener.Subscribe(compute.ChannelCompute, "")
	defer cancelHostWatchWake()
	capacityWake, cancelCapacityWake := listener.Subscribe(database.ChannelExecution, "")
	defer cancelCapacityWake()
	capacityFleetWake, cancelCapacityFleetWake := listener.Subscribe(compute.ChannelCompute, "")
	defer cancelCapacityFleetWake()
	buildWake, cancelBuildWake := listener.Subscribe(database.ChannelImageBuild, "")
	defer cancelBuildWake()
	bill := newBilling(pool, session, logger)
	managed := databases.NewDatabases(pool, store, comp, exec, vault, databases.DefaultConfig())
	accounts, cancelAccounts := newAccountLoops(pool, exec, im, store, bill, managed, listener, logger)
	defer cancelAccounts()
	blockVolumes, cancelBlockVolumes := newBlockVolumeLoops(store, session, listener, logger)
	defer cancelBlockVolumes()
	databaseLoops, cancelDatabaseLoops := newDatabaseLoops(managed, listener, p.isLeading, logger)
	defer cancelDatabaseLoops()
	planWake, cancelPlanWake := listener.Subscribe(database.ChannelExecution, "")
	defer cancelPlanWake()
	placeWake, cancelPlaceWake := listener.Subscribe(database.ChannelExecution, "")
	defer cancelPlaceWake()
	liveWake, cancelLiveWake := listener.Subscribe(database.ChannelExecution, "")
	defer cancelLiveWake()
	schedulesWake, cancelSchedulesWake := listener.Subscribe(schedules.Channel, "")
	defer cancelSchedulesWake()
	callbacksWake, cancelCallbacksWake := listener.Subscribe(database.ChannelCallback, "")
	defer cancelCallbacksWake()
	placeNow := make(chan struct{}, 1)

	var healthListener net.Listener
	if addr := os.Getenv("LAZYCLOUD_HEALTH_ADDR"); addr != "" {
		var lc net.ListenConfig
		if healthListener, err = lc.Listen(ctx, "tcp", addr); err != nil {
			return fmt.Errorf("listen on %s: %w", addr, err)
		}
		logger.InfoContext(ctx, "serving health", "addr", healthListener.Addr().String())
	}

	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error { return listener.Run(ctx) })
	leading := func(leading bool) {
		if leading {
			beats.rebase(time.Now())
			logger.InfoContext(ctx, "leading timed passes")
		}
		p.lead(ctx, leading, exec.HasLiveWork, logger)
	}
	group.Go(func() error {
		return database.Lead(ctx, session, leaderLock, t.leaderCheck, database.DefaultLeadRetry, leading, logger)
	})
	group.Go(func() error { return p.watch(ctx, exec.HasLiveWork, liveWake, logger) })
	group.Go(func() error { return tel.ServeMetrics(ctx, logger) })
	var planRetryAt, hostWatchedAt time.Time
	var fleetRerunAt, launchRerunAt *time.Time
	loops := []loop{
		{name: "metrics_rollup", cadence: cadence{every: t.rollup}, watch: tracked, pass: func(ctx context.Context) bool {
			result, err := obs.RollUp(ctx)
			if err != nil {
				logger.ErrorContext(ctx, "metrics rollup pass", "error", err)
			}
			return result.Behind
		}},
		{
			name: "plan", watch: tracked, wake: planWake,
			cadence: cadence{every: t.tick, quiet: true, due: func(context.Context) (time.Time, bool, error) { return planRetryAt, !planRetryAt.IsZero(), nil }},
			pass: func(ctx context.Context) bool {
				planRetryAt = time.Time{}
				skipped, created := false, 0
				for _, planner := range []struct {
					what string
					plan func(context.Context, *slog.Logger) (execution.PlanResult, error)
				}{{"planning pass", exec.Plan}, {"serving planning pass", exec.PlanServing}, {"pod planning pass", exec.PlanPods}} {
					result, err := planner.plan(ctx, logger)
					if err != nil {
						logger.ErrorContext(ctx, planner.what, "error", err)
					}
					skipped, created = skipped || result.Skipped, created+result.Created
					planRetryAt = pick.EarlierSet(planRetryAt, result.RetryAt)
				}
				if created > 0 {
					p.setLive(true)
					select {
					case placeNow <- struct{}{}:
					default:
					}
				}
				return skipped
			},
		},
		{name: "place", cadence: cadence{every: t.tick, quiet: true}, wake: placeWake, also: placeNow, watch: tracked, pass: func(ctx context.Context) bool {
			result, err := sched.Place(ctx)
			if err != nil {
				logger.ErrorContext(ctx, "placement pass", "error", err)
			}
			return result.Skipped
		}},
		{name: "workloads", cadence: cadence{every: t.tick, quiet: true}, watch: tracked, pass: steps(logger,
			step{what: "idle instance pass", do: exec.StopIdle},
			step{what: "snapshot pass", do: exec.TakeAutomaticSnapshots})},
		{name: "deadlines", cadence: cadence{every: t.tick, quiet: true}, watch: tracked, pass: steps(logger,
			step{what: "attempt deadline pass", do: exec.TimeOutAttempts},
			step{what: "start deadline pass", do: exec.TimeOutStarts})},
		{name: "schedules", cadence: cadence{every: t.tick, quiet: true, due: crons.NextFire}, wake: schedulesWake, watch: tracked,
			pass: steps(logger, step{what: "schedule pass", do: crons.Fire})},
		{name: "callbacks", cadence: cadence{every: t.tick, quiet: true, due: deliverer.NextDue}, wake: callbacksWake, watch: tracked,
			pass: steps(logger, step{what: "callback pass", do: discardNoLogger(deliverer.Deliver)})},
		{name: "callback_purge", cadence: cadence{every: t.purge}, watch: tracked, pass: steps(logger,
			step{what: "callback purge", do: func(ctx context.Context, _ *slog.Logger) error { return deliverer.Purge(ctx) }})},
		{name: "host_loss", cadence: cadence{every: t.hostLoss}, watch: tracked,
			pass: steps(logger, step{what: "host loss pass", do: exec.ReleaseLostHosts})},
		ledByLeader(loop{name: "host_watch", watch: timedOnly, wake: hostWatchWake, cadence: cadence{every: t.hostLoss}},
			p.isLeading, logger, "host watch pass", func(ctx context.Context, logger *slog.Logger) (*time.Time, error) {
				if next := hostWatchedAt.Add(t.tick); time.Now().Before(next) {
					return &next, nil
				}
				result, err := comp.WatchHosts(ctx, logger)
				hostWatchedAt = time.Now()
				return pick.NilIfZero(result.Again), err
			}),
		{
			name: "fleet_plan", watch: timedOnly, wake: capacityWake, also: capacityFleetWake,
			cadence: cadence{every: t.fleet, rerun: func() *time.Time { return fleetRerunAt }},
			pass: func(ctx context.Context) bool {
				result, err := comp.Plan(ctx, logger)
				if err != nil {
					logger.ErrorContext(ctx, "fleet planning pass", "error", err)
				}
				fleetRerunAt = nil
				if result.BatchWait > 0 {
					fleetRerunAt = new(time.Now().Add(result.BatchWait))
				}
				return result.Skipped
			},
		},
		{
			name: "fleet_launch", watch: timedOnly, wake: launchWake,
			cadence: cadence{every: t.fleet, rerun: func() *time.Time { return launchRerunAt }},
			pass: steps(logger, step{what: "launch pass", do: func(ctx context.Context, logger *slog.Logger) error {
				result, err := comp.Launch(ctx, logger)
				launchRerunAt = nil
				if result.RetryAfter > 0 {
					launchRerunAt = new(time.Now().Add(result.RetryAfter))
				}
				return err
			}}),
		},
		{name: "fleet_hosts", cadence: cadence{every: t.fleet}, wake: fleetWake, watch: timedOnly, pass: steps(logger,
			step{what: "reserve actuator pass", do: discard(comp.Actuate)},
			step{what: "retire pass", do: comp.Retire},
			step{what: "preempt pass", do: discard(comp.Preempt)})},
		{name: "connections", cadence: cadence{every: t.connections}, wake: connectionWake, watch: timedOnly,
			pass: steps(logger, step{what: "connection pass", do: discard(comp.AdvanceConnections)})},
		{name: "fleet_networks", cadence: cadence{every: t.networks}, watch: timedOnly,
			pass: steps(logger, step{what: "fleet networks incomplete", warn: true, do: comp.EnsureNetworks})},
		{name: "spot_prices", cadence: cadence{every: compute.SpotPriceInterval}, watch: tracked,
			pass: steps(logger, step{what: "spot price refresh incomplete", warn: true, do: discard(comp.RefreshSpotPrices)})},
		{name: "ec2_quotas", cadence: cadence{every: t.quotas}, watch: timedOnly,
			pass: steps(logger, step{what: "ec2 quota refresh incomplete", warn: true, do: discard(comp.RefreshQuotas)})},
		{name: "zone_offerings", cadence: cadence{every: compute.ZoneOfferingInterval}, watch: tracked,
			pass: steps(logger, step{what: "zone offering refresh incomplete", warn: true, do: discard(comp.RefreshZoneOfferings)})},
		{name: "reconcile", cadence: cadence{every: t.reconcile}, pass: steps(logger, step{what: "reconcile pass", do: comp.Reconcile})},
		{name: "spend_alerts", cadence: cadence{every: t.spendAlerts}, watch: tracked, pass: steps(logger,
			step{what: "spend alert pass", do: func(ctx context.Context, _ *slog.Logger) error {
				spend, err := comp.FleetSpend(ctx)
				if err != nil {
					return err
				}
				return accounts.notifications.AlertSpend(ctx, spend.HourlyMicros(), spend.WindowMicros)
			}})},
		{name: "fleet_guard", cadence: cadence{every: t.guard}, watch: tracked, pass: steps(logger,
			step{what: "fleet guard pass", do: func(ctx context.Context, logger *slog.Logger) error {
				stopped, err := comp.GuardFleet(ctx)
				if !stopped {
					return err
				}
				containers, stopErr := exec.StopFleetWork(ctx)
				if containers > 0 {
					logger.WarnContext(ctx, "stopped containers while the platform is stopped", "count", containers)
				}
				return errors.Join(err, stopErr)
			}})},
		{name: "storage_sweep", cadence: cadence{every: t.sweep}, watch: tracked,
			pass: steps(logger, step{what: "storage sweep incomplete", warn: true, do: discard(store.Sweep)},
				step{what: "deleted workload snapshot sweep incomplete", warn: true, do: func(ctx context.Context, _ *slog.Logger) error { return exec.DeleteSnapshotsOfDeletedWorkloads(ctx) }})},
		{name: "image_layer_sweep", cadence: cadence{every: t.layerSweep}, watch: tracked,
			pass: steps(logger, step{what: "image layer sweep incomplete", warn: true, do: im.SweepLayers})},
		{name: "build_recovery", cadence: cadence{every: t.buildRecovery}, wake: buildWake, watch: tracked,
			pass: steps(logger, step{what: "image build recovery pass", do: im.Recover})},
	}
	loops = append(loops, accounts.loops(t)...)
	loops = append(loops, blockVolumes.loops(t)...)
	loops = append(loops, databaseLoops.loops(t)...)
	loops = append(loops, (&billingLoops{billing: bill, execution: exec, storage: store, databases: managed, logger: logger}).loops(t)...)
	for _, l := range loops {
		pass := l.pass
		switch l.watch {
		case tracked:
			pass = beats.track(l.name, l.cadence.every, timed(l.name, pass))
		case timedOnly:
			pass = timed(l.name, pass)
		case unwatched:
		}
		group.Go(func() error { return p.loop(ctx, l.cadence, l.wake, l.also, pass) })
	}
	if healthListener != nil {
		server := &http.Server{Handler: beats.handler(), ReadHeaderTimeout: 5 * time.Second}
		group.Go(func() error {
			if err := server.Serve(healthListener); !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("serve health: %w", err)
			}
			return nil
		})
		group.Go(func() error {
			<-ctx.Done()
			if err := server.Close(); err != nil {
				return fmt.Errorf("close health server: %w", err)
			}
			return nil
		})
	}
	logger.Info("scheduler started", "version", version)
	if err := group.Wait(); err != nil {
		return fmt.Errorf("scheduler loops: %w", err)
	}
	logger.Info("scheduler stopped")
	return nil
}
