package compute

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/awsclient"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	maxLaunchAttempts = 5
	passPools         = 8
	cooldownGrowth    = 4
	rootVolumeGiB     = 100
	cpuImage          = "resolve:ssm:/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64"
	gpuImage          = "resolve:ssm:/aws/service/deeplearning/ami/x86_64/base-oss-nvidia-driver-gpu-amazon-linux-2023/latest/ami-id"
	cpuArm64Image     = "resolve:ssm:/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-arm64"
)

const (
	tagFleet        = "lazycloud:fleet"
	tagHost         = "lazycloud:host-id"
	tagDatabasePool = "lazycloud:database-pool"
)

// Launch starts instances for requested hosts. Each launch is claimed as
// every host action is and runs outside any transaction; RunInstances takes the host id,
// numbered by each refused pool the launch moved past, as its client token,
// so a retry after a lost answer returns the same instance. A refusal for
// capacity, quota or price cools the refused pool and moves the host to the
// next pool that still holds what it was bought for, until one launches
// or every such pool is cooling and the host fails. A rightsize tries only
// its pool. EC2 limits how fast an account may launch in a region, so a
// throttled launch gives up its claim and the next pass asks again.
func (c *Compute) Launch(ctx context.Context, logger *slog.Logger) (LaunchResult, error) {
	if c.config.ServedRelease != "" {
		release, err := c.TargetRelease(ctx)
		switch {
		case errors.Is(err, ErrNotFound):
		case err != nil:
			return LaunchResult{}, err
		case release.Version != c.config.ServedRelease:
			logger.InfoContext(ctx, "launches wait for the served agent release", "target", release.Version, "served", c.config.ServedRelease)
			return LaunchResult{}, nil
		}
	}
	claimed, err := c.claimHosts(ctx, []string{string(PhaseRequested)}, launchesPerPass)
	if err != nil {
		return LaunchResult{}, err
	}
	var launched, throttled atomic.Int64
	var wg sync.WaitGroup
	for _, h := range claimed {
		wg.Go(func() {
			bounded, cancel := context.WithTimeout(ctx, actionLease)
			defer cancel()
			started, err := c.launch(bounded, logger, h)
			switch {
			case awsclient.Throttled(err):
				throttled.Add(1)
				logger.InfoContext(ctx, "launch throttled", "host_id", h.ID, "region", h.Region, "error", err)
				if err := c.queries.RequeueLaunch(ctx, RequeueLaunchParams{ID: h.ID, Token: h.ActionToken}); err != nil {
					logger.ErrorContext(ctx, "requeue launch", "host_id", h.ID, "error", err)
				}
			case err != nil && ctx.Err() == nil:
				logger.ErrorContext(ctx, "launch host", "host_id", h.ID, "error", err)
			}
			if started {
				launched.Add(1)
			}
		})
	}
	wg.Wait()
	result := LaunchResult{Launched: int(launched.Load())}
	if throttled.Load() > 0 {
		result.RetryAfter = throttledRetry
	}
	if err := ctx.Err(); err != nil {
		return result, fmt.Errorf("launch pass: %w", err)
	}
	return result, nil
}

func (c *Compute) launch(ctx context.Context, logger *slog.Logger, h ClaimHostActionsRow) (bool, error) {
	ctx, span := c.hostSpan(ctx, h.ID, "compute.launch", attribute.String("lazycloud.instance_type", h.InstanceType),
		attribute.String("lazycloud.market", pick.Value(h.Market)), attribute.String("lazycloud.region", h.Region))
	started, err := c.launchPools(ctx, logger, h)
	span.SetAttributes(attribute.Bool("lazycloud.started", started))
	telemetry.Fail(span, err)
	return started, err
}

