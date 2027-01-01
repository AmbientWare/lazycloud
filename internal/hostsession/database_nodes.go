package hostsession

import (
	"context"
	"errors"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const DatabaseNodeHold = 20 * time.Second

func (s *Server) DatabaseNode(ctx context.Context, req *hostproto.DatabaseNodeReport) (*hostproto.DatabaseNodeDirective, error) {
	owner := s.config.Databases
	if owner == nil {
		return nil, status.Error(codes.Unimplemented, "this server runs no databases")
	}
	ctx, cancel := s.withLifetime(ctx)
	defer cancel()
	container, err := parseContainer(req.GetContainerId())
	if err != nil {
		return nil, err
	}
	host := hostFrom(ctx)
	report := databases.NodeReport{
		Sequence: req.GetSequence(), Held: heldDirective(req.GetHeld()),
		PeerConnected: req.GetPeerConnected(), PeerSync: req.GetPeerSync(), LagBytes: req.GetLagBytes(),
		Rebuild: req.GetRebuild(), CredentialsApplied: req.GetCredentialsApplied(), CredentialsFailed: req.GetCredentialsFailed(),
		VolumeUsedBytes: max(req.GetVolumeUsedBytes(), 0), VolumeTotalBytes: max(req.GetVolumeTotalBytes(), 0),
		MemoryUsedBytes: max(req.GetMemoryUsedBytes(), 0),
	}
	if role, known := nodeRole(req.GetRole()); known && req.GetEngineUp() {
		report.Role = &role
	}
	node, err := owner.ReportNode(ctx, host, container, report)
	if err != nil {
		return nil, s.nodeError(ctx, err)
	}
	if node.Rebuild {
		answer := directiveMessage(node)
		answer.Rebuild = true
		return answer, nil
	}
	if report.Held == nil || *report.Held != node.Directive {
		return directiveMessage(node), nil
	}
	changed, unsubscribe := s.listener.Subscribe(databases.Channel, node.Database.String())
	defer unsubscribe()
	hold := time.NewTimer(s.config.DatabaseNodeHold)
	defer hold.Stop()
	for {
		if node, err = owner.NodeDirective(ctx, host, container); err != nil {
			return nil, s.nodeError(ctx, err)
		}
		if *report.Held != node.Directive {
			return directiveMessage(node), nil
		}
		select {
		case <-ctx.Done():
			return nil, s.grpcError(ctx, ctx.Err())
		case <-hold.C:
			return directiveMessage(node), nil
		case <-changed:
		}
	}
}

func (s *Server) nodeError(ctx context.Context, err error) error {
	if errors.Is(err, databases.ErrNotNode) {
		return status.Error(codes.PermissionDenied, "the container is not a database node on this host")
	}
	return s.grpcError(ctx, err)
}

func nodeRole(role hostproto.DatabaseRole) (databases.Role, bool) {
	switch role {
	case hostproto.DatabaseRole_DATABASE_ROLE_PRIMARY:
		return databases.RolePrimary, true
	case hostproto.DatabaseRole_DATABASE_ROLE_STANDBY:
		return databases.RoleStandby, true
	case hostproto.DatabaseRole_DATABASE_ROLE_UNSPECIFIED:
	}
	return "", false
}

func heldDirective(held *hostproto.DatabaseNodeDirective) *databases.NodeDirective {
	role, known := nodeRole(held.GetRole())
	if held == nil || !known {
		return nil
	}
	return &databases.NodeDirective{
		Epoch: held.GetEpoch(), Role: role, Sync: held.GetSync(), Standby: held.GetStandby(),
		PrimaryHost: held.GetPrimaryHost(), PrimaryPort: int(held.GetPrimaryPort()), CredentialsVersion: held.GetCredentialsVersion(),
	}
}

func directiveMessage(node databases.NodeOrders) *hostproto.DatabaseNodeDirective {
	d := node.Directive
	role := hostproto.DatabaseRole_DATABASE_ROLE_PRIMARY
	if d.Role == databases.RoleStandby {
		role = hostproto.DatabaseRole_DATABASE_ROLE_STANDBY
	}
	held := &hostproto.DatabaseNodeSecrets{
		EnginePassword: node.Secrets.EnginePassword, ReplicationPassword: node.Secrets.ReplicationPassword, Credentials: make([]*hostproto.DatabaseCredential, len(node.Secrets.Credentials)),
	}
	for n, c := range node.Secrets.Credentials {
		held.Credentials[n] = &hostproto.DatabaseCredential{Username: c.Username, Access: accessMessage(c.Access), Verifier: c.Verifier, Id: c.ID.String()}
	}
	return &hostproto.DatabaseNodeDirective{
		Epoch: d.Epoch, Role: role, Sync: d.Sync, Standby: d.Standby, PrimaryHost: d.PrimaryHost, PrimaryPort: arith.ClampInt32(d.PrimaryPort),
		CredentialsVersion: d.CredentialsVersion, Secrets: held,
	}
}

func accessMessage(access databases.Access) hostproto.DatabaseAccess {
	switch access {
	case databases.AccessAdmin:
		return hostproto.DatabaseAccess_DATABASE_ACCESS_ADMIN
	case databases.AccessReadWrite:
		return hostproto.DatabaseAccess_DATABASE_ACCESS_READ_WRITE
	case databases.AccessReadOnly:
		return hostproto.DatabaseAccess_DATABASE_ACCESS_READ_ONLY
	}
	return hostproto.DatabaseAccess_DATABASE_ACCESS_UNSPECIFIED
}
