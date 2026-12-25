package lazycloud

import (
	"errors"
	"fmt"
	"strings"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

// ErrorCode is the API's reason for refusing a request.
type ErrorCode = api.ErrorCode

const (
	CodeConflict            ErrorCode = api.Conflict
	CodeForbidden           ErrorCode = api.Forbidden
	CodeInternal            ErrorCode = api.Internal
	CodeInvalidRequest      ErrorCode = api.InvalidRequest
	CodeLimitReached        ErrorCode = api.LimitReached
	CodeNotFound            ErrorCode = api.NotFound
	CodePayloadTooLarge     ErrorCode = api.PayloadTooLarge
	CodePaymentRequired     ErrorCode = api.PaymentRequired
	CodeRateLimited         ErrorCode = api.RateLimited
	CodeTaskNotFinished     ErrorCode = api.TaskNotFinished
	CodeTooManyPendingTasks ErrorCode = api.TooManyPendingTasks
	CodeUnauthenticated     ErrorCode = api.Unauthenticated
	CodeUnavailable         ErrorCode = api.Unavailable
	CodeUnsupported         ErrorCode = api.Unsupported
)

// Failure kinds a task can end with besides the ones a RetryPolicy names.
const (
	FailureDependency  FailureKind = FailureKind(api.FailureKindDependencyFailed)
	FailureLoad        FailureKind = FailureKind(api.FailureKindLoadError)
	FailurePreempted   FailureKind = FailureKind(api.FailureKindPreempted)
	FailureStartFailed FailureKind = FailureKind(api.FailureKindStartFailed)
	FailureSystem      FailureKind = FailureKind(api.FailureKindSystem)
	FailureUnfunded    FailureKind = FailureKind(api.FailureKindUnfunded)
)

// ConfigurationError means the SDK cannot tell where to send a call, or the
// CLI it needs is missing.
type ConfigurationError struct{ Message string }

func (e *ConfigurationError) Error() string { return e.Message }

// APIError is an answer that refused a request, from the platform or, with an
// empty Code, from an object store or a proxy on the way.
type APIError struct {
	StatusCode int
	Code       ErrorCode
	Message    string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Message)
}

func hasCode(err error, code ErrorCode) bool {
	refused, ok := errors.AsType[*APIError](err)
	return ok && refused.Code == code
}

// Refusal is why the platform will not deploy a workload, and what fixes it.
type Refusal = api.DeploymentRefusal

// DeploymentRefusedError means the platform refused a deploy before it changed
// anything.
type DeploymentRefusedError struct{ Refusals []Refusal }

func (e *DeploymentRefusedError) Error() string {
	lines := make([]string, len(e.Refusals))
	for i, refusal := range e.Refusals {
		lines[i] = fmt.Sprintf("%s %s: %s; %s", refusal.Kind, refusal.Name, refusal.Message, refusal.Remedy)
	}
	return strings.Join(lines, "\n")
}

// CLIError means a command of the lazycloud CLI, which builds and sends this
// machine's code, failed. Type is the CLI's name for the reason. One that ran
// on this process's terminal gave its reason there and has only Err.
type CLIError struct {
	Command string
	Type    string
	Message string
	Hint    string
	Err     error
}

func (e *CLIError) Error() string {
	text := "lazycloud " + e.Command + " failed"
	switch {
	case e.Message != "":
		text += ": " + e.Message
	case e.Err != nil:
		text += ": " + e.Err.Error()
	}
	if e.Hint != "" {
		text += "\n" + e.Hint
	}
	return text
}
func (e *CLIError) Unwrap() error { return e.Err }

// ConnectionError means a request got no complete answer. The platform may
// have acted on it.
type ConnectionError struct {
	Method string
	URL    string
	Err    error
}

func (e *ConnectionError) Error() string { return fmt.Sprintf("%s %s: %v", e.Method, e.URL, e.Err) }
func (e *ConnectionError) Unwrap() error { return e.Err }

// FunctionNotDeployedError means the workspace has no such function.
type FunctionNotDeployedError struct{ App, Function, Workspace string }

func (e *FunctionNotDeployedError) Error() string {
	return fmt.Sprintf("function %s.%s is not deployed in workspace %s; run `lazycloud deploy` first", e.App, e.Function, e.Workspace)
}

// FunctionOperationError means a call could not be made, followed or read,
// for a reason other than the function's own failure.
type FunctionOperationError struct {
	Message string
	Err     error
}

func (e *FunctionOperationError) Error() string {
	if e.Err == nil {
		return e.Message
	}
	return e.Message + ": " + e.Err.Error()
}
func (e *FunctionOperationError) Unwrap() error { return e.Err }

// RemoteTaskError is a task's failure. Type and Traceback are the error's own
// when the handler raised one.
type RemoteTaskError struct {
	TaskID    string
	Kind      FailureKind
	Type      string
	Message   string
	Traceback string
}

func (e *RemoteTaskError) Error() string {
	label := e.Message
	if e.Type != "" {
		label = e.Type + ": " + e.Message
	}
	text := fmt.Sprintf("task %s failed (%s): %s", e.TaskID, e.Kind, label)
	if e.Traceback != "" {
		text += "\n\nRemote traceback:\n" + strings.TrimRight(e.Traceback, " \n")
	}
	return text
}

// TaskCancelledError means the task was cancelled before it finished.
type TaskCancelledError struct{ TaskID string }

func (e *TaskCancelledError) Error() string { return "task " + e.TaskID + " was cancelled" }

// TaskNotFoundError means the workspace has no such task.
type TaskNotFoundError struct{ TaskID string }

func (e *TaskNotFoundError) Error() string { return "task not found: " + e.TaskID }

