package compute

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/pick"
)

const (
	serviceLostAfter = 5 * time.Minute
	// launchGrace is how long EC2 may take to list a launched instance.
	launchGrace = 2 * time.Minute
)

const stopStuck = 3 * providerDeadline

const hostHistory = 30 * 24 * time.Hour

// Reconcile compares cloud hosts with what EC2 reports for the fleet tag in
// each owner's regions and writes phases only: a host whose instance is
// gone ends, deleted when the fleet asked or failed otherwise, and its
// containers stop through execution; a host whose instance must end, as
// one stopped unasked, one that never enrolled or one lost for long,
// terminates with its failure recorded, and the actuator ends the instance.
// Reconcile ends only instances and Spot requests no live host records,
// and drops host phase history older than hostHistory.
func (c *Compute) Reconcile(ctx context.Context, logger *slog.Logger) error {
	if _, err := c.queries.PurgeHostPhaseChanges(ctx, hostHistory.Seconds()); err != nil {
		logger.ErrorContext(ctx, "purge host phase history", "error", err)
	}
	pairs, err := c.reconcileRegions(ctx)
	if err != nil {
		return err
	}
	for _, p := range pairs {
		if err := c.reconcileRegion(ctx, logger, p.account, p.region); err != nil {
			if ctx.Err() != nil {
				return err
			}
			logger.ErrorContext(ctx, "reconcile region", "owner", p.account.key(), "region", p.region, "error", err)
		}
	}
	return nil
}

type accountRegion struct {
	account account
	region  string
}

func (c *Compute) reconcileRegions(ctx context.Context) ([]accountRegion, error) {
	accounts, err := c.accounts(ctx, c.queries)
	if err != nil {
		return nil, err
	}
	byKey := map[string]account{}
	seen := map[string]bool{}
	var out []accountRegion
	add := func(a account, region string) {
		if key := a.key() + "/" + region; region != "" && !seen[key] {
			seen[key] = true
			out = append(out, accountRegion{account: a, region: region})
		}
	}
	for _, a := range accounts {
		byKey[a.key()] = a
		if a.managed {
			for region := range a.networks {
				add(a, region)
			}
		}
	}
	pairs, err := c.queries.FleetRegions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list fleet regions: %w", err)
	}
	for _, p := range pairs {
		if a, ok := byKey[hostOwner(p.ConnectionID)]; ok {
			add(a, p.Region)
		}
	}
	return out, nil
}

type observedInstance struct {
	state   ec2types.InstanceStateName
	host    string
	started time.Time
}

func (c *Compute) hostsThenInstances(ctx context.Context, client *ec2.Client, acct account, region string) ([]FleetHostsInRegionRow, map[string]observedInstance, error) {
	hosts, err := c.queries.FleetHostsInRegion(ctx, FleetHostsInRegionParams{Region: region, ConnectionID: acct.connection})
	if err != nil {
		return nil, nil, fmt.Errorf("list region hosts: %w", err)
	}
	observed := map[string]observedInstance{}
	for i, err := range instancesWhere(ctx, client, c.fleetFilter()) {
		if err != nil {
			return nil, nil, fmt.Errorf("describe instances: %w", err)
		}
		o := observedInstance{state: i.State.Name, started: aws.ToTime(i.LaunchTime)}
		for _, t := range i.Tags {
			if aws.ToString(t.Key) == tagHost {
				o.host = aws.ToString(t.Value)
			}
		}
		observed[aws.ToString(i.InstanceId)] = o
	}
	return hosts, observed, nil
}

