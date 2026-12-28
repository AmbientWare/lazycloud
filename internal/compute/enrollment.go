package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// Capacity is what a host offers to containers.
type Capacity struct {
	CPUMillis   cpu.Millis
	MemoryBytes int64
	GPUType     string
	GPUCount    int
	// DiskSlots is how many disks the host holds at once.
	DiskSlots int
}

// HostReport is what a host states about itself when it enrolls.
type HostReport struct {
	Hostname     string
	Capacity     Capacity
	Architecture string
	Preflight    []PreflightCheck
}

func (r HostReport) architecture() string {
	if r.Architecture == "arm64" {
		return "arm64"
	}
	return "amd64"
}

type enrollment struct {
	token        string
	tokenHash    []byte
	gpuCount     int32
	architecture string
	preflight    []byte
}

func newEnrollment(report HostReport) (enrollment, error) {
	token, digest, err := identity.NewToken()
	if err != nil {
		return enrollment{}, err
	}
	preflight, err := json.Marshal(pick.NonNil(report.Preflight))
	if err != nil {
		return enrollment{}, fmt.Errorf("encode preflight: %w", err)
	}
	gpus, err := reportedCount(report.Capacity.GPUCount, "GPUs")
	if err != nil {
		return enrollment{}, err
	}
	return enrollment{
		token: token, tokenHash: digest, gpuCount: gpus, architecture: report.architecture(), preflight: preflight,
	}, nil
}

func reportedCount(n int, what string) (int32, error) {
	if n < 0 || n > math.MaxInt32 {
		return 0, fmt.Errorf("the host reported %d %s", n, what)
	}
	return int32(n), nil
}

// CreateJoinToken issues a single-use token that enrolls one platform host
// before ttl passes.
func (c *Compute) CreateJoinToken(ctx context.Context, ttl time.Duration) (string, time.Time, error) {
	token, digest, err := identity.NewToken()
	if err != nil {
		return "", time.Time{}, err
	}
	expires, err := c.queries.InsertJoinToken(ctx, InsertJoinTokenParams{TokenHash: digest, TtlSeconds: ttl.Seconds()})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("insert join token: %w", err)
	}
	return token, expires, nil
}

// Enroll spends a join token and registers the host. A machine token binds
// the host to its machine; a platform token creates a platform host. The
// host token is returned once; the host presents it on every later call. A
// machine whose error-severity preflight check failed is enrolled as failed
// so its owner sees why, and never takes work.
func (c *Compute) Enroll(ctx context.Context, joinToken string, report HostReport) (HostID, string, error) {
	e, err := newEnrollment(report)
	if err != nil {
		return HostID{}, "", fmt.Errorf("enroll: %w", err)
	}
	var id uuid.UUID
	err = pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		used, err := q.UseJoinToken(ctx, identity.HashToken(joinToken))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidJoinToken
		}
		if err != nil {
			return fmt.Errorf("use join token: %w", err)
		}
		if used.HostID == nil {
			id, err = q.InsertPlatformHost(ctx, InsertPlatformHostParams{
				Name: report.Hostname, TokenHash: e.tokenHash,
				CpuMillis: report.Capacity.CPUMillis, MemoryBytes: report.Capacity.MemoryBytes,
				GpuType: report.Capacity.GPUType, GpuCount: e.gpuCount, Architecture: e.architecture, Preflight: e.preflight,
			})
			if err != nil {
				return fmt.Errorf("insert host: %w", err)
			}
			return nil
		}
		phase, message, failure := PhaseJoining, PhaseJoining.Message(), (*string)(nil)
		if failed := failedChecks(report.Preflight); len(failed) > 0 {
			phase, message = PhaseFailed, strings.Join(failed, "; ")
			failure = new(string(FailurePreflight))
		}
		id, err = q.EnrollMachine(ctx, EnrollMachineParams{
			ID: *used.HostID, TokenHash: e.tokenHash, Phase: string(phase), PhaseMessage: message, Failure: failure,
			CpuMillis: report.Capacity.CPUMillis, MemoryBytes: report.Capacity.MemoryBytes,
			GpuType: report.Capacity.GPUType, GpuCount: e.gpuCount, Architecture: e.architecture, Preflight: e.preflight,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidJoinToken
		}
		if err != nil {
			return fmt.Errorf("enroll machine: %w", err)
		}
		return notifyMachines(ctx, tx, id)
	})
	if err != nil {
		return HostID{}, "", fmt.Errorf("enroll: %w", err)
	}
	return HostID(id), e.token, nil
}

func failedChecks(checks []PreflightCheck) []string {
	var out []string
	for _, c := range checks {
		if !c.OK && c.Severity == "error" {
			out = append(out, c.Message)
		}
	}
	return out
}

// AuthenticateHost resolves a host token.
func (c *Compute) AuthenticateHost(ctx context.Context, token string) (HostID, error) {
	id, err := c.queries.HostByToken(ctx, identity.HashToken(token))
	if errors.Is(err, pgx.ErrNoRows) {
		return HostID{}, ErrUnknownHost
	}
	if err != nil {
		return HostID{}, fmt.Errorf("authenticate host: %w", err)
	}
	return HostID(id), nil
}

type SessionEpoch int64

type AgentFeature string

const AgentDatabaseIdentity AgentFeature = "database_identity"

