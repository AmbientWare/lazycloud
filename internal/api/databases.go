package api

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

func (s *server) GetDatabaseOptions(ctx context.Context, _ GetDatabaseOptionsRequestObject) (GetDatabaseOptionsResponseObject, error) {
	ws := workspaceFrom(ctx)
	options, err := s.owners.Databases.Options(ctx, ws.ID)
	if err != nil {
		return nil, err
	}
	out := GetDatabaseOptions200JSONResponse{
		Available: options.Unavailable == nil,
		Sizes:     options.Sizes, DefaultSize: billing.DefaultDatabaseSize,
		Engines: make([]apitypes.DatabaseEngineOption, len(options.Engines)),
		Disk: apitypes.DatabaseDiskOptions{
			MinGib: options.MinVolumeGiB, MaxGib: options.MaxVolumeGiB, DefaultGib: options.DefaultVolumeGiB,
			AutoGrow: apitypes.DatabaseDiskAutoGrow{
				AtPercent: int(options.AutoGrow.AtPercent), StepPercent: int(options.AutoGrow.StepPercent),
				StepMinGib: int(options.AutoGrow.StepMinGiB), WaitHours: int(options.AutoGrow.Wait / time.Hour),
			},
		},
	}
	if u := options.Unavailable; u != nil {
		out.UnavailableReason, out.UnavailableMessage = new(apitypes.DatabaseUnavailableReason(u.Reason)), &u.Message
	}
	for n, e := range options.Engines {
		out.Engines[n] = apitypes.DatabaseEngineOption{Engine: e.Engine, MajorVersion: e.MajorVersion, Port: e.Port}
	}
	return out, nil
}

func (s *server) ListDatabases(ctx context.Context, req ListDatabasesRequestObject) (ListDatabasesResponseObject, error) {
	ws := workspaceFrom(ctx)
	page, err := s.owners.Databases.List(ctx, ws.ID, req.Params.Name, pick.Value(req.Params.Cursor), pick.Or(req.Params.Limit, defaultLimit))
	if err != nil {
		return nil, err
	}
	out, err := s.databasesWithNodes(ctx, ws.ID, page.Databases)
	if err != nil {
		return nil, err
	}
	return ListDatabases200JSONResponse{Databases: out, NextCursor: page.NextCursor}, nil
}

func (s *server) CreateDatabase(ctx context.Context, req CreateDatabaseRequestObject) (CreateDatabaseResponseObject, error) {
	ws := workspaceFrom(ctx)
	body := req.Body
	var db databases.Database
	var err error
	switch {
	case body.RestoreFrom != nil && (body.Engine != nil || body.Mode != nil):
		return nil, fmt.Errorf("%w: a restore takes its engine from the backup and is durable; name neither", errInvalidRequest)
	case body.RestoreFrom != nil:
		db, err = s.owners.Databases.Restore(ctx, ws.ID, databases.RestoreRequest{
			Backup: *body.RestoreFrom, Name: body.Name, Size: body.Size, VolumeGiB: pick.Value(body.DiskGib),
			HighAvailability: pick.Value(body.HighAvailability), Public: pick.Value(body.Public),
		})
	case body.Engine == nil:
		return nil, fmt.Errorf("%w: name the engine of a new database, or the backup to restore from", errInvalidRequest)
	default:
		db, err = s.owners.Databases.Create(ctx, ws.ID, databases.CreateRequest{
			Name: body.Name, Engine: *body.Engine, Size: body.Size,
			Mode: databases.Mode(pick.Or(body.Mode, apitypes.Durable)), VolumeGiB: body.DiskGib,
			HighAvailability: pick.Value(body.HighAvailability), Public: pick.Value(body.Public),
		})
	}
	if err != nil {
		return nil, err
	}
	out, err := s.databaseWithNodes(ctx, db)
	if err != nil {
		return nil, err
	}
	return CreateDatabase201JSONResponse(out), nil
}

func (s *server) GetDatabase(ctx context.Context, req GetDatabaseRequestObject) (GetDatabaseResponseObject, error) {
	ws := workspaceFrom(ctx)
	db, err := s.owners.Databases.Get(ctx, ws.ID, databases.ID(req.Database))
	if err != nil {
		return nil, err
	}
	out, err := s.databaseWithNodes(ctx, db)
	if err != nil {
		return nil, err
	}
	return GetDatabase200JSONResponse(out), nil
}

