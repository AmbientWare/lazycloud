package edge

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

// leadAnswerWait bounds how long the lead may take to accept a Lease call
// before another edge takes the lead from it.
const leadAnswerWait = 2 * time.Second

var (
	errLeadSilent = errors.New("the lead edge does not answer")
	errNotLead    = errors.New("the edge asked for a slot no longer leads")
)

type edgePeer struct {
	id      uuid.UUID
	address string
	// leading ends once this edge reads that another edge leads.
	leading  context.Context
	replaced context.CancelFunc
}

func (e *Edge) lead(ctx context.Context) (edgePeer, error) {
	e.relay.mu.Lock()
	known := e.relay.lead
	e.relay.mu.Unlock()
	if known != nil {
		return *known, nil
	}
	return e.readLead(ctx)
}

// readLead reads the lead from PostgreSQL, claiming it when there is none.
// An edge that has not registered yet cannot claim, and with no lead to
// ask it keeps its own lines until it has.
func (e *Edge) readLead(ctx context.Context) (edgePeer, error) {
	row, err := e.queries.LeadEdge(ctx, e.id)
	lead := edgePeer{id: row.ID, address: row.RelayAddress}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		lead = edgePeer{id: e.id}
	case err != nil:
		return edgePeer{}, fmt.Errorf("read the lead edge: %w", err)
	}
	e.relay.mu.Lock()
	defer e.relay.mu.Unlock()
	if known := e.relay.lead; known != nil {
		if known.id == lead.id {
			return *known, nil
		}
		known.replaced()
	}
	lead.leading, lead.replaced = context.WithCancel(context.WithoutCancel(ctx))
	e.relay.lead = &lead
	return lead, nil
}

func (e *Edge) takeLead(ctx context.Context, silent uuid.UUID) error {
	e.logger.WarnContext(ctx, "the lead edge does not answer; taking the lead", "edge_id", silent)
	if err := e.queries.TakeLead(ctx, TakeLeadParams{EdgeID: e.id, Silent: silent}); err != nil {
		return fmt.Errorf("take the lead: %w", err)
	}
	_, err := e.readLead(ctx)
	return err
}

func (e *Edge) leaseFrom(ctx context.Context, lead edgePeer, t target, deadline time.Time) (*lease, error) {
	conn, err := e.relay.inClusterConn(lead.address)
	if err != nil {
		return nil, err
	}
	request := &hostproto.LeaseRequest{
		WorkspaceId: uuid.UUID(t.workload.workspace).String(), ReleaseId: t.release.id.String(),
		Latest: t.latest, WaitMillis: time.Until(deadline).Milliseconds(),
	}
	if t.container != nil {
		request.ContainerId = t.container.String()
	}
	callCtx, cancel := context.WithCancel(ctx)
	// A lead that vanished never ends the call; reading another lead does.
	stop := context.AfterFunc(lead.leading, cancel) //nolint:contextcheck // The lead's term, which no request's context bounds.
	end := func() {
		stop()
		cancel()
	}
	stream, grant, err := askLead(e.asEdge(callCtx), cancel, hostproto.NewEdgeRelayClient(conn), request)
	var container, host uuid.UUID
	if err == nil {
		container, host, err = grantedSlot(grant)
	}
	if err != nil {
		end()
		switch {
		case ctx.Err() != nil:
			return nil, fmt.Errorf("wait for a container: %w", ctx.Err())
		case lead.leading.Err() != nil:
			return nil, errNotLead
		}
		return nil, err
	}
	return &lease{container: container, host: host, traceparent: grant.GetTraceparent(), cold: grant.GetCold(), done: func(refused, gone bool) {
		if refused {
			// The lead has the refusal once it ends the call, so the next
			// slot asked of it is another container's.
			_ = stream.Send(&hostproto.LeaseUp{Body: &hostproto.LeaseUp_Refused{Refused: &hostproto.LeaseRefused{Gone: gone}}})
			_ = stream.CloseSend()
			_, _ = stream.Recv()
		}
		end()
	}}, nil
}

// askLead opens the Lease call and waits for the lead's grant. cancel ends
// the call; a lead that has not accepted it within leadAnswerWait is silent.
func askLead(ctx context.Context, cancel context.CancelFunc, lead hostproto.EdgeRelayClient, request *hostproto.LeaseRequest) (hostproto.EdgeRelay_LeaseClient, *hostproto.LeaseGrant, error) {
	unanswered := time.AfterFunc(leadAnswerWait, cancel)
	stream, err := lead.Lease(ctx)
	if err == nil {
		_, err = stream.Header()
	}
	if !unanswered.Stop() {
		return nil, nil, errLeadSilent
	}
	var down *hostproto.LeaseDown
	if err == nil {
		// A call the lead already ended refuses the send; Recv has its status.
		_ = stream.Send(&hostproto.LeaseUp{Body: &hostproto.LeaseUp_Request{Request: request}})
		down, err = stream.Recv()
	}
	switch {
	case status.Code(err) == codes.Unavailable:
		return nil, nil, errLeadSilent
	case status.Code(err) == codes.FailedPrecondition:
		return nil, nil, errNotLead
	case err != nil:
		return nil, nil, fmt.Errorf("take a slot from the lead edge: %w", err)
	case down.GetGrant() == nil:
		return nil, nil, denied(down.GetDenial())
	}
	return stream, down.GetGrant(), nil
}