func (c *Compute) launchPools(ctx context.Context, logger *slog.Logger, h ClaimHostActionsRow) (bool, error) {
	var in *OfferInputs
	readInputsOnFirstRefusal := func() error {
		var err error
		if in == nil && h.Market != nil {
			in, err = c.poolInputs(ctx, h)
		}
		return err
	}
	for tried := 1; ; tried++ {
		started, refusal, err := c.launchHost(ctx, logger, h)
		if refusal == nil {
			return started, err
		}
		cool, message := new(refusal.cooldown()), refusal.message()
		if h.Replaces != nil {
			return false, c.failLaunch(ctx, h, refusal.failure(), message, cool)
		}
		if err := readInputsOnFirstRefusal(); err != nil {
			return false, err
		}
		next, ok, err := c.nextPool(ctx, h, in, cool)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, c.failLaunch(ctx, h, refusal.failure(), message, cool)
		}
		passSpent := tried == passPools
		lease := actionLease
		if passSpent {
			lease = 0
		}
		moved, err := c.movePool(ctx, h, next, message, cool, lease)
		if err != nil || !moved {
			return false, err
		}
		logger.InfoContext(ctx, "launch moved to the next pool", "host_id", h.ID,
			"left", h.Region+"/"+h.AvailabilityZone+"/"+h.InstanceType, "left_score", c.poolScore(ctx, logger, h.Market, refusal.zoneID, h.InstanceType),
			"next", next.Key(), "reason", message)
		if passSpent {
			return false, nil
		}
		if in.QuotaUsed != nil {
			in.QuotaUsed[next.Quota] += next.Type.VCPUs()
		}
		h.Region, h.AvailabilityZone, h.InstanceType = next.Region, next.Zone, next.Type.Name
		h.LaunchPools++
	}
}

type poolRefusal struct {
	err    error
	zoneID string
}

func (r *poolRefusal) message() string { return describeAWSError(r.err) }

func (r *poolRefusal) failure() Failure {
	if quotaRefusal(awsCode(r.err)) {
		return FailureUnknown
	}
	return FailureNoCapacity
}

func (r *poolRefusal) cooldown() poolCooldown {
	if quotaRefusal(awsCode(r.err)) {
		return poolCooldown{quota: true}
	}
	return poolCooldown{zoneID: r.zoneID}
}

type poolCooldown struct {
	zoneID string
	quota  bool
}

func (c *Compute) poolInputs(ctx context.Context, h ClaimHostActionsRow) (*OfferInputs, error) {
	r, err := readOffers(ctx, c.queries, DefaultPolicy(), time.Now(), c.fleet.CapacityCooldown)
	if err != nil {
		return nil, err
	}
	acct, err := c.accountOf(ctx, c.queries, h.ConnectionID)
	if err != nil {
		return nil, err
	}
	var hosts []FleetHost
	for _, row := range r.hosts {
		if acct.owns(row.ConnectionID) {
			hosts = append(hosts, fleetHostOf(row, r.now))
		}
	}
	in := r.inputs(c.fleet, acct, hosts)
	in.QuotaUsed = QuotaUse(hosts, FleetCatalog())
	return &in, nil
}

func (c *Compute) nextPool(ctx context.Context, h ClaimHostActionsRow, in *OfferInputs, cool *poolCooldown) (FleetOffer, bool, error) {
	if h.Market == nil {
		return FleetOffer{}, false, nil
	}
	waiters, err := c.queries.HostWaiters(ctx, &h.ID)
	if err != nil {
		return FleetOffer{}, false, fmt.Errorf("read the containers waiting for the host: %w", err)
	}
	cooledByEveryWalk, err := c.queries.PlannerCooldowns(ctx)
	if err != nil {
		return FleetOffer{}, false, fmt.Errorf("read cooldowns: %w", err)
	}
	market := Market(*h.Market)
	in.Cooldowns = offerCooldowns(cooledByEveryWalk, hostOwner(h.ConnectionID))
	if cool != nil {
		refusedHere := OfferCooldown{
			Region: h.Region, ZoneID: cool.zoneID, InstanceType: h.InstanceType, Market: market,
			Until: in.Now.Add(c.fleet.CapacityCooldown), Quota: cool.quota,
		}
		in.Cooldowns = append(in.Cooldowns, refusedHere)
	}
	if t, known := CatalogTypeNamed(h.InstanceType); known && in.QuotaUsed != nil {
		class, _ := QuotaClassOf(t.Name)
		in.QuotaUsed[QuotaKey{Region: h.Region, Class: class, Market: market}] -= t.VCPUs()
	}
	next, ok := fallbackPool(DefaultPolicy(), h, waiters, *in)
	return next, ok, nil
}