func (s *server) UpdateDatabase(ctx context.Context, req UpdateDatabaseRequestObject) (UpdateDatabaseResponseObject, error) {
	ws := workspaceFrom(ctx)
	db, err := s.owners.Databases.Update(ctx, ws.ID, databases.ID(req.Database), databases.UpdateRequest{
		Size: req.Body.Size, VolumeGiB: req.Body.DiskGib,
		VolumeAutoGrow: req.Body.DiskAutoGrow, VolumeAutoGrowLimitGiB: req.Body.DiskAutoGrowLimitGib,
		HighAvailability: req.Body.HighAvailability, Public: req.Body.Public, MajorVersion: req.Body.MajorVersion,
	})
	if err != nil {
		return nil, err
	}
	out, err := s.databaseWithNodes(ctx, db)
	if err != nil {
		return nil, err
	}
	return UpdateDatabase200JSONResponse(out), nil
}

func (s *server) DeleteDatabase(ctx context.Context, req DeleteDatabaseRequestObject) (DeleteDatabaseResponseObject, error) {
	ws := workspaceFrom(ctx)
	deleted, err := s.owners.Databases.Delete(ctx, ws.ID, databases.ID(req.Database), pick.Or(req.Params.FinalBackup, true))
	if err != nil {
		return nil, err
	}
	return DeleteDatabase200JSONResponse{FinalBackupId: deleted.FinalBackup, KeptBackupId: deleted.KeptBackup}, nil
}

func (s *server) StartDatabase(ctx context.Context, req StartDatabaseRequestObject) (StartDatabaseResponseObject, error) {
	ws := workspaceFrom(ctx)
	db, err := s.owners.Databases.Start(ctx, ws.ID, databases.ID(req.Database))
	if err != nil {
		return nil, err
	}
	out, err := s.databaseWithNodes(ctx, db)
	if err != nil {
		return nil, err
	}
	return StartDatabase200JSONResponse(out), nil
}

func (s *server) StopDatabase(ctx context.Context, req StopDatabaseRequestObject) (StopDatabaseResponseObject, error) {
	ws := workspaceFrom(ctx)
	db, err := s.owners.Databases.Stop(ctx, ws.ID, databases.ID(req.Database))
	if err != nil {
		return nil, err
	}
	out, err := s.databaseWithNodes(ctx, db)
	if err != nil {
		return nil, err
	}
	return StopDatabase200JSONResponse(out), nil
}

func (s *server) StreamDatabaseLogs(ctx context.Context, req StreamDatabaseLogsRequestObject) (StreamDatabaseLogsResponseObject, error) {
	ws := workspaceFrom(ctx)
	source, err := s.owners.Databases.LogSource(ctx, ws.ID, databases.ID(req.Database))
	if err != nil {
		return nil, err
	}
	p := req.Params
	query := execution.LogQuery{After: pick.Value(p.After), Tail: pick.Value(p.Tail), Follow: pick.Value(p.Follow), Heartbeat: logHeartbeat}
	return ndjson(s, ctx, containerLogOut, func(emit func([]execution.ContainerLogEntry) error) error {
		return s.owners.Databases.StreamLogs(ctx, s.owners.Listener, source, query, emit)
	}, "database log stream", "database", req.Database.String()), nil
}

func (s *server) CreateDatabaseBackup(ctx context.Context, req CreateDatabaseBackupRequestObject) (CreateDatabaseBackupResponseObject, error) {
	ws := workspaceFrom(ctx)
	backup, err := s.owners.Databases.CreateBackup(ctx, ws.ID, databases.ID(req.Database))
	if err != nil {
		return nil, err
	}
	return CreateDatabaseBackup201JSONResponse(backupOut(backup)), nil
}

func (s *server) ListDatabaseBackups(ctx context.Context, req ListDatabaseBackupsRequestObject) (ListDatabaseBackupsResponseObject, error) {
	ws := workspaceFrom(ctx)
	p := req.Params
	page, err := s.owners.Databases.ListBackups(ctx, ws.ID, (*databases.ID)(p.DatabaseId), pick.Value(p.Cursor), pick.Or(p.Limit, defaultLimit))
	if err != nil {
		return nil, err
	}
	out := ListDatabaseBackups200JSONResponse{Backups: make([]apitypes.DatabaseBackup, len(page.Snapshots)), NextCursor: page.NextCursor}
	for n, backup := range page.Snapshots {
		out.Backups[n] = backupOut(backup)
	}
	return out, nil
}

