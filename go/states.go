package lazycloud

import "github.com/AmbientWare/lazycloud-go/internal/api"

// WorkloadKind is what a deployed workload is. A realtime app is a web app and
// a devbox is a pod.
type WorkloadKind = api.WorkloadKind

const (
	KindFunction WorkloadKind = api.WorkloadKindFunction
	KindEndpoint WorkloadKind = api.WorkloadKindEndpoint
	KindWeb      WorkloadKind = api.WorkloadKindWeb
	KindPod      WorkloadKind = api.WorkloadKindPod
	KindSandbox  WorkloadKind = api.WorkloadKindSandbox
)

// WorkloadState is whether a deployed workload runs.
type WorkloadState = api.WorkloadState

const (
	WorkloadActive  WorkloadState = api.WorkloadStateActive
	WorkloadPaused  WorkloadState = api.WorkloadStatePaused
	WorkloadStopped WorkloadState = api.WorkloadStateStopped
	WorkloadDeleted WorkloadState = api.WorkloadStateDeleted
)

// ContainerState is where a container is in its life.
type ContainerState = api.ContainerState

const (
	ContainerPending  ContainerState = api.ContainerStatePending
	ContainerStarting ContainerState = api.ContainerStateStarting
	ContainerReady    ContainerState = api.ContainerStateReady
	ContainerDraining ContainerState = api.ContainerStateDraining
	ContainerStopped  ContainerState = api.ContainerStateStopped
)

// StopReason is why a container stopped.
type StopReason = api.StopReason

const (
	StopCrashed     StopReason = api.StopReasonCrashed
	StopExited      StopReason = api.StopReasonExited
	StopHostLost    StopReason = api.StopReasonHostLost
	StopLoadError   StopReason = api.StopReasonLoadError
	StopOutOfMemory StopReason = api.StopReasonOutOfMemory
	StopStartFailed StopReason = api.StopReasonStartFailed
	StopStopped     StopReason = api.StopReasonStopped
)

// SandboxStatus is where a sandbox is in its life.
type SandboxStatus = api.SandboxStatus

const (
	SandboxPending  SandboxStatus = api.SandboxStatusPending
	SandboxRunning  SandboxStatus = api.SandboxStatusRunning
	SandboxStopping SandboxStatus = api.SandboxStatusStopping
	SandboxStopped  SandboxStatus = api.SandboxStatusStopped
	SandboxFailed   SandboxStatus = api.SandboxStatusFailed
)

// DiskStatus is whether a container holds a disk.
type DiskStatus = api.DiskStatus

const (
	DiskAttached DiskStatus = api.Attached
	DiskDetached DiskStatus = api.Detached
	DiskSaving   DiskStatus = api.Saving
)

// DatabasePhase is where a database is in its life.
type DatabasePhase = api.DatabasePhase

const (
	DatabaseCreating DatabasePhase = api.DatabasePhaseCreating
	DatabaseStarting DatabasePhase = api.DatabasePhaseStarting
	DatabaseReady    DatabasePhase = api.DatabasePhaseReady
	DatabaseStopping DatabasePhase = api.DatabasePhaseStopping
	DatabaseStopped  DatabasePhase = api.DatabasePhaseStopped
	DatabaseFailed   DatabasePhase = api.DatabasePhaseFailed
)

// BackupState is whether a database backup can be restored.
type BackupState = api.DatabaseBackupState

const (
	BackupCreating BackupState = api.DatabaseBackupStateCreating
	BackupReady    BackupState = api.DatabaseBackupStateReady
	BackupFailed   BackupState = api.DatabaseBackupStateFailed
)

// CredentialState is whether a database takes a credential's latest change.
type CredentialState = api.DatabaseCredentialState

const (
	CredentialApplying CredentialState = api.CredentialApplying
	CredentialReady    CredentialState = api.CredentialReady
	CredentialFailed   CredentialState = api.CredentialFailed
)