type Abilities struct {
	// Docker: the host runs docker_enabled containers.
	Docker bool
	// Checkpoint: the host's Docker checkpoints and restores containers.
	Checkpoint bool
}

// SessionOpen is what a host reports when its session opens.
type SessionOpen struct {
	BootID       string
	Capacity     Capacity
	AgentVersion string
	// AgentUpdatable is set when the agent runs under its service and can
	// update itself; AgentRejected names the release it rolled back from.
	AgentUpdatable bool
	AgentRejected  *string
	AgentFeatures  []AgentFeature
	// Abilities is nil when the agent does not say; nothing is then refused
	// for an ability the host may have.
	Abilities *Abilities
	Processor cpu.Processor
	// SleepAttempt is the reserve stop the host last proved, nil when none;
	// SleptSeconds how long it slept since, in this boot.
	SleepAttempt *uuid.UUID
	SleptSeconds float64
	// PeerAddress is where other hosts of the region read the host's cached
	// volume frames, host:port, empty when it serves none.
	PeerAddress string
	// Pods is where the agent accepts pod connections from other hosts,
	// nil when it accepts none.
	Pods         *PodListener
	DatabaseHost bool
}

// PodListener is where a host's agent accepts pod connections from other
// hosts' agents.
type PodListener struct {
	Address netip.AddrPort
	// Certificate is the certificate the agent presents, in DER.
	Certificate []byte
}

// MaxPodCertificate bounds a PodListener's certificate, as the hosts table
// does.
const MaxPodCertificate = 4096

// OpenSession brings host online with the capacity it reported and returns
// the epoch that supersedes every earlier session. An agent whose database
// role differs from what the host was launched as gets ErrHostRole, and the
// host ends.
func (c *Compute) OpenSession(ctx context.Context, host HostID, open SessionOpen) (SessionEpoch, error) {
	if err := c.checkRole(ctx, host, open.DatabaseHost); err != nil {
		return 0, fmt.Errorf("open session: %w", err)
	}
	gpus, err := reportedCount(open.Capacity.GPUCount, "GPUs")
	if err != nil {
		return 0, fmt.Errorf("open session: %w", err)
	}
	slots, err := reportedCount(open.Capacity.DiskSlots, "disk slots")
	if err != nil {
		return 0, fmt.Errorf("open session: %w", err)
	}
	var podAddress *string
	var podCertificate []byte
	if open.Pods != nil {
		podAddress, podCertificate = new(open.Pods.Address.String()), open.Pods.Certificate
	}
	var runsDocker, checkpoints *bool
	if open.Abilities != nil {
		runsDocker, checkpoints = &open.Abilities.Docker, &open.Abilities.Checkpoint
	}
	var processor *string
	if open.Processor != "" {
		processor = new(string(open.Processor))
	}
	var epoch int64
	err = pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		var err error
		epoch, err = c.queries.WithTx(tx).OpenHostSession(ctx, OpenHostSessionParams{
			ID: uuid.UUID(host), BootID: open.BootID, AgentVersion: open.AgentVersion,
			AgentUpdatable: open.AgentUpdatable, AgentRejectedVersion: open.AgentRejected, AgentFeatures: featureNames(open.AgentFeatures),
			RunsDocker: runsDocker, Checkpoints: checkpoints, Processor: processor,
			PeerAddress: open.PeerAddress, PodAddress: podAddress, PodCertificate: podCertificate,
			CpuMillis: open.Capacity.CPUMillis, MemoryBytes: open.Capacity.MemoryBytes,
			GpuType: open.Capacity.GPUType, GpuCount: gpus, DiskSlots: slots,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnknownHost
		}
		if err != nil {
			return fmt.Errorf("open host session: %w", err)
		}
		if err := c.settleSession(ctx, c.queries.WithTx(tx), uuid.UUID(host), open); err != nil {
			return err
		}
		return notifyMachines(ctx, tx, uuid.UUID(host))
	})
	if err != nil {
		return 0, fmt.Errorf("open session: %w", err)
	}
	return SessionEpoch(epoch), nil
}

func (c *Compute) checkRole(ctx context.Context, host HostID, databaseHost bool) error {
	h, err := c.queries.SessionHost(ctx, uuid.UUID(host))
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnknownHost
	}
	if err != nil {
		return fmt.Errorf("read the host's role: %w", err)
	}
	if h.DatabaseHost == databaseHost {
		return nil
	}
	const message = "The agent's database host setting does not match what the host was launched for"
	if Provider(h.Provider) == ProviderAWS {
		err = c.endHost(ctx, uuid.UUID(host), Phase(h.Phase), FailureEnrollment, message)
	} else {
		err = c.hostGone(ctx, uuid.UUID(host), Phase(h.Phase), FailureEnrollment, message)
	}
	return errors.Join(ErrHostRole, err)
}

// Touch records that the session with epoch is alive. It reports false once
// a newer session opened or the host was declared lost; that session must
// close.
func (c *Compute) Touch(ctx context.Context, host HostID, epoch SessionEpoch) (bool, error) {
	touched, err := c.queries.TouchHost(ctx, TouchHostParams{ID: uuid.UUID(host), SessionEpoch: int64(epoch)})
	if err != nil {
		return false, fmt.Errorf("touch host: %w", err)
	}
	return touched == 1, nil
}

func featureNames(features []AgentFeature) []string {
	out := make([]string, len(features))
	for n, f := range features {
		out[n] = string(f)
	}
	return out
}