func (s *server) GetDatabaseBackup(ctx context.Context, req GetDatabaseBackupRequestObject) (GetDatabaseBackupResponseObject, error) {
	ws := workspaceFrom(ctx)
	backup, err := s.owners.Databases.GetBackup(ctx, ws.ID, req.Backup)
	if err != nil {
		return nil, err
	}
	return GetDatabaseBackup200JSONResponse(backupOut(backup)), nil
}

func (s *server) DeleteDatabaseBackup(ctx context.Context, req DeleteDatabaseBackupRequestObject) (DeleteDatabaseBackupResponseObject, error) {
	ws := workspaceFrom(ctx)
	if err := s.owners.Databases.DeleteBackup(ctx, ws.ID, req.Backup); err != nil {
		return nil, err
	}
	return DeleteDatabaseBackup204Response{}, nil
}

func (s *server) databaseWithNodes(ctx context.Context, db databases.Database) (apitypes.Database, error) {
	out, err := s.databasesWithNodes(ctx, db.Workspace, []databases.Database{db})
	if err != nil {
		return apitypes.Database{}, err
	}
	return out[0], nil
}

func (s *server) databasesWithNodes(ctx context.Context, workspace identity.WorkspaceID, dbs []databases.Database) ([]apitypes.Database, error) {
	ids := make([]databases.ID, len(dbs))
	for n, db := range dbs {
		ids[n] = db.ID
	}
	nodes, err := s.owners.Databases.Nodes(ctx, workspace, ids...)
	if err != nil {
		return nil, err
	}
	out := make([]apitypes.Database, len(dbs))
	for n, db := range dbs {
		out[n] = databaseOut(db)
		listed := make([]apitypes.DatabaseNode, len(nodes[db.ID]))
		for i, node := range nodes[db.ID] {
			listed[i] = apitypes.DatabaseNode{Role: apitypes.DatabaseNodeRole(node.Role), Phase: apitypes.DatabasePhase(node.Status.Phase), AvailabilityZone: node.Zone}
			if node.Role == databases.RoleStandby {
				listed[i].Streaming = &node.Streaming
			}
			if node.Streaming {
				listed[i].LagBytes = &node.LagBytes
			}
		}
		out[n].Nodes = &listed
	}
	return out, nil
}

func databaseOut(db databases.Database) apitypes.Database {
	out := apitypes.Database{
		Id: uuid.UUID(db.ID), Name: db.Name, Engine: db.Engine, MajorVersion: db.MajorVersion, Mode: apitypes.DatabaseMode(db.Mode),
		Size: db.Size, CpuMillis: int(db.CPUMillis), MemoryBytes: db.MemoryBytes,
		Status: apitypes.DatabaseStatus{
			Phase: apitypes.DatabasePhase(db.Status.Phase), Message: pick.NilIfZero(db.Status.Message),
			Since: db.Status.Since, RetryAt: db.Status.RetryAt,
		},
		RestoredFrom: db.RestoredFrom, WorkloadId: uuid.UUID(db.Workload), ContainerId: (*uuid.UUID)(db.Container), CreatedAt: db.CreatedAt,
		HighAvailability: db.HighAvailability,
		Public:           &db.Public, PublicHost: db.PublicHost, PublicPort: db.PublicPort, PublicReadHost: db.PublicReadHost,
		UpgradeFailure: pick.NilIfZero(db.UpgradeFailure),
	}
	if db.HighAvailability {
		out.SyncState = (*apitypes.DatabaseSyncState)(db.SyncState)
	}
	if db.Status.Reason != databases.ReasonNone {
		out.Status.Reason = new(apitypes.DatabaseStatusReason(db.Status.Reason))
	}
	if db.Volume != nil {
		out.Disk = &apitypes.DatabaseDisk{
			SizeGib: db.Volume.SizeGiB, TargetGib: db.Volume.TargetGiB,
			UsedBytes: pick.NilIfZero(db.Volume.UsedBytes), AutoGrowLimitGib: db.Volume.AutoGrowLimitGiB,
		}
	}
	return out
}

