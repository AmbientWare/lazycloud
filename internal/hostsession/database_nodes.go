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

// DatabaseNodeHold is how long DatabaseNode keeps a report whose node
// already holds its directive before answering with the same one.
const DatabaseNodeHold = 20 * time.Second

// DatabaseNode records a database node's report and answers with its
// directive: at once when the node holds another or its request to rebuild
// was recorded, otherwise when a databases.Channel notification of the
// node's database changes it or Config.DatabaseNodeHold ends.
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
		Rebuild: req.GetRebuild(),
	}
	if role, known := nodeRole(req.GetRole()); known && req.GetEngineUp() {
		report.Role = &role
	}
	node, err := owner.ReportNode(ctx, host, container, report)
	if err != nil {
		return nil, s.nodeError(ctx, err)
	}
	if node.Rebuild {
		answer := directiveMessage(node.Directive)
		answer.Rebuild = true
		return answer, nil
	}
	if report.Held == nil || *report.Held != node.Directive {
		return directiveMessage(node.Directive), nil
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
			return directiveMessage(node.Directive), nil
		}
		select {
		case <-ctx.Done():
			return nil, s.grpcError(ctx, ctx.Err())
		case <-hold.C:
			return directiveMessage(node.Directive), nil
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
		PrimaryHost: held.GetPrimaryHost(), PrimaryPort: int(held.GetPrimaryPort()),
	}
}

func directiveMessage(d databases.NodeDirective) *hostproto.DatabaseNodeDirective {
	role := hostproto.DatabaseRole_DATABASE_ROLE_PRIMARY
	if d.Role == databases.RoleStandby {
		role = hostproto.DatabaseRole_DATABASE_ROLE_STANDBY
	}
	return &hostproto.DatabaseNodeDirective{
		Epoch: d.Epoch, Role: role, Sync: d.Sync, Standby: d.Standby, PrimaryHost: d.PrimaryHost, PrimaryPort: arith.ClampInt32(d.PrimaryPort),
	}
}
