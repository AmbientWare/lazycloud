package databases

import (
	"context"
	"errors"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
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

type Options struct {
	// Unavailable is why the workspace cannot create a database, or nil.
	Unavailable      *Unavailable
	Sizes            []compute.DatabaseSize
	Engines          []EngineOption
	MinVolumeGiB     int
	MaxVolumeGiB     int
	DefaultVolumeGiB int
	MaxReplicas      int
	ReplicaZones     []ReplicaZone
}

func (d *Databases) Options(ctx context.Context, workspace identity.WorkspaceID) (Options, error) {
	out := Options{
		Sizes:        compute.DatabaseSizes(),
		MinVolumeGiB: int(d.config.MinVolumeGiB), MaxVolumeGiB: int(d.config.MaxVolumeGiB), DefaultVolumeGiB: int(d.config.DefaultVolumeGiB),
		MaxReplicas: MaxReplicas, ReplicaZones: replicaZones(),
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
