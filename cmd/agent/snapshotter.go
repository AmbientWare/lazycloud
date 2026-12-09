package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
)

const (
	containerdConfig = "/etc/containerd/config.toml"
	dockerConfig     = "/etc/docker/daemon.json"
	minDockerMajor   = 25
)

const snapshotterUnit = `[Unit]
Description=LazyCloud snapshotter: lazily read image layers for containerd
Before=containerd.service docker.service

[Service]
Type=notify
ExecStart=` + layersource.Binary + `
@ENVIRONMENT@Restart=always
RestartSec=2
KillMode=process
LimitNOFILE=1048576
OOMScoreAdjust=-999

[Install]
WantedBy=multi-user.target containerd.service
`

const containerdProxy = `
[proxy_plugins.` + layersource.Snapshotter + `]
  type = "snapshot"
  address = "` + layersource.Socket + `"
  [proxy_plugins.` + layersource.Snapshotter + `.exports]
    root = "` + layersource.Root + `"
`

// installSnapshotter installs the snapshotter and points Docker at it. On a
// database host Docker also runs every container in a user namespace.
func installSnapshotter(executable string, databaseHost bool, out io.Writer) error {
	if err := checkDocker(); err != nil {
		return err
	}
	unit, remapChanged := strings.Replace(snapshotterUnit, "@ENVIRONMENT@", "", 1), false
	if databaseHost {
		unit = strings.Replace(snapshotterUnit, "@ENVIRONMENT@", "Environment="+hostproto.DatabaseHostEnv+"=1\n", 1)
		var err error
		if remapChanged, err = setRemapRange("/etc/subuid", "/etc/subgid"); err != nil {
			return err
		}
	}
	if _, err := os.Stat(layersource.ContainerdSocket); err != nil {
		return fmt.Errorf("the snapshotter needs Docker on the system containerd at %s: %w", layersource.ContainerdSocket, err)
	}
	active := exec.CommandContext(context.Background(), "systemctl", "is-active", "--quiet", layersource.Unit).Run() == nil
	if active {
		_, _ = fmt.Fprintln(out, "lazycloud-snapshotter is running; the agent replaces it once the host runs no container")
	} else if _, err := layersource.Install(executable); err != nil {
		return err
	}
	unitChanged, err := writeIfChanged(filepath.Join(systemdUnits, layersource.Unit), []byte(unit))
	if err != nil {
		return err
	}
	if active && unitChanged {
		_, _ = fmt.Fprintln(out, "lazycloud-snapshotter keeps its running settings until it restarts on a host that runs no container")
	}
	containerdChanged, err := addContainerdProxy(containerdConfig)
	if err != nil {
		return err
	}
	dockerChanged, err := setDockerStorage(dockerConfig, databaseHost)
	if err != nil {
		return err
	}
	commands := [][]string{{"daemon-reload"}, {"enable", layersource.Unit}}
	if !active {
		commands = append(commands, []string{"start", layersource.Unit})
	}
	if containerdChanged {
		commands = append(commands, []string{"restart", "containerd.service"})
	}
	if containerdChanged || dockerChanged || remapChanged {
		_, _ = fmt.Fprintln(out, "restarting Docker on the lazycloud storage driver")
		commands = append(commands, []string{"restart", "docker.service"})
	}
	return systemctl(out, commands...)
}

func checkDocker() error {
	version, err := exec.CommandContext(context.Background(), "docker", "version", "--format", "{{.Server.Version}}").Output()
	if err != nil {
		return fmt.Errorf("read the Docker version: %w", err)
	}
	major, _, _ := strings.Cut(strings.TrimSpace(string(version)), ".")
	if n, err := strconv.Atoi(major); err != nil || n < minDockerMajor {
		return fmt.Errorf("docker %s is too old; the snapshotter needs Docker %d or later", strings.TrimSpace(string(version)), minDockerMajor)
	}
	return nil
}