func fallbackPool(p Policy, h ClaimHostActionsRow, waiters []HostWaitersRow, in OfferInputs) (FleetOffer, bool) {
	offers := walkPools(p, h, waiters, in)
	if len(offers) == 0 {
		return FleetOffer{}, false
	}
	cost := servingCost(p)
	if h.ReserveMode != nil {
		cost = reserveCost(p)
	}
	return slices.MinFunc(offers, func(a, b FleetOffer) int { return cmp.Compare(cost(a), cost(b)) }), true
}

func walkPools(p Policy, h ClaimHostActionsRow, waiters []HostWaitersRow, in OfferInputs) []FleetOffer {
	market := Market(*h.Market)
	need := Requirement{
		CPUMillis: h.CpuMillis, MemoryBytes: h.MemoryBytes, GPUCount: int(h.GpuCount), Preemptible: market == MarketSpot, Database: h.DatabasePool,
	}
	in.Catalog = Catalog(h.DatabasePool)
	if h.HoldsCpuMillis != nil && h.HoldsMemoryBytes != nil {
		need.CPUMillis, need.MemoryBytes = *h.HoldsCpuMillis, *h.HoldsMemoryBytes
	}
	if h.GpuType != "" {
		need.GPUs = []string{h.GpuType}
	}
	if h.HoldsDisks != nil {
		need.Disks = int(*h.HoldsDisks)
	}
	if h.ReserveMode != nil {
		need.Read = in.marketRead(reserveMarketOf(market, h.GpuType))
	}
	for _, w := range waiters {
		need.Disks += int(w.Disks)
		need.Preemptible = need.Preemptible || w.Preemptible
		need.Region, need.Zone = cmp.Or(need.Region, w.Region), cmp.Or(need.Zone, w.Zone)
		need.Processor = cmp.Or(need.Processor, cpu.Processor(w.Processor))
		need.Read = cmp.Or(need.Read, VolumeReadOf(w.ReadRegion, w.ReadBytes))
	}
	hibernate, reserve := h.ReserveMode != nil && ReserveMode(*h.ReserveMode) == ReserveHibernate, h.ReserveMode != nil
	pooled := h.DatabasePool
	samePool := func(o FleetOffer) bool {
		return o.Market == market && o.Type.GPU == h.GpuType && o.Hibernate == hibernate && (!pooled || o.Type.Name == h.InstanceType)
	}
	smallestEvenCooling := fewestVCPUsOf(RankOffers(p, need, reserve, withoutCooldowns(in)), samePool)
	reserveStepsUp := func(o FleetOffer) bool { return reserve && o.Type.VCPUs() > smallestEvenCooling }
	walkable := func(in OfferInputs) []FleetOffer {
		return slices.DeleteFunc(RankOffers(p, need, reserve, in), func(o FleetOffer) bool {
			return !samePool(o) || reserveStepsUp(o) ||
				slices.ContainsFunc(waiters, func(w HostWaitersRow) bool {
					at := databasePlace{region: w.DatabaseRegion, zone: w.Zone, avoidZone: w.AvoidZone}
					return (w.Region != "" && ProductRegion(o.Region) != w.Region) || !at.admits(o.Region, o.Zone, o.ZoneID)
				})
		})
	}
	in.WaiveMargin, in.OwnerPays = h.MarginWaived, in.OwnerPays || pooled
	offers, refs := walkable(in), sizeRefs(p, need, reserve, in)
	soon := offers
	if refs != nil {
		soon = walkable(availableSoon(p, in))
	}
	keeps := func(o FleetOffer) bool { return p.sized(o, reservedShape(need), need.Disks, refs, soon) }
	return slices.DeleteFunc(offers, func(o FleetOffer) bool { return !keeps(o) })
}

