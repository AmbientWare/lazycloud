package lazycloud

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

const (
	cliName      = "lazycloud"
	cliSaidBytes = 64 << 10
	cliStopWait  = 10 * time.Second
	cliMissing   = "the lazycloud CLI is not installed, and it builds and sends this machine's code: " +
		"install it with `uv tool install lazycloud-client`, or call deployed functions through Lookup"
)

// askCLI runs a command of the lazycloud CLI and reads what it answers, also
// when it fails after answering.
func askCLI[T any](ctx context.Context, arguments ...string) (T, error) {
	var answer T
	var printed bytes.Buffer
	said := &cliOutput{out: callOutput(ctx)}
	err := runCLI(ctx, arguments, func(command *exec.Cmd) {
		command.Args = append(command.Args, "--json")
		command.Stdout, command.Stderr = &printed, said
	})
	unread := json.Unmarshal(printed.Bytes(), &answer)
	if stopped, ok := errors.AsType[*CLIError](err); ok {
		err = said.failure(stopped)
	}
	if err == nil && unread != nil {
		err = &CLIError{Command: strings.Join(arguments, " "), Message: "its answer cannot be read; update the CLI", Err: unread}
	}
	return answer, err
}

// attachCLI runs a command of the lazycloud CLI on this process's terminal,
// where it also says what went wrong.
func attachCLI(ctx context.Context, arguments ...string) error {
	return runCLI(ctx, arguments, func(command *exec.Cmd) {
		command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, callOutput(ctx)
	})
}

// runCLI interrupts the command when ctx ends, and gives it time to stop what
// it started. A command that succeeded all the same did its work.
func runCLI(ctx context.Context, arguments []string, connected func(*exec.Cmd)) error {
	if err := refuseWhileDescribing(); err != nil {
		return err
	}
	if !IsLocal() {
		return &ConfigurationError{Message: "a container holds no source, Go toolchain or lazycloud CLI: deploy, serve and open shells from the machine that has them"}
	}
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	command := exec.CommandContext(ctx, cliName, arguments...) //nolint:gosec // G204: no shell reads the arguments.
	command.Env = append(os.Environ(), "LAZYCLOUD_WORKSPACE="+c.workspace)
	command.Cancel = func() error { return command.Process.Signal(os.Interrupt) }
	command.WaitDelay = cliStopWait
	connected(command)
	err = command.Run()
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return &ConfigurationError{Message: cliMissing}
	case err == nil, ctx.Err() != nil && command.ProcessState != nil && command.ProcessState.Success():
		return nil
	case ctx.Err() != nil:
		return cause(ctx)
	}
	return &CLIError{Command: strings.Join(arguments, " "), Err: err}
}

// cliOutput passes on the progress a command prints. A command that fails
// under --json ends with its error as one line of JSON, which is kept.
type cliOutput struct {
	out  io.Writer
	line []byte
	said []byte
	last []byte
}

func (o *cliOutput) Write(data []byte) (int, error) {
	o.line = append(o.line, data...)
	end := bytes.LastIndexByte(o.line, '\n') + 1
	for line := range bytes.Lines(o.line[:end]) {
		if bytes.HasPrefix(line, []byte(`{"error":`)) {
			o.last = bytes.Clone(line)
			continue
		}
		o.said = append(o.said, line...)
		if _, err := o.out.Write(line); err != nil {
			return 0, err
		}
	}
	o.line = bytes.Clone(o.line[end:])
	o.said = o.said[max(0, len(o.said)-cliSaidBytes):]
	return len(data), nil
}

func (o *cliOutput) failure(stopped *CLIError) error {
	var last struct {
		Error struct {
			Type, Message, Hint string
			Refusals            []Refusal
		}
	}
	if json.Unmarshal(o.last, &last) != nil {
		stopped.Message = cmp.Or(strings.TrimSpace(string(o.said)+string(o.line)), "it said nothing")
		return stopped
	}
	switch last.Error.Type {
	case "deploy_refused":
		return &DeploymentRefusedError{Refusals: last.Error.Refusals}
	case "image_build_failed":
		return &ImageBuildError{Reason: last.Error.Message}
	}
	stopped.Type, stopped.Message, stopped.Hint = last.Error.Type, last.Error.Message, last.Error.Hint
	return stopped
}