// MapSubmissionError means only the first inputs were submitted. Submitted
// holds their tasks, in input order, which keep running.
type MapSubmissionError struct {
	Submitted []*Task
	Requested int
	Err       error
}

func (e *MapSubmissionError) Error() string {
	return fmt.Sprintf("submitted %d of %d inputs before failing: %v", len(e.Submitted), e.Requested, e.Err)
}
func (e *MapSubmissionError) Unwrap() error { return e.Err }

// WorkspaceNotFoundError means the token reaches no such workspace.
type WorkspaceNotFoundError struct{ Workspace string }

func (e *WorkspaceNotFoundError) Error() string { return "workspace not found: " + e.Workspace }

// DeploymentNotFoundError means the workspace has no such deployment.
type DeploymentNotFoundError struct{ Reference string }

func (e *DeploymentNotFoundError) Error() string { return "deployment not found: " + e.Reference }

// AmbiguousDeploymentError means several apps deploy a workload of the name.
type AmbiguousDeploymentError struct {
	Name string
	Apps []string
}

func (e *AmbiguousDeploymentError) Error() string {
	return fmt.Sprintf("deployment %s exists in apps %s; name its app or use its id", e.Name, strings.Join(e.Apps, ", "))
}

// StorageTransferError means bytes did not reach or leave the object store
// after the platform had granted the transfer.
type StorageTransferError struct {
	Action string
	Err    error
}

func (e *StorageTransferError) Error() string {
	return fmt.Sprintf("storage %s failed: %v", e.Action, e.Err)
}
func (e *StorageTransferError) Unwrap() error { return e.Err }

// DirectorySyncError means a local directory could not be kept in a container.
type DirectorySyncError struct {
	ContainerID string
	Directory   string
	Err         error
}

func (e *DirectorySyncError) Error() string {
	return fmt.Sprintf("sync %s to container %s: %v", e.Directory, e.ContainerID, e.Err)
}
func (e *DirectorySyncError) Unwrap() error { return e.Err }

// ArtifactNotFoundError means the workspace has no such artifact.
type ArtifactNotFoundError struct{ ArtifactID string }

func (e *ArtifactNotFoundError) Error() string { return "artifact not found: " + e.ArtifactID }

// LocalFileChangedError means a local file shrank while it was uploading.
type LocalFileChangedError struct {
	Path          string
	ExpectedBytes int64
}

func (e *LocalFileChangedError) Error() string {
	return fmt.Sprintf("%s ended before byte %d while it was uploading", e.Path, e.ExpectedBytes)
}

// ImageBuildError means the platform refused an image or its build failed.
type ImageBuildError struct {
	ImageID string
	BuildID string
	Reason  string
}

func (e *ImageBuildError) Error() string {
	text := "image"
	if e.ImageID != "" {
		text += " " + e.ImageID
	}
	if e.BuildID != "" {
		text += " build " + e.BuildID
	}
	return text + " failed: " + e.Reason
}

// DatabaseNotFoundError means the workspace has no such database.
type DatabaseNotFoundError struct{ Name string }

func (e *DatabaseNotFoundError) Error() string { return "database not found: " + e.Name }

// DatabaseUnavailableError means the workspace cannot have databases.
type DatabaseUnavailableError struct{ Reason, Message string }

func (e *DatabaseUnavailableError) Error() string { return e.Message }

// DatabaseNotReadyError means the database failed or stopped instead of
// starting.
type DatabaseNotReadyError struct{ Database DatabaseInfo }

func (e *DatabaseNotReadyError) Error() string {
	text := fmt.Sprintf("database %s is %s", e.Database.Name, e.Database.Status.Phase)
	switch status := e.Database.Status; {
	case status.Message != nil && *status.Message != "":
		text += ": " + *status.Message
	case status.Reason != nil:
		text += ": " + string(*status.Reason)
	}
	return text
}

// DatabaseNotListedError means a workload reads a database it does not list.
type DatabaseNotListedError struct{ Secret, Listing string }

func (e *DatabaseNotListedError) Error() string {
	return fmt.Sprintf("%s is not set: list %s in this workload's Databases", e.Secret, e.Listing)
}

// SandboxConnectionError means a sandbox did not start or become ready. It
// was stopped, unless Cleanup says why that failed.
type SandboxConnectionError struct {
	ContainerID string
	Err         error
	Cleanup     error
}

func (e *SandboxConnectionError) Error() string {
	text := fmt.Sprintf("sandbox %s did not become ready: %v", e.ContainerID, e.Err)
	if e.Cleanup != nil {
		text += fmt.Sprintf("; stopping it failed: %v", e.Cleanup)
	}
	return text
}
func (e *SandboxConnectionError) Unwrap() []error {
	if e.Cleanup == nil {
		return []error{e.Err}
	}
	return []error{e.Err, e.Cleanup}
}

// SandboxProcessError means a sandbox has no such process, or its command
// could not start.
type SandboxProcessError struct {
	ContainerID string
	Command     string
	Err         error
}

func (e *SandboxProcessError) Error() string {
	return fmt.Sprintf("sandbox %s: %s: %v", e.ContainerID, e.Command, e.Err)
}
func (e *SandboxProcessError) Unwrap() error { return e.Err }

// SandboxFileError means an operation on a sandbox's files failed.
type SandboxFileError struct {
	ContainerID string
	Operation   string
	Path        string
	Err         error
}

func (e *SandboxFileError) Error() string {
	return fmt.Sprintf("sandbox %s: %s %s: %v", e.ContainerID, e.Operation, e.Path, e.Err)
}
func (e *SandboxFileError) Unwrap() error { return e.Err }