func withoutCooldowns(in OfferInputs) OfferInputs {
	in.Cooldowns = nil
	return in
}

func fewestVCPUsOf(offers []FleetOffer, match func(FleetOffer) bool) int64 {
	var size int64
	for _, o := range offers {
		if match(o) && (size == 0 || o.Type.VCPUs() < size) {
			size = o.Type.VCPUs()
		}
	}
	return size
}

func (c *Compute) movePool(ctx context.Context, h ClaimHostActionsRow, next FleetOffer, message string, cool *poolCooldown, lease time.Duration) (bool, error) {
	moved := false
	err := inTx(ctx, c, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		if cool != nil {
			if err := c.coolPool(ctx, q, h, message, *cool); err != nil {
				return err
			}
		}
		n, err := q.MoveLaunchPool(ctx, MoveLaunchPoolParams{
			ID: h.ID, Token: h.ActionToken, InstanceType: next.Type.Name, Region: next.Region,
			AvailabilityZone: next.Zone, AvailabilityZoneID: next.ZoneID, HourlyMicros: &next.HourlyMicros,
			CpuMillis: next.Usable.CPUMillis, MemoryBytes: next.Usable.MemoryBytes, Processor: string(next.Type.Processor),
			LeaseSeconds: lease.Seconds(),
		})
		if err != nil {
			return fmt.Errorf("move launch pool: %w", err)
		}
		moved = n == 1
		return nil
	})
	return moved, err
}

func (c *Compute) hostSpan(ctx context.Context, host uuid.UUID, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	var parent string
	if trace.SpanContextFromContext(ctx).IsValid() {
		parent, _ = c.queries.HostWaitTrace(ctx, &host)
	}
	return telemetry.StartFor(ctx, parent, name, trace.WithAttributes(append(attrs, telemetry.Host(host.String()))...))
}

