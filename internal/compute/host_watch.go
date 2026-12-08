package compute

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/google/uuid"
)

const (
	silentAfter         = TouchInterval + TouchInterval/2
	instancePoll        = 2 * time.Second
	watchedHostsPerPass = 2 * instanceFilterValues
	watchDeadline       = 15 * time.Second
)

type HostWatch struct {
	Again time.Time
}

func (c *Compute) WatchHosts(ctx context.Context, logger *slog.Logger) (HostWatch, error) {
	ctx, cancel := context.WithTimeout(ctx, watchDeadline)
	defer cancel()
	rows, err := c.queries.WatchedHosts(ctx, WatchedHostsParams{SilentSeconds: silentAfter.Seconds(), BatchSize: watchedHostsPerPass})
	if err != nil {
		return HostWatch{}, fmt.Errorf("list watched hosts: %w", err)
	}
	unconfirmed, err := c.queries.UnconfirmedRegions(ctx)
	if err != nil {
		return HostWatch{}, fmt.Errorf("list regions with unconfirmed instances: %w", err)
	}
	type place struct {
		connection *uuid.UUID
		region     string
	}
	hosts := map[string][]FleetHostsInRegionRow{}
	var places []place
	add := func(connection *uuid.UUID, region string) string {
		key := hostOwner(connection) + "/" + region
		if _, seen := hosts[key]; !seen {
			hosts[key] = nil
			places = append(places, place{connection: connection, region: region})
		}
		return key
	}
	for _, row := range rows {
		key := add(row.ConnectionID, row.Region)
		hosts[key] = append(hosts[key], FleetHostsInRegionRow(row))
	}
	for _, u := range unconfirmed {
		add(u.ConnectionID, u.Region)
	}
	var watch HostWatch
	for _, p := range places {
		due, err := c.watchRegion(ctx, logger, p.connection, p.region, hosts[hostOwner(p.connection)+"/"+p.region])
		if err != nil {
			if ctx.Err() != nil {
				return watch, err
			}
			logger.WarnContext(ctx, "watch hosts", "owner", hostOwner(p.connection), "region", p.region, "error", err)
		}
		watch.Again = earliest(watch.Again, due)
	}
	awaited, err := c.queries.InstancesAwaited(ctx)
	if err != nil {
		return watch, fmt.Errorf("read awaited instances: %w", err)
	}
	if awaited {
		watch.Again = earliest(watch.Again, time.Now().Add(instancePoll))
	}
	return watch, nil
}

func (c *Compute) watchRegion(ctx context.Context, logger *slog.Logger, connection *uuid.UUID, region string, hosts []FleetHostsInRegionRow) (time.Time, error) {
	acct, err := c.accountOf(ctx, c.queries, connection)
	if err != nil {
		return time.Time{}, err
	}
	client := c.aws().ec2(acct.scope, region)
	observed := map[string]observedInstance{}
	for chunk := range slices.Chunk(hosts, instanceFilterValues) {
		ids := make([]string, len(chunk))
		for n, h := range chunk {
			ids[n] = *h.InstanceID
		}
		for i, err := range instancesWhere(ctx, client, ec2types.Filter{Name: aws.String("instance-id"), Values: ids}) {
			if err != nil {
				return time.Time{}, fmt.Errorf("describe instances: %w", err)
			}
			if i.State != nil {
				observed[aws.ToString(i.InstanceId)] = observe(i)
			}
		}
	}
	var due time.Time
	for _, h := range hosts {
		o, seen := observed[*h.InstanceID]
		if err := c.reconcileHost(ctx, h, o, seen); err != nil {
			logger.ErrorContext(ctx, "watch host", "host_id", h.ID, "instance_id", *h.InstanceID, "error", err)
		}
		if Phase(h.Phase) == PhaseReady && h.LastSeenAt != nil {
			if at := h.LastSeenAt.Add(lostAfter(h)); at.After(time.Now()) {
				due = earliest(due, at)
			}
		}
	}
	if err := c.confirmTerminated(ctx, client, acct, region, observed); err != nil {
		return due, fmt.Errorf("confirm terminated instances: %w", err)
	}
	return due, nil
}

func earliest(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}