func addContainerdProxy(path string) (bool, error) {
	current, err := os.ReadFile(path) //nolint:gosec // Callers pass the constant containerdConfig.
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("read containerd configuration: %w", err)
	}
	if bytes.Contains(current, []byte("[proxy_plugins."+layersource.Snapshotter+"]")) {
		return false, nil
	}
	return writeIfChanged(path, append(current, containerdProxy...))
}

func setDockerStorage(path string, databaseHost bool) (bool, error) {
	current, err := os.ReadFile(path) //nolint:gosec // Callers pass the constant dockerConfig.
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("read Docker configuration: %w", err)
	}
	original, config := map[string]any{}, map[string]any{}
	if len(bytes.TrimSpace(current)) > 0 {
		for _, into := range []*map[string]any{&original, &config} {
			if err := json.Unmarshal(current, into); err != nil {
				return false, fmt.Errorf("parse %s: %w", path, err)
			}
		}
	}
	features, _ := config["features"].(map[string]any)
	if features == nil {
		features = map[string]any{}
	}
	features["containerd-snapshotter"] = true
	config["features"] = features
	config["storage-driver"] = layersource.Snapshotter
	config["live-restore"] = true
	// Remapped, Docker would keep its images in a containerd namespace
	// named after the ids, where the agent's pulls do not land.
	if databaseHost {
		config["userns-remap"] = hostproto.DatabaseRemapUser
		config["containerd-namespace"] = layersource.DockerNamespace
	} else if config["userns-remap"] == hostproto.DatabaseRemapUser {
		delete(config, "userns-remap")
		delete(config, "containerd-namespace")
	}
	if reflect.DeepEqual(original, config) {
		return false, nil
	}
	next, err := json.MarshalIndent(config, "", "    ")
	if err != nil {
		return false, fmt.Errorf("encode Docker configuration: %w", err)
	}
	return writeIfChanged(path, append(next, '\n'))
}

func writeIfChanged(path string, data []byte) (bool, error) {
	if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, data) { //nolint:gosec // Callers pass constant paths under /etc.
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	if err := hostproto.WriteFile(path, data, 0o644); err != nil {
		return false, err
	}
	return true, nil
}

func installSnapshotterCommand(args []string) error {
	set := flag.NewFlagSet("install-snapshotter", flag.ContinueOnError)
	databaseHost := set.Bool("database-host", false, "set Docker up for a database pool host: containers in a user namespace")
	if err := set.Parse(args); err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find the agent executable: %w", err)
	}
	return installSnapshotter(exe, *databaseHost, os.Stderr)
}

// setRemapRange gives the remap user hostproto.DatabaseRemapIDs ids from
// hostproto.DatabaseRemapRoot, and no other range: Docker maps a container
// over every range the user holds.
func setRemapRange(subuid, subgid string) (bool, error) {
	if _, err := user.Lookup(hostproto.DatabaseRemapUser); err != nil {
		var unknown user.UnknownUserError
		if !errors.As(err, &unknown) {
			return false, fmt.Errorf("look up %s: %w", hostproto.DatabaseRemapUser, err)
		}
		cmd := exec.CommandContext(context.Background(), "useradd", "--system", "--user-group", "--no-create-home", "--shell", "/sbin/nologin", hostproto.DatabaseRemapUser)
		if out, err := cmd.CombinedOutput(); err != nil {
			return false, fmt.Errorf("create %s: %w: %s", hostproto.DatabaseRemapUser, err, out)
		}
	}
	changed := false
	for _, path := range []string{subuid, subgid} {
		current, err := os.ReadFile(path) //nolint:gosec // Callers pass /etc/subuid and /etc/subgid.
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("read %s: %w", path, err)
		}
		var next strings.Builder
		for line := range strings.Lines(string(current)) {
			if !strings.HasPrefix(line, hostproto.DatabaseRemapUser+":") {
				next.WriteString(line)
			}
		}
		fmt.Fprintf(&next, "%s:%d:%d\n", hostproto.DatabaseRemapUser, hostproto.DatabaseRemapRoot, hostproto.DatabaseRemapIDs)
		wrote, err := writeIfChanged(path, []byte(next.String()))
		if err != nil {
			return false, err
		}
		changed = changed || wrote
	}
	return changed, nil
}