func (c *Compute) launchHost(ctx context.Context, logger *slog.Logger, h ClaimHostActionsRow) (bool, *poolRefusal, error) {
	target, err := c.launchTarget(ctx, h)
	if err != nil {
		return false, nil, c.failLaunch(ctx, h, FailureUnknown, err.Error(), nil)
	}
	release, err := c.TargetRelease(ctx)
	if err != nil {
		return false, nil, c.failLaunch(ctx, h, FailureUnknown, "no agent release is published", nil)
	}
	subnet, ok := subnetFor(target.network, h.AvailabilityZone, h.ID)
	if !ok {
		return false, nil, c.failLaunch(ctx, h, FailureUnknown, fmt.Sprintf("no subnet in %s %s", h.Region, h.AvailabilityZone), nil)
	}
	t, sold := CatalogTypeNamed(h.InstanceType)
	if !sold {
		return false, nil, c.failLaunch(ctx, h, FailureUnknown, "the fleet does not sell "+h.InstanceType, nil)
	}
	image, ok := c.fleet.Images.of(h.Region, t)
	if !ok {
		return false, nil, c.failLaunch(ctx, h, FailureUnknown, "no node image for "+h.Region, nil)
	}
	if err := c.shareImage(ctx, target, h.Region, image); err != nil {
		if accessDenied(err) || strings.HasPrefix(awsCode(err), "InvalidAMI") {
			return false, nil, c.failLaunch(ctx, h, FailureUnknown, "share node image: "+describeAWSError(err), nil)
		}
		return false, nil, fmt.Errorf("share node image: %w", err)
	}
	opts := launchOptionsFor(h)
	tags := []ec2types.Tag{
		{Key: aws.String(tagFleet), Value: aws.String(c.fleet.Name)},
		{Key: aws.String(tagHost), Value: aws.String(h.ID.String())},
		{Key: aws.String("Name"), Value: aws.String(h.Name)},
	}
	if h.DatabasePool {
		tags = append(tags, ec2types.Tag{Key: aws.String(tagDatabasePool), Value: aws.String("true")})
	}
	input := &ec2.RunInstancesInput{
		ClientToken:  aws.String(launchToken(h, image)),
		ImageId:      aws.String(image),
		InstanceType: ec2types.InstanceType(h.InstanceType),
		MinCount:     aws.Int32(1),
		MaxCount:     aws.Int32(1),
		SubnetId:     aws.String(subnet.ID),
		UserData:     aws.String(base64.StdEncoding.EncodeToString([]byte(c.bootstrap(h.ID, release, t.Architecture, h.DatabasePool)))),
		MetadataOptions: &ec2types.InstanceMetadataOptionsRequest{
			HttpTokens: ec2types.HttpTokensStateRequired, HttpPutResponseHopLimit: aws.Int32(1),
			HttpEndpoint: ec2types.InstanceMetadataEndpointStateEnabled,
		},
		BlockDeviceMappings: blockDevices(opts),
		TagSpecifications: []ec2types.TagSpecification{
			{ResourceType: ec2types.ResourceTypeInstance, Tags: tags},
			{ResourceType: ec2types.ResourceTypeVolume, Tags: tags[:2]},
		},
		InstanceInitiatedShutdownBehavior: ec2types.ShutdownBehaviorTerminate,
	}
	if target.network.SecurityGroupID != "" {
		input.SecurityGroupIds = []string{target.network.SecurityGroupID}
	}
	if target.instanceProfile != "" {
		input.IamInstanceProfile = &ec2types.IamInstanceProfileSpecification{Name: aws.String(target.instanceProfile)}
	}
	if opts.hibernate {
		input.HibernationOptions = &ec2types.HibernationOptionsRequest{Configured: aws.Bool(true)}
	}
	if h.Market != nil && Market(*h.Market) == MarketSpot {
		spot := &ec2types.SpotMarketOptions{
			SpotInstanceType:             ec2types.SpotInstanceTypeOneTime,
			InstanceInterruptionBehavior: ec2types.InstanceInterruptionBehaviorTerminate,
		}
		if opts.persistent {
			// A reserve outlives a stop, so its request must too. EC2
			// relaunches a persistent request's instance when it ends, so
			// the request is tagged for cleanup and cancelled first.
			// EC2 refuses a persistent request whose instance would
			// terminate itself, so a guest shutdown stops it, and
			// reconcile ends a host that stopped unasked.
			spot.SpotInstanceType = ec2types.SpotInstanceTypePersistent
			spot.InstanceInterruptionBehavior = ec2types.InstanceInterruptionBehaviorStop
			input.InstanceInitiatedShutdownBehavior = ec2types.ShutdownBehaviorStop
			if opts.hibernate {
				spot.InstanceInterruptionBehavior = ec2types.InstanceInterruptionBehaviorHibernate
			}
			input.TagSpecifications = append(input.TagSpecifications,
				ec2types.TagSpecification{ResourceType: ec2types.ResourceTypeSpotInstancesRequest, Tags: tags[:2]})
		}
		input.InstanceMarketOptions = &ec2types.InstanceMarketOptionsRequest{MarketType: ec2types.MarketTypeSpot, SpotOptions: spot}
	}
	out, err := c.aws().ec2(target.scope, h.Region).RunInstances(ctx, input, func(o *ec2.Options) {
		o.Retryer = launchRefusalFinal{o.Retryer}
	})
	if err != nil {
		code := awsCode(err)
		switch {
		case capacityRefusal(code):
			return false, &poolRefusal{err: fmt.Errorf("run instance: %w", err), zoneID: subnet.ZoneID}, nil
		case strings.HasPrefix(code, "InvalidParameter") || code == "UnauthorizedOperation":
			return false, nil, c.failLaunch(ctx, h, FailureUnknown, describeAWSError(err), &poolCooldown{})
		case h.LaunchAttempts >= maxLaunchAttempts && !awsclient.Throttled(err):
			return false, nil, c.failLaunch(ctx, h, FailureUnknown, describeAWSError(err), nil)
		}
		return false, nil, fmt.Errorf("run instance: %w", err)
	}
	if len(out.Instances) != 1 {
		return false, nil, fmt.Errorf("run instance returned %d instances", len(out.Instances))
	}
	instance := out.Instances[0]
	zone := aws.ToString(instance.Placement.AvailabilityZone)
	zoneID := subnet.ZoneID
	if zone != subnet.Zone {
		zoneID = ""
	}
	n, err := c.queries.RecordLaunch(ctx, RecordLaunchParams{
		ID: h.ID, Token: h.ActionToken, InstanceID: instance.InstanceId, AvailabilityZone: zone, AvailabilityZoneID: zoneID,
		AuthorizationID: target.authorization, NodeRoleArn: pick.NilIfZero(target.nodeRole),
		SpotRequestID: persistentRequest(opts, instance), NodeImage: instance.ImageId, HibernationConfigured: opts.hibernate,
	})
	if err != nil {
		return false, nil, fmt.Errorf("record launch: %w", err)
	}
	if n == 0 {
		logger.WarnContext(ctx, "launch not recorded", "host_id", h.ID, "instance_id", aws.ToString(instance.InstanceId))
		return false, nil, nil
	}
	if h.Market != nil {
		if err := c.queries.ClearCooldown(ctx, ClearCooldownParams{
			ConnectionKey: hostOwner(h.ConnectionID), Region: h.Region, AvailabilityZoneID: subnet.ZoneID, InstanceType: h.InstanceType, Market: *h.Market,
		}); err != nil {
			return true, nil, fmt.Errorf("clear the pool's cooldown: %w", err)
		}
	}
	logger.InfoContext(ctx, "instance launched", "host_id", h.ID, "instance_id", aws.ToString(instance.InstanceId),
		"instance_type", h.InstanceType, "region", h.Region, "zone", zone, "market", pick.Value(h.Market),
		"score", c.poolScore(ctx, logger, h.Market, subnet.ZoneID, h.InstanceType))
	return true, nil, nil
}

