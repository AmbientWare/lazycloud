package hostsession

import (
	"context"
	"crypto/x509"
	"fmt"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func capacityIn(c *hostproto.Capacity) compute.Capacity {
	return compute.Capacity{
		CPUMillis: cpu.Millis(c.GetCpuMillis()), MemoryBytes: c.GetMemoryBytes(),
		GPUType: c.GetGpuType(), GPUCount: int(c.GetGpuCount()), DiskSlots: int(c.GetDiskSlots()),
	}
}

func hostReportIn(req *hostproto.EnrollRequest) compute.HostReport {
	report := compute.HostReport{
		Hostname: req.GetHostname(), Capacity: capacityIn(req.GetCapacity()), Architecture: req.GetArchitecture(),
	}
	for _, c := range req.GetPreflight() {
		report.Preflight = append(report.Preflight, compute.PreflightCheck{
			Name: c.GetName(), OK: c.GetOk(), Message: c.GetMessage(), Severity: c.GetSeverity(), Remediation: c.GetRemediation(),
		})
	}
	return report
}

func (s *Server) enroll(ctx context.Context, req *hostproto.EnrollRequest) (compute.HostID, string, error) {
	report := hostReportIn(req)
	if proof := req.GetCloudIdentity(); proof != nil {
		host, err := uuid.Parse(proof.GetHostId())
		if err != nil {
			return compute.HostID{}, "", status.Error(codes.InvalidArgument, "cloud_identity.host_id is not a UUID")
		}
		return s.compute.EnrollCloud(ctx, compute.HostID(host), compute.IdentityProof{
			URL: proof.GetUrl(), Method: proof.GetMethod(), Headers: proof.GetHeaders(), Body: proof.GetBody(),
		}, report)
	}
	return s.compute.Enroll(ctx, req.GetJoinToken(), report)
}

func gpusOf(r apitypes.Resources) int32 {
	n := int32(0)
	if r.GpuCount != nil {
		n = arith.ClampInt32(*r.GpuCount)
	}
	if n == 0 && r.Gpu != nil && len(*r.Gpu) > 0 {
		n = 1
	}
	return n
}

func sessionOpenIn(hello *hostproto.Hello) compute.SessionOpen {
	open := compute.SessionOpen{
		BootID: hello.GetBootId(), Capacity: capacityIn(hello.GetCapacity()), AgentVersion: hello.GetAgentVersion(),
		AgentUpdatable: hello.GetUpdatable(), SleptSeconds: hello.GetSleptSeconds(), PeerAddress: hello.GetPeerAddress(),
		DatabaseHost: hello.GetDatabaseHost(),
	}
	if open.DatabaseHost {
		open.PeerAddress = ""
	}
	if address, err := netip.ParseAddrPort(hello.GetPodAddress()); err == nil && address.Addr().IsPrivate() && address.Port() != 0 &&
		len(hello.GetPodCertificate()) <= compute.MaxPodCertificate {
		if _, err := x509.ParseCertificate(hello.GetPodCertificate()); err == nil {
			open.Pods = &compute.PodListener{Address: address, Certificate: hello.GetPodCertificate()}
		}
	}
	if rejected := hello.GetRejectedVersion(); rejected != "" {
		open.AgentRejected = &rejected
	}
	if attempt, err := uuid.Parse(hello.GetSleepAttemptId()); err == nil {
		open.SleepAttempt = &attempt
	}
	for _, feature := range hello.GetFeatures() {
		switch feature {
		case hostproto.AgentFeature_AGENT_FEATURE_DATABASE_IDENTITY:
			open.AgentFeatures = append(open.AgentFeatures, compute.AgentDatabaseIdentity)
		case hostproto.AgentFeature_AGENT_FEATURE_DOCKER:
			open.AgentFeatures = append(open.AgentFeatures, compute.AgentDocker)
		case hostproto.AgentFeature_AGENT_FEATURE_CHECKPOINT:
			open.AgentFeatures = append(open.AgentFeatures, compute.AgentCheckpoint)
		case hostproto.AgentFeature_AGENT_FEATURE_UNSPECIFIED:
		}
	}
	return open
}

type reserveAttempt struct {
	request string
	attempt uuid.UUID
	sentAt  time.Time
}

func (sess *session) syncReserve(ctx context.Context) error {
	step, request, err := sess.server.compute.ReserveSync(ctx, sess.host)
	if err != nil {
		return sess.server.grpcError(ctx, err)
	}
	switch step {
	case compute.ReserveRejoin:
		return status.Error(codes.Aborted, "the host is resuming; its next Hello settles the resume")
	case compute.ReserveIdle, compute.ReserveWait:
		sess.reserve = nil
		return nil
	case compute.ReservePrepare:
	}
	if sess.reserve != nil && sess.reserve.request == request.ID && time.Since(sess.reserve.sentAt) < compute.ReserveAttemptTimeout {
		return nil
	}
	attempt := uuid.New()
	msg := &hostproto.ServerMessage{CommandId: "reserve:" + attempt.String(), Body: &hostproto.ServerMessage_PrepareReserve{PrepareReserve: &hostproto.PrepareReserve{
		RequestId: request.ID, AttemptId: attempt.String(), Gpus: arith.ClampInt32(request.GPUs),
	}}}
	if err := sess.stream.Send(msg); err != nil {
		return fmt.Errorf("send prepare reserve: %w", err)
	}
	sess.reserve = &reserveAttempt{request: request.ID, attempt: attempt, sentAt: time.Now()}
	return nil
}

func (sess *session) answerReserve(ctx context.Context, ready *hostproto.ReserveReady) error {
	if sess.reserve == nil || ready.GetAttemptId() != sess.reserve.attempt.String() || ready.GetRequestId() != sess.reserve.request {
		return nil
	}
	verdict, err := sess.server.compute.AnswerReserve(ctx, sess.host, compute.ReserveAnswer{
		RequestID: ready.GetRequestId(), Attempt: sess.reserve.attempt, BootID: ready.GetBootId(), AgentVersion: ready.GetAgentVersion(),
		GPUs: int(ready.GetGpus()), Refused: ready.GetRefused(), Updating: ready.GetUpdating(),
	})
	if err != nil {
		return sess.server.grpcError(ctx, err)
	}
	if verdict == compute.ReserveStale {
		return nil
	}
	sess.reserve = nil
	sess.server.logger.InfoContext(ctx, "reserve answer", "host", sess.host.String(), "verdict", string(verdict), "refused", ready.GetRefused())
	return nil
}

func updateMessage(u *compute.AgentUpdate) *hostproto.ServerMessage {
	return &hostproto.ServerMessage{CommandId: "update:" + u.Version, Body: &hostproto.ServerMessage_Update{Update: &hostproto.UpdateAgent{
		Version: u.Version, Url: u.URL, Sha256: u.SHA256,
	}}}
}
