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
	"github.com/AmbientWare/lazycloud/internal/identity"
)

type UnavailableReason string

const (
	NoCloudFleet      UnavailableReason = "no_cloud_fleet"
	AccountLacksDisks UnavailableReason = "account_lacks_disks"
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

type Options struct {
	// Unavailable is why the workspace cannot create a database, or nil.
	Unavailable      *Unavailable
	Sizes            []apitypes.DatabaseSize
	Engines          []EngineOption
	MinVolumeGiB     int
	MaxVolumeGiB     int
	DefaultVolumeGiB int
	AutoGrow         AutoGrow
}

func (d *Databases) Options(ctx context.Context, workspace identity.WorkspaceID) (Options, error) {
	sizes, err := d.sizeOptions(ctx, workspace)
	if err != nil {
		return Options{}, err
	}
	out := Options{
		Sizes:        sizes,
		MinVolumeGiB: int(d.config.MinVolumeGiB), MaxVolumeGiB: int(d.config.MaxVolumeGiB), DefaultVolumeGiB: int(d.config.DefaultVolumeGiB),
		AutoGrow: d.config.AutoGrow,
	}
	for _, name := range engineNames() {
		e, err := d.config.Images.newest(name)
		if err != nil {
			return Options{}, err
		}
		out.Engines = append(out.Engines, EngineOption{Engine: e.name, MajorVersion: int(e.major), Port: e.port})
	}
	switch err := d.supported(ctx, workspace); {
	case errors.Is(err, ErrUnsupported):
		out.Unavailable = &Unavailable{Reason: NoCloudFleet, Message: err.Error()}
	case errors.Is(err, ErrNoVolumeCapability):
		out.Unavailable = &Unavailable{Reason: AccountLacksDisks, Message: err.Error()}
	case apitypes.CodeOf(err) == apitypes.Conflict:
		refusal, _ := errors.AsType[*apitypes.Error](err)
		out.Unavailable = &Unavailable{Reason: AccountNotAuthorized, Message: refusal.Message}
	case err != nil:
		return Options{}, err
	}
	return out, nil
}

func (d *Databases) sizeOptions(ctx context.Context, workspace identity.WorkspaceID) ([]apitypes.DatabaseSize, error) {
	owner := billing.OwnerPlatformFleet
	switch connection, err := d.queries.WorkspaceConnection(ctx, uuid.UUID(workspace)); {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, ErrNotFound
	case err != nil:
		return nil, fmt.Errorf("read workspace connection: %w", err)
	case connection != nil:
		owner = billing.OwnerConnectedCloud
	}
	return billing.DatabaseSizePrices(time.Now(), owner)
}