func (c *Compute) reconcileRegion(ctx context.Context, logger *slog.Logger, acct account, region string) error {
	client := c.aws().ec2(acct.scope, region)
	hosts, observed, err := c.hostsThenInstances(ctx, client, acct, region)
	if err != nil {
		return err
	}
	wanted := map[string]bool{}
	for _, h := range hosts {
		if h.InstanceID == nil {
			continue
		}
		instance := *h.InstanceID
		wanted[instance] = true
		o, seen := observed[instance]
		var err error
		if !seen && Phase(h.Phase) != PhaseTerminating && h.LaunchedAt != nil && time.Since(*h.LaunchedAt) < launchGrace {
			// EC2 lists new instances eventually.
			continue
		}
		gone := !seen || o.state == ec2types.InstanceStateNameTerminated || o.state == ec2types.InstanceStateNameShuttingDown
		stopped := seen && (o.state == ec2types.InstanceStateNameStopped || o.state == ec2types.InstanceStateNameStopping)
		updating := h.UpdatingUntil != nil && time.Now().Before(*h.UpdatingUntil)
		phase := Phase(h.Phase)
		reserve := phase == PhaseStopping || phase == PhaseStopped || phase == PhaseResuming
		end := func(failure Failure, message string) error {
			return c.endHost(ctx, h.ID, phase, failure, message)
		}
		switch {
		case phase == PhaseTerminating && gone:
			err = c.hostGone(ctx, h.ID, phase, Failure(pick.Value(h.Failure)), h.PhaseMessage)
		case phase == PhaseTerminating:
		case gone && h.InterruptionAt != nil:
			err = c.hostGone(ctx, h.ID, phase, "", "")
		case gone:
			err = c.hostGone(ctx, h.ID, phase, FailureProviderGone, "The provider terminated the instance")
		case reserve:
			if failure, message, stuck := c.reserveStuck(h, o, seen, stopped); stuck {
				err = end(failure, message)
			}
		case stopped:
			err = end(FailureProviderStopped, "The provider stopped the instance")
		case (phase == PhaseProvisioning || phase == PhaseBooting) && h.LaunchedAt != nil &&
			time.Since(*h.LaunchedAt) > c.fleet.BootTimeout:
			err = end(FailureBootstrapTimedOut, "The instance did not enroll in time")
		case phase == PhaseJoining && time.Since(h.PhaseAt) > c.fleet.BootTimeout:
			err = end(FailureEnrollment, "The agent enrolled but never opened a session")
		case phase == PhaseProvisioning && o.state == ec2types.InstanceStateNameRunning:
			_, err = changePhase(ctx, c.queries, h.ID, PhaseProvisioning, PhaseBooting)
		case phase == PhaseReady && HostState(h.State) == HostLost && !updating && h.LastSeenAt != nil &&
			time.Since(*h.LastSeenAt) > serviceLostAfter:
			err = end(FailureServiceLost, "The agent stopped reporting")
		}
		if err != nil {
			logger.ErrorContext(ctx, "reconcile host", "host_id", h.ID, "instance_id", instance, "error", err)
		}
	}
	if err := c.cancelOrphanSpotRequests(ctx, logger, client); err != nil {
		logger.ErrorContext(ctx, "cancel orphan spot requests", "region", region, "error", err)
	}
	var orphans []string
	var tagged []uuid.UUID
	for instance, o := range observed {
		if wanted[instance] || o.state == ec2types.InstanceStateNameTerminated || o.state == ec2types.InstanceStateNameShuttingDown {
			continue
		}
		if id, err := uuid.Parse(o.host); err == nil {
			tagged = append(tagged, id)
		}
		orphans = append(orphans, instance)
	}
	if len(orphans) == 0 {
		return nil
	}
	live, err := c.queries.LiveHosts(ctx, tagged)
	if err != nil {
		return fmt.Errorf("read live hosts: %w", err)
	}
	keeps := map[string]*string{}
	for _, h := range live {
		keeps[h.ID.String()] = h.InstanceID
	}
	for _, instance := range orphans {
		if recorded, alive := keeps[observed[instance].host]; alive && keepsResource(recorded, instance) {
			continue
		}
		if err := c.terminate(ctx, acct.scope, region, instance); err != nil {
			logger.ErrorContext(ctx, "terminate orphan", "instance_id", instance, "error", err)
			continue
		}
		logger.WarnContext(ctx, "orphan instance terminated", "instance_id", instance, "region", region)
	}
	return nil
}

func (c *Compute) reserveStuck(h FleetHostsInRegionRow, o observedInstance, seen, stopped bool) (Failure, string, bool) {
	untakenRequestExpired := time.Since(h.PhaseAt) > c.fleet.BootTimeout+providerDeadline
	phase := Phase(h.Phase)
	if phase == PhaseStopped {
		return FailureUnknown, "The reserve started without a resume", !stopped && time.Since(o.started) > c.fleet.BootTimeout
	}
	if phase == PhaseResuming {
		if seen && !stopped {
			return FailureBootstrapTimedOut, "The reserve did not resume in time", time.Since(o.started) > c.fleet.BootTimeout
		}
		return FailureBootstrapTimedOut, "The reserve did not resume in time", untakenRequestExpired
	}
	switch {
	case o.state == ec2types.InstanceStateNameStopped:
		return "", "", false
	case stopped:
		takenStopExpired := h.StopRequestedAt != nil && time.Since(*h.StopRequestedAt) > stopStuck
		return FailureUnknown, "The reserve did not stop in time", takenStopExpired
	}
	return FailureUnknown, "The reserve did not stop in time", untakenRequestExpired
}

