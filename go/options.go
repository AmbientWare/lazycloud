package lazycloud

import (
	"context"
	"time"
)

// Resources are what a container reserves. Zero values take the workload
// kind's default.
type Resources struct {
	// CPU is in physical cores; fractions such as 0.125 are allowed. CPULimit
	// is where the container is throttled.
	CPU      float64
	CPULimit float64
	// Memory is a size such as "512Mi" or "4Gi". A container that passes
	// MemoryLimit is stopped.
	Memory      string
	MemoryLimit string
	// Disk limits the container's writable layer, such as "20Gi".
	Disk string
	// GPU lists acceptable models in order of preference; AnyGPU, last, takes
	// whatever has capacity.
	GPU      []GPUType
	GPUCount int
}

// Placement is where a container may run.
type Placement struct {
	// Preemptible allows capacity that can be reclaimed; it is on unless set.
	Preemptible *bool
	// Region is such as "us-east". AvailabilityZone narrows it.
	Region           string
	AvailabilityZone string
	// Machine names a joined machine the workload must run on.
	Machine string
}

// Environment is what a container starts from.
type Environment struct {
	// Image is the container image; the platform's plain Linux image without
	// one.
	Image *Image
	Env   map[string]string
	// Secrets are workspace secrets, each an environment variable of its name.
	Secrets []string
	Volumes []VolumeMount
	// Databases are managed databases or their credentials. Deploying creates
	// what is missing, and the container receives their secrets.
	Databases []DatabaseUse
	// Docker runs a Docker daemon in the container; the image needs Docker.
	Docker   bool
	Metadata map[string]any
}

// Autoscaler is how many containers a workload gets for its queued work.
type Autoscaler struct {
	MinContainers int
	// MaxContainers is at least 1; 1 when nil.
	MaxContainers *int
	// TasksPerContainer is 1 when zero.
	TasksPerContainer int
}

// RetryPolicy controls the attempts after a failure.
type RetryPolicy struct {
	// MaxAttempts includes the first; the workload's default when zero, which
	// is 4 for a function and 1 for an endpoint.
	MaxAttempts int
	Delay       time.Duration
	Backoff     Backoff
	MaxDelay    time.Duration
	// RetryOn lists the failures another attempt follows; every kind without
	// it.
	RetryOn []RetryKind
}

// StartupContext is what an OnStart or OnStop hook learns about its container.
type StartupContext struct {
	Workspace         string
	ContainerID       string
	ContainerHostname string
	Handler           string
}

// AttemptContext is what a hook learns about the attempt it runs around.
type AttemptContext struct {
	StartupContext
	TaskID       string
	RootTaskID   string
	ParentTaskID string
	Attempt      int
	MaxAttempts  int
	// Duration, Err and Retrying are set once the handler returned.
	Duration time.Duration
	Err      error
	// Retrying says that another attempt follows the failure.
	Retrying bool
}

// StartHook runs once in each runner process, before it takes work. An error
// stops the container from serving.
type StartHook func(context.Context, StartupContext) error

// StopHook runs once in each runner process when its container is told to stop
// or a preview reloads its code, after the running work ended. The process is
// killed two seconds later. An error is logged. A process that is killed or
// crashes runs none.
type StopHook func(context.Context, StartupContext) error

// AttemptHook runs around an attempt. Its error is written to the attempt's
// stderr and does not change the outcome.
type AttemptHook func(context.Context, AttemptContext) error

// Hooks run around a function's attempts. A success runs OnSuccess and then
// OnFinish. A failure runs OnError, then OnRetry when another attempt follows
// or OnFailure when none does, then OnFinish.
type Hooks struct {
	OnRunning []AttemptHook
	OnSuccess []AttemptHook
	OnError   []AttemptHook
	OnRetry   []AttemptHook
	OnFailure []AttemptHook
	OnFinish  []AttemptHook
}

// FunctionOptions configures a function.
type FunctionOptions struct {
	Resources
	Placement
	Environment
	Hooks
	OnStart []StartHook
	OnStop  []StopHook

	// Cron runs the function on a UTC schedule: five fields, an alias such as
	// "@hourly", or "every 5m". Its input is In's defaults.
	Cron string
	// Timeout bounds one attempt; an hour when zero.
	Timeout time.Duration
	// Concurrency is how many calls one container runs at once.
	Concurrency int
	// InProcess runs those calls in one process, so what OnStart loaded is
	// loaded once. Without it each has its own.
	InProcess bool
	// KeepWarm is how long an idle container waits for the next call: the
	// platform's few seconds when nil, zero to stop at once. An Autoscaler's
	// MinContainers keeps containers without calls.
	KeepWarm *time.Duration
	// MaxPendingTasks is how many calls may wait before more are refused; 100
	// when zero.
	MaxPendingTasks int
	Autoscaler      *Autoscaler
	// Retries is how many attempts may follow a failed one; 3 when nil.
	// RetryPolicy gives more control; Retries and RetryDelay, when set, replace
	// its MaxAttempts and Delay.
	Retries     *int
	RetryDelay  time.Duration
	RetryPolicy *RetryPolicy
	// CallbackURL receives a signed POST when a task is retried or finishes.
	CallbackURL string
	// Authorized is whether calls over HTTP need a token; they do when nil.
	Authorized *bool
}