func (s *server) ListDatabaseCredentials(ctx context.Context, req ListDatabaseCredentialsRequestObject) (ListDatabaseCredentialsResponseObject, error) {
	ws := workspaceFrom(ctx)
	p := req.Params
	page, err := s.owners.Databases.ListCredentials(ctx, ws.ID, databases.ID(req.Database), pick.Value(p.Cursor), pick.Or(p.Limit, defaultLimit))
	if err != nil {
		return nil, err
	}
	out := ListDatabaseCredentials200JSONResponse{Credentials: make([]apitypes.DatabaseCredential, len(page.Credentials)), NextCursor: page.NextCursor}
	for n, c := range page.Credentials {
		out.Credentials[n] = credentialOut(c)
	}
	return out, nil
}

func (s *server) CreateDatabaseCredential(ctx context.Context, req CreateDatabaseCredentialRequestObject) (CreateDatabaseCredentialResponseObject, error) {
	ws := workspaceFrom(ctx)
	access := pick.Or(req.Body.Access, apitypes.CredentialReadWrite)
	c, err := s.owners.Databases.CreateCredential(ctx, ws.ID, databases.ID(req.Database), databases.CredentialName(req.Body.Name), databases.Access(access))
	if err != nil {
		return nil, err
	}
	return CreateDatabaseCredential201JSONResponse(credentialOut(c)), nil
}

func (s *server) GetDatabaseCredential(ctx context.Context, req GetDatabaseCredentialRequestObject) (GetDatabaseCredentialResponseObject, error) {
	ws := workspaceFrom(ctx)
	c, err := s.owners.Databases.GetCredential(ctx, ws.ID, databases.ID(req.Database), databases.CredentialName(req.Credential))
	if err != nil {
		return nil, err
	}
	return GetDatabaseCredential200JSONResponse(credentialOut(c)), nil
}

func (s *server) RotateDatabaseCredential(ctx context.Context, req RotateDatabaseCredentialRequestObject) (RotateDatabaseCredentialResponseObject, error) {
	ws := workspaceFrom(ctx)
	rotation, err := s.owners.Databases.RotateCredential(ctx, ws.ID, databases.ID(req.Database), databases.CredentialName(req.Credential))
	if err != nil {
		return nil, err
	}
	out := RotateDatabaseCredential200JSONResponse{
		Credential: credentialOut(rotation.Credential), RestartedWorkloads: make([]apitypes.WorkloadRef, len(rotation.Restarted)),
	}
	for n, w := range rotation.Restarted {
		out.RestartedWorkloads[n] = apitypes.WorkloadRef{App: w.App, Kind: apitypes.WorkloadKind(w.Kind), Name: w.Workload}
	}
	return out, nil
}

func (s *server) DeleteDatabaseCredential(ctx context.Context, req DeleteDatabaseCredentialRequestObject) (DeleteDatabaseCredentialResponseObject, error) {
	ws := workspaceFrom(ctx)
	if err := s.owners.Databases.DeleteCredential(ctx, ws.ID, databases.ID(req.Database), databases.CredentialName(req.Credential)); err != nil {
		return nil, err
	}
	return DeleteDatabaseCredential204Response{}, nil
}

func credentialOut(c databases.Credential) apitypes.DatabaseCredential {
	held := make([]apitypes.DatabaseCredentialSecret, len(c.Secrets))
	for n, secret := range c.Secrets {
		held[n] = apitypes.DatabaseCredentialSecret{Name: secret.Name, Holds: apitypes.DatabaseCredentialSecretHolds(secret.Holds)}
	}
	return apitypes.DatabaseCredential{
		Secrets: held,
		Name:    string(c.Name), Access: apitypes.DatabaseCredentialAccess(c.Access), Default: c.Default, Username: c.Username,
		State: apitypes.DatabaseCredentialState(c.State), Message: pick.NilIfZero(c.Message),
		UrlSecret: c.PublicURLSecret, ReadUrlSecret: c.PublicReadURLSecret, CreatedAt: c.CreatedAt, RotatedAt: c.RotatedAt,
	}
}

func backupOut(b databases.Backup) apitypes.DatabaseBackup {
	return apitypes.DatabaseBackup{
		Id: b.ID, DatabaseId: b.Database, DatabaseName: b.DatabaseName, Engine: apitypes.DatabaseEngine(b.Engine),
		MajorVersion: int(b.MajorVersion), Kind: apitypes.DatabaseBackupKind(b.Kind), State: apitypes.DatabaseBackupState(b.State),
		CreatedAt: b.TakenAt, ExpiresAt: b.ExpiresAt, SizeBytes: b.Bytes, DataBytes: b.DataBytes,
	}
}
