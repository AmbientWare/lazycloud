package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

type account struct {
	connection                *uuid.UUID
	authorization             *uuid.UUID
	awsAccount                string
	scope                     awsScope
	networks                  map[string]Network
	nodeRole, instanceProfile string
	pays                      bool
	hosting, managed, inUse   bool
	blockVolumes              bool
	databasesOnly             bool
}

func (a account) key() string { return hostOwner(a.connection) }

func (a account) kind() HostKind {
	if a.connection == nil {
		return KindPlatform
	}
	return KindConnection
}

func (a account) owns(connection *uuid.UUID) bool {
	return sameOwner(a.connection, connection)
}

func (c *Compute) platformAccount(inUse bool) account {
	return account{
		awsAccount: c.fleet.AccountID, scope: awsScope{key: ownerPlatform}, nodeRole: c.fleet.NodeRoleARN,
		instanceProfile: c.fleet.InstanceProfile, hosting: true, managed: true, inUse: inUse, blockVolumes: true,
	}
}

func (c *Compute) connectionAccount(row ConnectionAccountsRow) account {
	return account{
		connection: &row.ID, authorization: &row.AuthorizationID, awsAccount: accountOfRole(row.RoleArn),
		scope:    c.aws().assume(row.RoleArn, row.ExternalID, "lazycloud-fleet-"+row.ID.String()[:8], row.ID.String()),
		nodeRole: pick.Value(row.NodeRoleArn), instanceProfile: pick.Value(row.NodeInstanceProfile),
		pays:    true,
		hosting: hostsWorkloads(ConnectionPhase(row.Phase), AuthorizationPhase(row.AuthorizationPhase)),
		managed: managesCapacity(ConnectionPhase(row.Phase), AuthorizationPhase(row.AuthorizationPhase), row.Retiring),
		inUse:   row.InUse,

		blockVolumes: slices.Contains(row.Capabilities, string(CapabilityBlockVolumes)),
	}
}

func (c *Compute) accounts(ctx context.Context, q *Queries) ([]account, error) {
	platform, err := q.PlatformInUse(ctx)
	if err != nil {
		return nil, fmt.Errorf("read platform use: %w", err)
	}
	rows, err := q.ConnectionAccounts(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("read connected accounts: %w", err)
	}
	out := []account{c.platformAccount(platform.InUse && !platform.Stopped)}
	out[0].databasesOnly = platform.Stopped
	for _, row := range rows {
		out = append(out, c.connectionAccount(row))
	}
	return c.withNetworks(ctx, q, out, nil)
}

func (c *Compute) accountOf(ctx context.Context, q *Queries, connection *uuid.UUID) (account, error) {
	a := c.platformAccount(false)
	if connection != nil {
		rows, err := q.ConnectionAccounts(ctx, connection)
		if err != nil {
			return account{}, fmt.Errorf("read connected account: %w", err)
		}
		if len(rows) == 0 {
			return account{}, errors.New("the connection has no active authorization")
		}
		a = c.connectionAccount(rows[0])
	}
	accounts, err := c.withNetworks(ctx, q, []account{a}, new(a.key()))
	if err != nil {
		return account{}, err
	}
	return accounts[0], nil
}

func (c *Compute) withNetworks(ctx context.Context, q *Queries, accounts []account, owner *string) ([]account, error) {
	rows, err := q.FleetNetworks(ctx, owner)
	if err != nil {
		return nil, fmt.Errorf("read fleet networks: %w", err)
	}
	byOwner := map[string]map[string]Network{}
	for _, row := range rows {
		if !slices.Contains(c.fleet.Regions, row.Region) {
			continue
		}
		var n Network
		if err := json.Unmarshal(row.Network, &n); err != nil {
			return nil, fmt.Errorf("decode the network of %s in %s: %w", row.Owner, row.Region, err)
		}
		if byOwner[row.Owner] == nil {
			byOwner[row.Owner] = map[string]Network{}
		}
		byOwner[row.Owner][row.Region] = n
	}
	for i := range accounts {
		accounts[i].networks = byOwner[accounts[i].key()]
	}
	return accounts, nil
}

const (
	networkRecheck  = 30 * time.Minute
	networkRetry    = 5 * time.Minute
	networkDeadline = 2 * time.Minute
)