// HTTPOptions configures what serves HTTP.
type HTTPOptions struct {
	Domain string
	// Timeout is how long a request waits for its answer to start; two minutes
	// when zero, and at most.
	Timeout time.Duration
	// Workers is how many processes a container runs, and Concurrency how many
	// requests each serves at once.
	Workers     int
	Concurrency int
	// KeepWarm is how long an idle container waits for the next request: three
	// minutes when nil, zero to stop at once. An Autoscaler's MinContainers
	// keeps containers without requests.
	KeepWarm *time.Duration
	// MaxPendingTasks is how many requests may wait before more are refused; 100
	// when zero.
	MaxPendingTasks int
	Autoscaler      *Autoscaler
	CallbackURL     string
	// Authorized is whether requests need a token; they do when nil.
	Authorized *bool
	// Checkpoint starts new containers from the memory of a ready one.
	Checkpoint bool
}

// EndpointOptions configures an endpoint.
type EndpointOptions struct {
	Resources
	Placement
	Environment
	HTTPOptions
	OnStart []StartHook
	OnStop  []StopHook

	// Route is the path it answers on; "/" when empty.
	Route string
	// Methods it answers; GET and POST when empty.
	Methods []string
	// Retries is how many attempts may follow a failed one; none when nil.
	// RetryPolicy gives more control; Retries and RetryDelay, when set, replace
	// its MaxAttempts and Delay.
	Retries     *int
	RetryDelay  time.Duration
	RetryPolicy *RetryPolicy
}

// WebOptions configures a web app or a realtime handler.
type WebOptions struct {
	Resources
	Placement
	Environment
	HTTPOptions
	OnStart []StartHook
	OnStop  []StopHook
}

// Network limits where a container may connect.
type Network struct {
	// BlockNetwork stops outbound connections. AllowList names the CIDR ranges
	// it may still reach.
	BlockNetwork bool
	AllowList    []string
}

// HealthCheck is the request that tells whether a pod is serving.
type HealthCheck struct {
	Path string
	Port int
}

// Checkpoint starts a pod from the memory of one that answered its readiness
// path.
type Checkpoint struct {
	ReadinessPath     string
	ReadinessPort     int
	ReadinessTimeout  time.Duration
	ReadinessInterval time.Duration
}

// PodOptions configures a pod.
type PodOptions struct {
	Resources
	Placement
	Environment
	Network

	Command []string
	// Ports maps names to the container ports the pod answers on.
	Ports map[string]int
	// KeepWarm is how long the pod runs without traffic: ten minutes when nil,
	// or KeepWarmAlways.
	KeepWarm *time.Duration
	Disks    []Disk
	// Authorized is whether requests need a token; they do not when nil.
	Authorized  *bool
	Checkpoint  *Checkpoint
	HealthCheck *HealthCheck
	// TCP serves the ports as raw TCP, and SSH opens the pod to `lazycloud ssh`.
	TCP bool
	SSH bool
}

// DevboxOptions configures a devbox. RootDisk is its disk, so
// Resources.Disk is refused.
type DevboxOptions struct {
	Resources
	Placement
	Environment

	// RootDisk is the root filesystem's size, such as "100Gi".
	RootDisk string
	// Agents are the coding agents installed in a Debian or Ubuntu image; all
	// of them when nil, none when empty.
	Agents  []Agent
	Command []string
	Ports   map[string]int
	// KeepWarm is how long the devbox runs without a connection: half an hour
	// when nil, or KeepWarmAlways.
	KeepWarm *time.Duration
	Disks    []Disk
}

// SandboxOptions configures a sandbox.
type SandboxOptions struct {
	Resources
	Placement
	Environment
	Network

	Command []string
	Ports   []int
	// KeepWarm is how long an idle sandbox lives: ten minutes when nil, or
	// KeepWarmAlways.
	KeepWarm *time.Duration
	// Authorized is whether requests to its ports need a token; they do not
	// when nil.
	Authorized *bool
	// SyncLocalDir copies the working tree into the sandbox.
	SyncLocalDir bool
	// ReadyTimeout bounds how long Create waits for the container; two minutes
	// when zero.
	ReadyTimeout time.Duration
}
