package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud/internal/agent"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
)

//go:embed agent-service.sh
var serviceWrapper string

const (
	wrapperName                   = "agent-service.sh"
	joinTokenName                 = "join-token"
	systemdUnits                  = "/etc/systemd/system"
	agentCPUWeightAboveContainers = 1000
)

var serviceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]*$`)

func installService(args []string) error {
	j := newJoinFlags("install-service")
	name := j.set.String("service-name", "lazycloud-agent", "systemd unit name")
	if err := j.parse(args); err != nil {
		return err
	}
	if !serviceName.MatchString(*name) {
		return fmt.Errorf("service name %q is not a unit name", *name)
	}
	if info, err := os.Stat("/run/systemd/system"); err != nil || !info.IsDir() {
		return errors.New("install-service requires systemd")
	}
	root, err := releaseRoot(j.cfg.Executable)
	if err != nil {
		return err
	}
	state := j.cfg.StateDir
	if err := os.MkdirAll(state, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	if err := os.Chmod(state, 0o700); err != nil {
		return fmt.Errorf("restrict state directory: %w", err)
	}
	joinArgs := serviceArgs(j)
	if j.cfg.JoinToken != "" {
		tokenFile := filepath.Join(state, joinTokenName)
		if err := os.WriteFile(tokenFile, []byte(j.cfg.JoinToken+"\n"), 0o600); err != nil {
			return fmt.Errorf("write join token: %w", err)
		}
		joinArgs = append(joinArgs, "--join-token-file="+tokenFile)
	}
	wrapper := filepath.Join(root, wrapperName)
	if err := os.WriteFile(wrapper, []byte(serviceWrapper), 0o600); err != nil {
		return fmt.Errorf("write service wrapper: %w", err)
	}
	if err := installSnapshotter(j.cfg.Executable, j.cfg.DatabaseHost, os.Stderr); err != nil {
		return err
	}
	unit := filepath.Join(systemdUnits, *name+".service")
	if err := os.WriteFile(unit, []byte(renderUnit(root, state, wrapper, joinArgs)), 0o644); err != nil {
		return fmt.Errorf("write systemd unit: %w", err)
	}
	return systemctl(os.Stderr, []string{"daemon-reload"}, []string{"enable", *name + ".service"}, []string{"restart", *name + ".service"})
}

func systemctl(out io.Writer, commands ...[]string) error {
	for _, command := range commands {
		cmd := exec.CommandContext(context.Background(), "systemctl", command...)
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("systemctl %s: %w", strings.Join(command, " "), err)
		}
	}
	return nil
}

func releaseRoot(executable string) (string, error) {
	exe, err := resolveAgent(executable)
	if err != nil {
		return "", err
	}
	releases := filepath.Dir(filepath.Dir(exe))
	if filepath.Base(releases) != agent.ReleasesDir || filepath.Base(exe) != agent.AgentExecutable {
		return "", fmt.Errorf("install-service runs from an installed release, <root>/releases/<version>/%s; this is %s", agent.AgentExecutable, exe)
	}
	return filepath.Dir(releases), nil
}

func resolveAgent(executable string) (string, error) {
	exe, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return "", fmt.Errorf("resolve the agent executable: %w", err)
	}
	return exe, nil
}

func serviceArgs(j *joinFlags) []string {
	cfg := j.cfg
	resolved := map[string]string{"runtime-dir": cfg.RuntimeDir, "supervisor": cfg.SupervisorPath, "traffic": cfg.TrafficPath, "join-token-file": cfg.JoinTokenFile}
	restatedInOrder := []string{"server", "label"}
	passedInEnvironmentOrFile := []string{"state-dir", "join-token"}
	installOnly := []string{"service-name"}
	args := []string{"join", "--server=" + cfg.Server}
	j.set.Visit(func(f *flag.Flag) {
		if slices.Contains(restatedInOrder, f.Name) || slices.Contains(passedInEnvironmentOrFile, f.Name) || slices.Contains(installOnly, f.Name) {
			return
		}
		value, ok := resolved[f.Name]
		if !ok {
			value = f.Value.String()
		}
		args = append(args, "--"+f.Name+"="+value)
	})
	for _, key := range slices.Sorted(maps.Keys(cfg.Labels)) {
		args = append(args, "--label="+key+"="+cfg.Labels[key])
	}
	return args
}

func renderUnit(root, state, wrapper string, args []string) string {
	command := append([]string{"/bin/sh", wrapper}, args...)
	quoted := make([]string, len(command))
	for i, arg := range command {
		// ExecStart expands $NAME; Environment= does not.
		quoted[i] = strings.ReplaceAll(systemdQuote(arg), "$", "$$")
	}
	removed := strconv.Itoa(exitRemoved)
	return strings.Join([]string{
		"[Unit]",
		"Description=LazyCloud agent",
		"Wants=docker.service network-online.target " + layersource.Unit,
		"After=docker.service network-online.target " + layersource.Unit,
		"",
		"[Service]",
		"Type=simple",
		"Environment=" + systemdQuote("LAZYCLOUD_AGENT_ROOT="+root),
		"Environment=" + systemdQuote("LAZYCLOUD_AGENT_STATE_DIR="+state),
		"ExecStart=" + strings.Join(quoted, " "),
		"Restart=on-failure",
		"RestartPreventExitStatus=" + strconv.Itoa(exitStopped),
		"SuccessExitStatus=" + removed,
		// The shell reads the status; systemd expands a single $ itself.
		`ExecStopPost=/bin/sh -c 'if [ "$$EXIT_STATUS" = ` + removed + ` ]; then systemctl disable %n; fi'`,
		"RestartSec=15",
		"KillSignal=SIGINT",
		// The traffic program goes on while the agent restarts.
		"KillMode=process",
		"TimeoutStopSec=" + strconv.Itoa(int(agent.StopTimeout/time.Second)),
		"LimitNOFILE=1048576",
		"CPUWeight=" + strconv.Itoa(agentCPUWeightAboveContainers),
		"",
		"[Install]",
		"WantedBy=multi-user.target",
		"",
	}, "\n")
}

func systemdQuote(value string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "%", "%%")
	return `"` + r.Replace(value) + `"`
}
