package lazycloud

import "github.com/AmbientWare/lazycloud-go/internal/api"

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
	Include []string
	// PythonVersion is what the image has, such as "3.13", for RunCode and
	// programs the workload starts; the platform's Python image is the base
	// when no other is named. PythonPackages are installed for it, each as pip
	// takes it, such as "httpx>=0.28".
	PythonVersion  string
	PythonPackages []string
	Commands       []string
	Env            map[string]string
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
	// ReadOnly keeps the workload that mounts it from writing.
	ReadOnly bool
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

// database is what a Postgres and a Valkey have in common.
type database[E engine] struct {
	Name string
	// Size is a size GetDatabaseOptions names; "small" when empty.
	Size string
	// Disk is the volume's size in whole gibibytes, such as "20Gi"; the
	// platform chooses when empty.
	Disk string
	// HighAvailability keeps a standby in another availability zone, which
	// also serves reads.
	HighAvailability bool
	// Public opens an address on the internet.
	Public bool
}

type engine interface{ name() api.DatabaseEngine }

type postgres struct{}

func (postgres) name() api.DatabaseEngine { return api.Postgres }

type valkey struct{}

func (valkey) name() api.DatabaseEngine { return api.Valkey }

// Postgres is a managed PostgreSQL database, found by its Name:
//
//	lazycloud.Postgres{Name: "orders", Size: "medium", Disk: "20Gi"}
//
// Its fields are Name, Size ("small" when empty), Disk (the volume's size, the
// platform's when empty), HighAvailability and Public. All but Name say how it
// is created.
type Postgres struct{ database[postgres] }

// Valkey is a managed Valkey database, with the fields a Postgres has.
type Valkey struct {
	database[valkey]

	// Cache keeps nothing on disk, so it refuses a Disk.
	Cache bool
}

// Agent is a coding agent a devbox can come with.
type Agent string

const (
	Codex      Agent = "codex"
	ClaudeCode Agent = "claude"
	OpenCode   Agent = "opencode"
	Pi         Agent = "pi"
)
