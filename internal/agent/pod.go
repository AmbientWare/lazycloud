package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/traffic"
)

const (
	containerControlSocket = containerLinkDir + "/" + traffic.ControlSocket
	devboxRoot             = "/lazycloud/root"
	devboxWorkingDir       = "/root"
	labelPod               = "lazycloud.pod"
	labelDocker            = "lazycloud.docker"
	sshHostKeyFile         = "ssh_host_key"
)

func (a *Agent) podProcess(ctx context.Context, spec *hostproto.StartContainer) (*hostproto.PodProcess, error) {
	pod := spec.GetPod()
	process := &hostproto.PodProcess{
		WorkingDirectory: containerWorkspace,
		Health:           pod.GetHealth(),
		Ssh:              pod.GetSsh(),
		Ports:            pod.GetPorts(),
		StopSignal:       pod.GetStopSignal(),
		StopGraceSeconds: pod.GetStopGraceSeconds(),
		DatabaseNode:     pod.GetDatabaseNode(),
	}
	if pod.GetDevbox() {
		process.WorkingDirectory = devboxWorkingDir
		process.Root = devboxRoot
	}
	if pod.GetIdle() {
		return process, nil
	}
	process.Command = slices.Clone(pod.GetCommand())
	if len(process.Command) > 0 {
		return process, nil
	}
	inspect, err := a.docker.ImageInspect(ctx, spec.GetImage())
	if err != nil {
		return nil, fmt.Errorf("inspect image %s: %w", spec.GetImage(), err)
	}
	if config := inspect.Config; config != nil {
		process.Command = append(slices.Clone(config.Entrypoint), config.Cmd...)
	}
	if len(process.Command) == 0 {
		return nil, fmt.Errorf("image %s has no entrypoint or command to run", spec.GetImage())
	}
	return process, nil
}

func (c *container) podLabels(labels map[string]string) error {
	if c.docker {
		labels[labelDocker] = "true"
	}
	if c.checkpointable {
		labels[labelCheckpointable] = "true"
	}
	if c.pod == nil {
		return nil
	}
	recorded, ok := proto.Clone(c.pod).(*hostproto.PodProcess)
	if !ok {
		return errors.New("clone pod process")
	}
	if key := recorded.GetSsh().GetHostKey(); len(key) > 0 {
		if err := os.MkdirAll(c.dir, 0o700); err != nil {
			return fmt.Errorf("create container directory: %w", err)
		}
		if err := hostproto.WriteFile(filepath.Join(c.dir, sshHostKeyFile), key, 0o600); err != nil {
			return fmt.Errorf("record SSH host key: %w", err)
		}
		recorded.Ssh.HostKey = nil
	}
	encoded, err := protojson.Marshal(recorded)
	if err != nil {
		return fmt.Errorf("encode pod label: %w", err)
	}
	labels[labelPod] = string(encoded)
	return nil
}

func (c *container) podFromLabels(labels map[string]string) error {
	c.docker = labels[labelDocker] == "true"
	c.checkpointable = labels[labelCheckpointable] == "true"
	encoded, ok := labels[labelPod]
	if !ok {
		return nil
	}
	process := &hostproto.PodProcess{}
	if err := protojson.Unmarshal([]byte(encoded), process); err != nil {
		return fmt.Errorf("decode pod label: %w", err)
	}
	if process.GetSsh() != nil {
		key, err := os.ReadFile(filepath.Join(c.dir, sshHostKeyFile))
		if err != nil {
			return fmt.Errorf("read SSH host key: %w", err)
		}
		process.Ssh.HostKey = key
	}
	c.pod = process
	c.stopGrace = time.Duration(process.GetStopGraceSeconds()) * time.Second
	return nil
}

func (c *container) onCommandExited(exited *hostproto.CommandExited) {
	if c.pod == nil {
		c.log.Warn("ignoring a command exit from a container that runs no command")
		return
	}
	code := exited.GetExitCode()
	c.mu.Lock()
	c.commandExit = &code
	c.mu.Unlock()
	c.served()
	c.log.Info("pod command exited", "exit_code", code)
}