func (c *Compute) poolScore(ctx context.Context, logger *slog.Logger, market *string, zoneID, instanceType string) int32 {
	if market == nil || Market(*market) != MarketSpot || zoneID == "" {
		return 0
	}
	score, err := c.queries.PoolScore(ctx, PoolScoreParams{FreshSeconds: placementScoreFresh.Seconds(), ZoneID: zoneID, InstanceType: instanceType})
	if err != nil {
		logger.WarnContext(ctx, "read the pool's placement score", "zone_id", zoneID, "instance_type", instanceType, "error", err)
		return 0
	}
	return score
}

// launchToken is the client token of h's launch: the host id in the pool
// it was bought from, and once its walk has moved it, the host id with a
// digest of the arguments that make one launch, its type, zone and image.
// EC2 refuses a token reused with other arguments, so a launch retried as it
// was is idempotent and one retried in another pool, or with another image,
// is a new request.
func launchToken(h ClaimHostActionsRow, image string) string {
	if h.LaunchPools == 0 {
		return h.ID.String()
	}
	sum := sha256.Sum256([]byte(h.InstanceType + "/" + h.AvailabilityZone + "/" + image))
	return h.ID.String() + "-" + hex.EncodeToString(sum[:4])
}

// launchRefusalFinal answers a launch's pool refusal or throttling at once
// instead of retrying it; EC2 sends both as server faults. The next pool is
// the retry of a refusal, and the next pass that of a throttled launch.
type launchRefusalFinal struct{ aws.Retryer }

