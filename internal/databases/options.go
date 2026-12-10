package databases

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

type UnavailableReason string

const (
	NoCloudFleet        UnavailableReason = "no_cloud_fleet"
	AccountLacksVolumes UnavailableReason = "account_lacks_volumes"
	// AccountNotAuthorized: compute refuses the workspace's connection.
	AccountNotAuthorized UnavailableReason = "account_not_authorized"
)

type Unavailable struct {
	Reason  UnavailableReason
	Message string
}

type EngineOption struct {
	Engine       apitypes.DatabaseEngine
	MajorVersion int
	Port         int
}

// SizeOption is a size and what the workspace pays for a database of it
// running for a month, without its volume and backups.
type SizeOption struct {
	compute.DatabaseSize
	MonthlyNanos                 int64
	HighAvailabilityMonthlyNanos int64
}

type Options struct {
	// Unavailable is why the workspace cannot create a database, or nil.
	Unavailable      *Unavailable
	Sizes            []SizeOption
	Engines          []EngineOption
	MinVolumeGiB     int
	MaxVolumeGiB     int
	DefaultVolumeGiB int
}

func (d *Databases) Options(ctx context.Context, workspace identity.WorkspaceID) (Options, error) {
	sizes, err := d.sizeOptions(ctx, workspace)
	if err != nil {
		return Options{}, err
	}
	out := Options{
		Sizes:        sizes,
		MinVolumeGiB: int(d.config.MinVolumeGiB), MaxVolumeGiB: int(d.config.MaxVolumeGiB), DefaultVolumeGiB: int(d.config.DefaultVolumeGiB),
	}
	for _, name := range engineNames() {
		e, err := engineOf(name)
		if err != nil {
			return Options{}, err
		}
		out.Engines = append(out.Engines, EngineOption{Engine: e.name, MajorVersion: int(e.major), Port: e.port})
	}
	switch err := d.supported(ctx, workspace); {
	case errors.Is(err, ErrUnsupported):
		out.Unavailable = &Unavailable{Reason: NoCloudFleet, Message: err.Error()}
	case errors.Is(err, ErrNoVolumeCapability):
		out.Unavailable = &Unavailable{Reason: AccountLacksVolumes, Message: err.Error()}
	case apitypes.CodeOf(err) == apitypes.Conflict:
		refusal, _ := errors.AsType[*apitypes.Error](err)
		out.Unavailable = &Unavailable{Reason: AccountNotAuthorized, Message: refusal.Message}
	case err != nil:
		return Options{}, err
	}
	return out, nil
}

// sizeOptions prices each size for whoever owns the hosts the workspace's
// databases run on.
func (d *Databases) sizeOptions(ctx context.Context, workspace identity.WorkspaceID) ([]SizeOption, error) {
	owner := billing.OwnerPlatformFleet
	switch connection, err := d.queries.WorkspaceConnection(ctx, uuid.UUID(workspace)); {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, ErrNotFound
	case err != nil:
		return nil, fmt.Errorf("read workspace connection: %w", err)
	case connection != nil:
		owner = billing.OwnerConnectedCloud
	}
	return SizePrices(time.Now(), owner)
}

// SizePrices prices each size, smallest first, at the rates in force at t
// on owner's hosts. It is empty at a t before databases had their own
// rates.
func SizePrices(t time.Time, owner billing.BillingOwner) ([]SizeOption, error) {
	priced, err := billing.DatabasesPriced(t)
	if err != nil {
		return nil, apitypes.Invalid("%s", err)
	}
	if !priced {
		return []SizeOption{}, nil
	}
	sizes := compute.DatabaseSizes()
	out := make([]SizeOption, len(sizes))
	for n, size := range sizes {
		primary, err := billing.DatabaseMonthNanos(t, owner, false, size.CPUMillis, size.MemoryBytes)
		if err != nil {
			return nil, err
		}
		standby, err := billing.DatabaseMonthNanos(t, owner, true, size.CPUMillis, size.MemoryBytes)
		if err != nil {
			return nil, err
		}
		out[n] = SizeOption{DatabaseSize: size, MonthlyNanos: primary, HighAvailabilityMonthlyNanos: primary + standby}
	}
	return out, nil
}