// EnsureNetworks finds or makes a network in every fleet region of each
// account that takes new hosts, unless it was found within networkRecheck
// or failed within networkRetry, and records the network or why it failed.
// It holds the networks lock, so no removal deletes an account's network
// while it runs, and rereads each account under it.
func (c *Compute) EnsureNetworks(ctx context.Context, logger *slog.Logger) (err error) {
	release, locked, err := c.networksLock(ctx)
	if err != nil || !locked {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	accounts, err := c.accounts(ctx, c.queries)
	if err != nil {
		return err
	}
	checked, err := c.queries.CheckedNetworks(ctx, CheckedNetworksParams{
		EnsuredSeconds: networkRecheck.Seconds(), FailedSeconds: networkRetry.Seconds(),
	})
	if err != nil {
		return fmt.Errorf("read checked networks: %w", err)
	}
	done := map[CheckedNetworksRow]bool{}
	for _, row := range checked {
		done[row] = true
	}
	var failed error
	for _, a := range accounts {
		for _, region := range c.fleet.Regions {
			if !a.hosting || done[CheckedNetworksRow{Owner: a.key(), Region: region}] {
				continue
			}
			if err := c.ensureAccountNetwork(ctx, a, region); err != nil {
				if ctx.Err() != nil {
					return err
				}
				logger.WarnContext(ctx, "fleet network unavailable", "owner", a.key(), "region", region, "error", err)
				failed = errors.Join(failed, fmt.Errorf("%s %s: %w", a.key(), region, err))
				continue
			}
		}
	}
	return failed
}

func (c *Compute) ensureAccountNetwork(ctx context.Context, a account, region string) error {
	now, err := c.accountOf(ctx, c.queries, a.connection)
	if err != nil || !now.hosting {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, networkDeadline)
	defer cancel()
	network, err := c.ensureNetwork(ctx, now.scope, region)
	if err != nil {
		if rerr := c.queries.FailFleetNetwork(context.WithoutCancel(ctx), FailFleetNetworkParams{
			Owner: a.key(), Region: region, Error: new(database.Truncate(err.Error(), maxMessage)),
		}); rerr != nil {
			return errors.Join(err, fmt.Errorf("record the failure: %w", rerr))
		}
		return err
	}
	raw, err := json.Marshal(network)
	if err != nil {
		return fmt.Errorf("encode network: %w", err)
	}
	if err := c.queries.UpsertFleetNetwork(ctx, UpsertFleetNetworkParams{Owner: a.key(), Region: region, Network: raw}); err != nil {
		return fmt.Errorf("record network: %w", err)
	}
	return nil
}

func (c *Compute) networksLock(ctx context.Context) (release func() error, locked bool, err error) {
	conn, err := c.config.SessionPool.Acquire(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("acquire a connection: %w", err)
	}
	q := New(conn)
	if locked, err = q.TryNetworksLock(ctx); err != nil || !locked {
		conn.Release()
		if err != nil {
			err = fmt.Errorf("take the networks lock: %w", err)
		}
		return nil, false, err
	}
	return func() error {
		defer conn.Release()
		ctx := context.WithoutCancel(ctx)
		unlockErr := q.ReleaseNetworksLock(ctx)
		if unlockErr == nil {
			return nil
		}
		unlockErr = fmt.Errorf("release the networks lock: %w", unlockErr)
		if err := conn.Conn().Close(ctx); err != nil {
			return errors.Join(unlockErr, fmt.Errorf("close the session holding the networks lock: %w", err))
		}
		return unlockErr
	}, true, nil
}

func hostOwner(connection *uuid.UUID) string {
	if connection == nil {
		return ownerPlatform
	}
	return connection.String()
}

func (c *Compute) fleetZones(ctx context.Context) (map[string]map[string]bool, error) {
	accounts, err := c.accounts(ctx, c.queries)
	if err != nil {
		return nil, err
	}
	zones := map[string]map[string]bool{}
	for _, a := range accounts {
		if !a.managed {
			continue
		}
		for region, n := range a.networks {
			for _, s := range n.Subnets {
				if s.ZoneID == "" {
					continue
				}
				if zones[region] == nil {
					zones[region] = map[string]bool{}
				}
				zones[region][s.ZoneID] = true
			}
		}
	}
	return zones, nil
}