func (r launchRefusalFinal) IsErrorRetryable(err error) bool {
	return !capacityRefusal(awsCode(err)) && !awsclient.Throttled(err) && r.Retryer.IsErrorRetryable(err)
}

type launchOptions struct {
	rootGiB, rootMiBps int32
	dataGiB            int32
	hibernate          bool
	persistent         bool
}

func launchOptionsFor(h ClaimHostActionsRow) launchOptions {
	t, _ := CatalogTypeNamed(h.InstanceType)
	opts := launchOptions{
		rootGiB: rootVolumeGiB, rootMiBps: arith.ClampInt32(t.RootMiBps()),
		dataGiB: arith.ClampInt32(t.DataVolumeGiB()),
	}
	opts.persistent = h.Market != nil && Market(*h.Market) == MarketSpot && (h.ReserveMode != nil || h.GpuCount > 0)
	if h.ReserveMode == nil {
		return opts
	}
	opts.hibernate = ReserveMode(*h.ReserveMode) == ReserveHibernate && t.Hibernates
	opts.rootGiB = arith.ClampInt32(t.RootGiB(opts.hibernate))
	return opts
}

// DataVolumeDevice is the data volume's device name; the node image mounts
// the volume Amazon Linux links there at the disk engine's directory.
const DataVolumeDevice = "/dev/sdf"

func blockDevices(opts launchOptions) []ec2types.BlockDeviceMapping {
	devices := []ec2types.BlockDeviceMapping{{
		DeviceName: aws.String("/dev/xvda"),
		Ebs: &ec2types.EbsBlockDevice{
			VolumeSize: aws.Int32(opts.rootGiB), VolumeType: ec2types.VolumeTypeGp3,
			Throughput: aws.Int32(opts.rootMiBps),
			Encrypted:  aws.Bool(true), DeleteOnTermination: aws.Bool(true),
		},
	}}
	if opts.dataGiB > 0 {
		devices = append(devices, ec2types.BlockDeviceMapping{
			DeviceName: aws.String(DataVolumeDevice),
			Ebs: &ec2types.EbsBlockDevice{
				VolumeSize: aws.Int32(opts.dataGiB), VolumeType: ec2types.VolumeTypeGp3,
				Encrypted: aws.Bool(true), DeleteOnTermination: aws.Bool(true),
			},
		})
	}
	return devices
}

// persistentRequest is the Spot request a host must cancel before it
// terminates: a persistent one. A one-time request ends with its instance,
// and cancelling it is neither needed nor allowed.
func persistentRequest(opts launchOptions, instance ec2types.Instance) *string {
	if !opts.persistent {
		return nil
	}
	return pick.NilIfZero(aws.ToString(instance.SpotInstanceRequestId))
}

func (images *NodeImages) of(region string, t CatalogType) (string, bool) {
	if images == nil {
		switch {
		case t.GPUCount > 0:
			return gpuImage, true
		case t.Architecture == "arm64":
			return cpuArm64Image, true
		}
		return cpuImage, true
	}
	byRegion := images.CPU
	switch {
	case t.GPUCount > 0:
		byRegion = images.GPU
	case t.Architecture == "arm64":
		byRegion = images.CPUArm64
	}
	image, ok := byRegion[region]
	return image, ok && image != ""
}

func (c *Compute) shareImage(ctx context.Context, target launchTarget, region, image string) error {
	if target.awsAccount == c.fleet.AccountID || strings.HasPrefix(image, "resolve:ssm:") {
		return nil
	}
	_, err := c.aws().ec2(c.platformAccount(false).scope, region).ModifyImageAttribute(ctx, &ec2.ModifyImageAttributeInput{
		ImageId: aws.String(image),
		LaunchPermission: &ec2types.LaunchPermissionModifications{
			Add: []ec2types.LaunchPermission{{UserId: aws.String(target.awsAccount)}},
		},
	})
	if err != nil {
		return fmt.Errorf("modify image attribute: %w", err)
	}
	return nil
}

