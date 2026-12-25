package compute

import (
	"cmp"
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func (c *Compute) EnsurePlatformNetwork(ctx context.Context, region string) (Network, error) {
	return c.ensureNetwork(ctx, awsScope{key: string(KindPlatform)}, region)
}

func (c *Compute) SpotPrices(ctx context.Context) ([]SpotQuote, error) {
	return readSpotPrices(ctx, c.queries)
}

func (c *Compute) DeletePlatformNetwork(ctx context.Context, region string) (bool, error) {
	return c.deleteNetwork(ctx, awsScope{key: string(KindPlatform)}, region)
}

type TestHost struct {
	Kind       HostKind
	Provider   Provider
	Phase      Phase
	CPU        int64
	Memory     int64
	GPUType    string
	GPUCount   int
	Market     Market
	Region     string
	Zone       string
	ZoneID     string
	InstanceID string
	Unenrolled bool
	// SeenAgo is how long the host has been silent. A host with none keeps
	// reporting for the whole test, however slowly the test runs.
	SeenAgo time.Duration
}

func NewTestHost(t *testing.T, pool *pgxpool.Pool, h TestHost) HostID {
	t.Helper()
	h.Kind, h.Provider, h.Phase = cmp.Or(h.Kind, KindPlatform), cmp.Or(h.Provider, ProviderAgent), cmp.Or(h.Phase, PhaseReady)
	if h.CPU == 0 {
		h.CPU, h.Memory = 4000, 8*gib
	}
	var market, instance *string
	if h.Market != "" {
		market = new(string(h.Market))
	}
	if h.InstanceID != "" {
		instance = &h.InstanceID
	}
	silent := h.SeenAgo
	if silent == 0 {
		silent = -time.Hour
	}
	var id uuid.UUID
	err := pool.QueryRow(t.Context(), `
insert into hosts (name, token_hash, state, last_seen_at, kind, provider, phase, cpu_millis, memory_bytes, gpu_type, gpu_count,
                   market, region, availability_zone, availability_zone_id, instance_id, launched_at)
values ('h', case when $13 then null else sha256(random()::text::bytea) end,
        case when $13 then 'offline' else 'online' end,
        case when $13 then null else now() - make_interval(secs => $14) end, $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12,
        case when $12::text is null then null else now() end)
returning id`, string(h.Kind), string(h.Provider), string(h.Phase), h.CPU, h.Memory, h.GPUType, h.GPUCount, market,
		h.Region, h.Zone, h.ZoneID, instance, h.Unenrolled, silent.Seconds()).Scan(&id)
	if err != nil {
		t.Fatalf("insert host: %v", err)
	}
	return HostID(id)
}

func BilledPhases() []string { return billedPhases() }

const (
	PoolIdle          = poolIdle
	DemandBatch       = demandBatch
	LaunchBackoffMax  = launchBackoffMax
	SpotReclaims      = spotReclaims
	SpotReclaimWindow = spotReclaimWindow
	ServiceLostAfter  = serviceLostAfter
	DatabaseLostAfter = DatabaseLivenessTimeout + databaseLostGrace
)
