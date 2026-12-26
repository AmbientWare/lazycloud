package lazycloud

import "github.com/AmbientWare/lazycloud-go/internal/api"

// GPUType is a GPU model.
type GPUType = api.GPUType

const (
	T4         GPUType = api.T4
	A10G       GPUType = api.A10G
	L4         GPUType = api.L4
	L40S       GPUType = api.L40S
	A100_40    GPUType = api.A10040
	RTXPro6000 GPUType = api.RTXPro6000
	H100       GPUType = api.H100
	AnyGPU     GPUType = api.Any
)

// Architecture is a CPU architecture images are built for.
type Architecture string

const (
	AMD64 Architecture = "amd64"
	ARM64 Architecture = "arm64"
)

// Image describes a container image. The zero value is the platform's plain
// Linux image. Commands run in order on top of Base or Dockerfile.
type Image struct {
	// ID selects an image the workspace already has; nothing else is set with
	// it.
	ID string
	// Base is a registry image to start from.
	Base string
	// Credentials sign in to Base's registry, by the name of the environment
	// variable each stands for. An empty value is read from this process's
	// environment.
	Credentials map[string]string
	// Dockerfile is the path of a Dockerfile that replaces Base. ContextDir
	// holds the files it copies; its own directory when empty.
	Dockerfile string
	ContextDir string
	// Include adds local files by pattern to the build's context.
	Include  []string
	Commands []string
	Env      map[string]string
	// Secrets are workspace secrets the build reads as environment variables.
	Secrets []string
	// Docker installs Docker, for workloads that run a daemon.
	Docker bool
	// GPU is the model the build runs on.
	GPU GPUType
	// Architecture is chosen from the machine the workload runs on when empty.
	Architecture Architecture
}

// VolumeMount is storage a workload can mount: a Volume or a CloudBucket.
type VolumeMount interface {
	volumeSpec() (api.VolumeMountSpec, error)
}

// Volume is shared file storage in the workspace, mounted at MountPath, or at
// /volumes/<name> without one.
type Volume struct {
	Name      string
	MountPath string
}

// CloudBucket mounts an S3-compatible bucket.
type CloudBucket struct {
	Name      string
	MountPath string
	// Bucket is the bucket's own name when it differs from Name.
	Bucket         string
	Prefix         string
	Region         string
	Endpoint       string
	ReadOnly       bool
	ForcePathStyle bool
	// AccessKey and SecretKey name the workspace secrets that hold the keys.
	AccessKey string
	SecretKey string
}

// Disk is a durable disk a pod keeps across restarts. One container writes it
// at a time.
type Disk struct {
	Name string
	// Size is such as "50Gi", its default.
	Size string
	// MountPath is "/" when empty, which keeps the whole root filesystem.
	MountPath string
}

// Secret is a named value in the workspace.
type Secret struct{ Name string }

// Queue is a first-in, first-out queue of JSON values, shared by every
// workload in the workspace whatever language it is written in.
type Queue[T any] struct{ Name string }

// Map is a key-value map of JSON values, shared like a Queue.
type Map[V any] struct{ Name string }

// DatabaseUse is a database a workload reads: a Postgres, a Valkey or one of
// their credentials.
type DatabaseUse interface {
	databaseUse() databaseUse
}

type databaseUse struct {
	request    api.CreateDatabaseRequest
	credential *api.CreateDatabaseCredentialRequest
	err        error
}

// Postgres is a managed PostgreSQL database.
type Postgres struct {
	Name string
	Size string
	// Disk is the volume's size, such as "20Gi".
	Disk             string
	HighAvailability bool
	Public           bool
}

// Valkey is a managed Valkey database. With Cache it keeps nothing on disk.
type Valkey struct {
	Name             string
	Size             string
	Disk             string
	Cache            bool
	HighAvailability bool
	Public           bool
}

// Access is what a database credential may do.
type Access = api.DatabaseCredentialAccess

const (
	Admin     Access = api.CredentialAdmin
	ReadWrite Access = api.CredentialReadWrite
	ReadOnly  Access = api.CredentialReadOnly
)

// AgentHarness is a coding agent a devbox can come with.
type AgentHarness string

const (
	Codex      AgentHarness = "codex"
	ClaudeCode AgentHarness = "claude"
	OpenCode   AgentHarness = "opencode"
	Pi         AgentHarness = "pi"
)