func (c *Compute) failLaunch(ctx context.Context, h ClaimHostActionsRow, failure Failure, message string, cool *poolCooldown) error {
	return inTx(ctx, c, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		if cool != nil {
			if err := c.coolPool(ctx, q, h, message, *cool); err != nil {
				return err
			}
		}
		if _, err := q.FailLaunch(ctx, FailLaunchParams{
			ID: h.ID, Token: h.ActionToken, Failure: new(string(failure)), Message: database.Truncate("Launch failed: "+message, maxMessage),
		}); err != nil {
			return fmt.Errorf("fail host: %w", err)
		}
		if h.Replaces != nil && cool != nil {
			if err := q.RefuseRightsize(ctx, *h.Replaces); err != nil {
				return fmt.Errorf("record the refused rightsize: %w", err)
			}
		}
		return notifyChannel(ctx, tx, h.ID)
	})
}

func (c *Compute) coolPool(ctx context.Context, q *Queries, h ClaimHostActionsRow, message string, cool poolCooldown) error {
	if h.Market == nil {
		return nil
	}
	params := InsertCooldownParams{
		ConnectionKey: hostOwner(h.ConnectionID), Region: h.Region, AvailabilityZoneID: cool.zoneID, InstanceType: h.InstanceType,
		Market: *h.Market, Seconds: c.fleet.CapacityCooldown.Seconds(), MaxSeconds: (cooldownGrowth * c.fleet.CapacityCooldown).Seconds(),
		Reason: database.Truncate(message, maxMessage), Walk: &h.ID,
	}
	if err := q.InsertCooldown(ctx, params); err != nil {
		return fmt.Errorf("insert cooldown: %w", err)
	}
	if err := q.AlignWalk(ctx, h.ID); err != nil {
		return fmt.Errorf("align the walk's cooldowns: %w", err)
	}
	if cool.quota {
		return c.refuseQuota(ctx, q, hostOwner(h.ConnectionID), h.Region, h.InstanceType, Market(*h.Market))
	}
	return nil
}

type launchTarget struct {
	account
	network Network
}

func (c *Compute) launchTarget(ctx context.Context, h ClaimHostActionsRow) (launchTarget, error) {
	acct, err := c.accountOf(ctx, c.queries, h.ConnectionID)
	if err != nil {
		return launchTarget{}, err
	}
	if !acct.hosting {
		return launchTarget{}, errors.New("the account takes no new hosts")
	}
	network, ok := acct.networks[h.Region]
	if !ok {
		return launchTarget{}, fmt.Errorf("the account has no network in %s", h.Region)
	}
	if acct.nodeRole == "" || acct.instanceProfile == "" {
		return launchTarget{}, errors.New("the account names no node role")
	}
	return launchTarget{account: acct, network: network}, nil
}

func (c *Compute) bootstrap(host uuid.UUID, release AgentRelease, architecture string, databaseHost bool) string {
	args := append(c.installArgs(release.Version), "--cloud-host-id", hostproto.ShellQuote(host.String()), "--background")
	if digest, ok := release.SHA256[architecture]; ok {
		args = append(args, "--agent-sha256", hostproto.ShellQuote(digest))
	}
	if databaseHost {
		args = append(args, "--database-host")
	}
	lines := []string{
		"#!/bin/sh",
		"set -eu",
		"exec >>/var/log/lazycloud-bootstrap.log 2>&1",
		"if ! command -v docker >/dev/null 2>&1; then",
		strings.TrimSpace(dockerInstall),
		"fi",
		"systemctl enable --now docker",
	}
	return strings.Join(append(lines,
		"curl -fsSL --retry 10 --retry-connrefused "+hostproto.ShellQuote(c.config.InstallURL+"/install/agent")+" | sh -s -- "+strings.Join(args, " "),
		"",
	), "\n")
}