func grantedSlot(grant *hostproto.LeaseGrant) (container, host uuid.UUID, err error) {
	if container, err = uuid.Parse(grant.GetContainerId()); err == nil {
		host, err = uuid.Parse(grant.GetHostId())
	}
	if err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("the lead edge granted a slot without a container and host: %w", err)
	}
	return container, host, nil
}

func denialOf(err error) *hostproto.LeaseDenial {
	var failed *releaseFailedError
	var refused *apitypes.Error
	switch {
	case errors.Is(err, errTooManyWait):
		return &hostproto.LeaseDenial{Kind: hostproto.LeaseDenialKind_LEASE_DENIAL_KIND_LINE_FULL}
	case errors.Is(err, errNoCapacity):
		return &hostproto.LeaseDenial{Kind: hostproto.LeaseDenialKind_LEASE_DENIAL_KIND_TIMED_OUT}
	case errors.As(err, &failed):
		return &hostproto.LeaseDenial{Kind: hostproto.LeaseDenialKind_LEASE_DENIAL_KIND_RELEASE_FAILED, Message: failed.reason}
	case errors.As(err, &refused):
		return &hostproto.LeaseDenial{Kind: hostproto.LeaseDenialKind_LEASE_DENIAL_KIND_NOT_ADMITTED, Code: string(refused.Code), Message: refused.Message}
	}
	return nil
}

func denied(d *hostproto.LeaseDenial) error {
	switch d.GetKind() {
	case hostproto.LeaseDenialKind_LEASE_DENIAL_KIND_LINE_FULL:
		return errTooManyWait
	case hostproto.LeaseDenialKind_LEASE_DENIAL_KIND_TIMED_OUT:
		return errNoCapacity
	case hostproto.LeaseDenialKind_LEASE_DENIAL_KIND_RELEASE_FAILED:
		return &releaseFailedError{reason: d.GetMessage()}
	case hostproto.LeaseDenialKind_LEASE_DENIAL_KIND_NOT_ADMITTED:
		return &apitypes.Error{Code: apitypes.ErrorCode(d.GetCode()), Message: d.GetMessage()}
	case hostproto.LeaseDenialKind_LEASE_DENIAL_KIND_UNSPECIFIED:
	}
	return errors.New("the lead edge answered a slot request with neither a slot nor a reason")
}

// Lease lends another edge one request slot of a release's containers and
// counts it taken until the call ends.
func (s *RelayServer) Lease(stream hostproto.EdgeRelay_LeaseServer) error {
	ctx := stream.Context()
	if err := s.authenticate(ctx); err != nil {
		return err
	}
	e := s.edge
	lead, err := e.lead(ctx)
	if err == nil && lead.id != e.id {
		lead, err = e.readLead(ctx)
	}
	switch {
	case err != nil:
		return status.Error(codes.Internal, err.Error())
	case lead.id != e.id:
		return status.Error(codes.FailedPrecondition, errNotLead.Error())
	}
	if err := stream.SendHeader(nil); err != nil {
		return status.Error(codes.Canceled, "the asking edge left")
	}
	up, err := stream.Recv()
	if err != nil {
		return status.Error(codes.Canceled, "the asking edge left")
	}
	request := up.GetRequest()
	workspace, werr := uuid.Parse(request.GetWorkspaceId())
	release, rerr := uuid.Parse(request.GetReleaseId())
	var container *uuid.UUID
	var cerr error
	if raw := request.GetContainerId(); raw != "" {
		var id uuid.UUID
		id, cerr = uuid.Parse(raw)
		container = &id
	}
	if err := errors.Join(werr, rerr, cerr); err != nil {
		return status.Error(codes.InvalidArgument, "the slot request names no workspace, release or container: "+err.Error())
	}
	r, err := e.release(ctx, release)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	t := target{workload: &workload{id: r.workload, workspace: identity.WorkspaceID(workspace)}, release: r, latest: request.GetLatest(), container: container}
	l, err := e.acquireHere(ctx, t, time.Now().Add(time.Duration(request.GetWaitMillis())*time.Millisecond))
	if err != nil {
		denial := denialOf(err)
		if denial == nil {
			return status.Error(codes.Internal, err.Error())
		}
		_ = stream.Send(&hostproto.LeaseDown{Body: &hostproto.LeaseDown_Denial{Denial: denial}})
		return nil
	}
	defer l.end()
	if err := stream.Send(&hostproto.LeaseDown{Body: &hostproto.LeaseDown_Grant{Grant: &hostproto.LeaseGrant{
		ContainerId: l.container.String(), HostId: l.host.String(), Traceparent: l.traceparent, Cold: l.cold,
	}}}); err != nil {
		return status.Error(codes.Canceled, "the asking edge left")
	}
	if up, err := stream.Recv(); err == nil && up.GetRefused() != nil {
		l.refused(up.GetRefused().GetGone())
	}
	return nil
}
