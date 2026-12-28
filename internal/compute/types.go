// Package compute owns hosts: enrollment, presence, capacity and loss, joined
// machines, AWS account connections, the cloud fleet that provisions and
// retires instances, interruptions and agent releases. It supplies capacity
// to scheduling and never decides task outcomes.
package compute

import (
	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/database"
)

// ChannelCompute wakes the fleet loops; the payload is a host id.
const ChannelCompute database.Channel = "lc_compute"

// HostID identifies an enrolled host.
type HostID uuid.UUID

func (id HostID) String() string { return uuid.UUID(id).String() }

// Ref is id as a nullable host_id column value.
func (id HostID) Ref() *uuid.UUID {
	u := uuid.UUID(id)
	return &u
}

func (id HostID) MarshalText() ([]byte, error) { return uuid.UUID(id).MarshalText() } //nolint:wrapcheck // uuid encodes it

type HostState string

const (
	HostOnline  HostState = "online"
	HostOffline HostState = "offline"
	HostLost    HostState = "lost"
	HostRetired HostState = "retired"
)

type HostKind string

const (
	// KindPlatform is LazyCloud's capacity, for workspaces on platform
	// compute.
	KindPlatform HostKind = "platform"
	// KindConnection runs in a customer's connected AWS account.
	KindConnection HostKind = "connection"
	// KindMachine is a machine an account joined; it runs only workloads
	// pinned to it from the workspaces it serves.
	KindMachine HostKind = "machine"
)

type Provider string

const (
	ProviderAgent Provider = "agent"
	ProviderAWS   Provider = "aws"
)

type Phase string

const (
	PhaseRequested    Phase = "requested"
	PhaseProvisioning Phase = "provisioning"
	PhaseBooting      Phase = "booting"
	PhaseJoining      Phase = "joining"
	PhaseReady        Phase = "ready"
	PhaseDraining     Phase = "draining"
	PhasePreparing    Phase = "preparing"
	PhaseStopping     Phase = "stopping"
	PhaseStopped      Phase = "stopped"
	PhaseResuming     Phase = "resuming"
	PhaseTerminating  Phase = "terminating"
	PhaseDeleted      Phase = "deleted"
	PhaseFailed       Phase = "failed"
)

// Lifecycle is a host's phase as its account is shown it: every Phase, and
// offline for a ready host that is not reporting.
type Lifecycle string

const LifecycleOffline Lifecycle = "offline"

func offline(phase Phase, connected bool) bool {
	return phase == PhaseReady && !connected
}

func lifecycleOf(phase Phase, message string, connected bool) (Lifecycle, string) {
	if offline(phase, connected) {
		return LifecycleOffline, "Offline; the agent stopped reporting"
	}
	return Lifecycle(phase), message
}

func (p Phase) Message() string {
	switch p {
	case PhaseRequested:
		return "Waiting for the machine to be launched"
	case PhaseProvisioning:
		return "The machine is starting; waiting for it to report"
	case PhaseBooting:
		return "The machine is installing the agent"
	case PhaseJoining:
		return "Agent joined; waiting for its first heartbeat"
	case PhaseReady:
		return "Ready for workloads"
	case PhaseDraining:
		return "Draining; no new work is placed here"
	case PhasePreparing:
		return "Preparing to stop into the reserve"
	case PhaseStopping:
		return "Stopping into the reserve"
	case PhaseStopped:
		return "Stopped in the reserve"
	case PhaseResuming:
		return "Starting from the reserve"
	case PhaseTerminating:
		return "Shutting down"
	case PhaseDeleted:
		return "Deleted"
	case PhaseFailed:
		return "Failed"
	}
	return string(p)
}

type ReserveMode string

const (
	ReserveStop      ReserveMode = "stop"
	ReserveHibernate ReserveMode = "hibernate"
)

type ImageEvidence string

const (
	EvidenceUnknown     ImageEvidence = "unknown"
	EvidenceSaved       ImageEvidence = "saved"
	EvidenceFailed      ImageEvidence = "failed"
	EvidenceUnavailable ImageEvidence = "unavailable"
)

type Failure string

const (
	FailureProviderIdentity  Failure = "provider_identity_failed"
	FailureEnrollment        Failure = "agent_enrollment_failed"
	FailureBootstrapTimedOut Failure = "bootstrap_timed_out"
	FailurePreflight         Failure = "host_preflight_failed"
	FailureServiceLost       Failure = "service_lost"
	FailureProviderStopped   Failure = "provider_stopped"
	FailureProviderGone      Failure = "provider_terminated"
	FailureNoCapacity        Failure = "no_capacity"
	FailureUnknown           Failure = "unknown"
)

type CapacityState string

const (
	CapacityAvailable  CapacityState = "available"
	CapacityDraining   CapacityState = "draining"
	CapacityPreempting CapacityState = "preempting"
)

// Market is how a cloud instance is bought.
type Market string

const (
	MarketSpot     Market = "spot"
	MarketOnDemand Market = "on_demand"
)