func (c *Compute) endHost(ctx context.Context, host uuid.UUID, from Phase, failure Failure, message string) error {
	if err := transition(from, PhaseTerminating); err != nil {
		return err
	}
	return inTx(ctx, c, func(tx pgx.Tx) error {
		n, err := c.queries.WithTx(tx).EndHost(ctx, EndHostParams{ID: host, FromPhase: string(from), Failure: new(string(failure)), Message: message})
		if err != nil {
			return fmt.Errorf("end host: %w", err)
		}
		if n == 0 {
			return nil
		}
		if _, err := c.containers.StopHostContainers(ctx, tx, HostID(host), "the host's instance is ending"); err != nil {
			return err
		}
		return notifyMachines(ctx, tx, host)
	})
}

func (c *Compute) hostGone(ctx context.Context, host uuid.UUID, from Phase, failure Failure, message string) error {
	to := PhaseFailed
	if failure == "" {
		to = PhaseDeleted
	}
	if err := transition(from, to); err != nil {
		return err
	}
	return inTx(ctx, c, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		var n int64
		var err error
		if failure == "" {
			n, err = q.MarkHostDeleted(ctx, MarkHostDeletedParams{ID: host, FromPhase: string(from)})
		} else {
			n, err = q.FailHost(ctx, FailHostParams{ID: host, FromPhase: string(from), Failure: new(string(failure)), Message: message})
		}
		if err != nil {
			return fmt.Errorf("mark host gone: %w", err)
		}
		if n == 0 {
			return nil
		}
		if _, err := c.containers.StopHostContainers(ctx, tx, HostID(host), "the host's instance is gone"); err != nil {
			return err
		}
		return notifyMachines(ctx, tx, host)
	})
}

func keepsResource(recorded *string, id string) bool {
	return recorded == nil || *recorded == id
}

func (c *Compute) cancelOrphanSpotRequests(ctx context.Context, logger *slog.Logger, client *ec2.Client) error {
	requests, err := c.liveSpotRequests(ctx, client)
	if err != nil {
		return err
	}
	hosts := map[string]uuid.UUID{}
	var tagged []uuid.UUID
	for _, r := range requests {
		if id, ok := hostTag(r.Tags); ok {
			hosts[aws.ToString(r.SpotInstanceRequestId)] = id
			tagged = append(tagged, id)
		}
	}
	if len(requests) == 0 {
		return nil
	}
	live, err := c.queries.LiveHosts(ctx, tagged)
	if err != nil {
		return fmt.Errorf("read live hosts: %w", err)
	}
	keeps := map[uuid.UUID]*string{}
	for _, h := range live {
		keeps[h.ID] = h.SpotRequestID
	}
	for _, r := range requests {
		request := aws.ToString(r.SpotInstanceRequestId)
		if host, ok := hosts[request]; ok {
			if recorded, alive := keeps[host]; alive && keepsResource(recorded, request) {
				continue
			}
		}
		if err := endSpotRequest(ctx, client, request); err != nil {
			logger.ErrorContext(ctx, "end orphan spot request", "spot_request_id", request, "error", err)
			continue
		}
		logger.WarnContext(ctx, "orphan spot request cancelled", "spot_request_id", request)
	}
	return nil
}

func (c *Compute) liveSpotRequests(ctx context.Context, client *ec2.Client) ([]ec2types.SpotInstanceRequest, error) {
	pages := ec2.NewDescribeSpotInstanceRequestsPaginator(client, &ec2.DescribeSpotInstanceRequestsInput{
		Filters: []ec2types.Filter{
			c.fleetFilter(),
			{Name: aws.String("state"), Values: []string{"open", "active", "disabled"}},
		},
	})
	var requests []ec2types.SpotInstanceRequest
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("describe spot requests: %w", err)
		}
		requests = append(requests, page.SpotInstanceRequests...)
	}
	return requests, nil
}
