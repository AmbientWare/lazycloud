// Package agent runs commands and Claude Code inside a sandbox, as an
// unprivileged user.
package agent

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

const (
	user = "agent"
	// Home is the agent user's home directory.
	Home = "/home/agent"
	// RepositoryDir is where the repository is checked out.
	RepositoryDir = Home + "/repo"

	modelAPIHost = "api.anthropic.com"
	// ModelAPIRange is Anthropic's published inbound range for its API. Agent
	// sandboxes reach nothing else, DNS included, so the API's name is pinned in
	// /etc/hosts.
	ModelAPIRange = "160.79.104.0/23"
)

// Start creates a sandbox. The caller stops it when done, so that it stops
// billing.
func Start(ctx context.Context, sandbox *lazycloud.Sandbox) (instance *lazycloud.SandboxInstance, stop func(), err error) {
	instance, err = sandbox.Create(ctx, lazycloud.SandboxRun{})
	if err != nil {
		return nil, nil, err
	}
	return instance, func() {
		if err := instance.Stop(context.WithoutCancel(ctx)); err != nil {
			slog.ErrorContext(ctx, "the sandbox was not stopped", "sandbox", instance.ID, "error", err)
		}
	}, nil
}

// Command is a command for the agent user, who cannot change /etc/hosts or
// root's files.
func Command(dir string, args ...string) lazycloud.SandboxCommand {
	asUser := []string{"setpriv", "--reuid=" + user, "--regid=" + user, "--init-groups"}
	return lazycloud.SandboxCommand{
		Command: append(asUser, args...),
		CWD:     dir,
		Env:     map[string]string{"HOME": Home},
	}
}

// Run runs a command to completion within a time limit and returns what it
// printed. A non-zero exit is an error.
func Run(ctx context.Context, instance *lazycloud.SandboxInstance, limit time.Duration, command lazycloud.SandboxCommand) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	done, err := instance.Run(ctx, command)
	if err != nil {
		return "", err
	}
	if *done.ExitCode != 0 {
		return "", fmt.Errorf("%q exited with %d: %s", done.Command, *done.ExitCode, Tail(done.Stdout+done.Stderr, 2000))
	}
	return done.Stdout, nil
}

// PinModelAPI looks up the model API here, where DNS works, and pins its address
// in the sandbox.
func PinModelAPI(ctx context.Context, instance *lazycloud.SandboxInstance) error {
	address, err := modelAPIAddress(ctx)
	if err != nil {
		return err
	}
	_, err = Run(ctx, instance, 30*time.Second, lazycloud.SandboxCommand{
		Command: []string{"sh", "-c", `printf "%s %s\n" "$1" "$2" >> /etc/hosts`, "sh", address.String(), modelAPIHost},
		CWD:     "/",
	})
	return err
}

func modelAPIAddress(ctx context.Context) (netip.Addr, error) {
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", modelAPIHost)
	if err != nil {
		return netip.Addr{}, err
	}
	allowed := netip.MustParsePrefix(ModelAPIRange)
	for _, address := range addresses {
		if allowed.Contains(address.Unmap()) {
			return address.Unmap(), nil
		}
	}
	return netip.Addr{}, fmt.Errorf("%s resolves outside %s; update ModelAPIRange", modelAPIHost, ModelAPIRange)
}

// Head is the start of a text, at most a number of bytes long. It leaves out a
// character the limit splits, which GitHub's API could not be sent.
func Head(text string, limit int) string {
	return strings.ToValidUTF8(text[:min(len(text), limit)], "")
}

func Tail(text string, limit int) string {
	return strings.ToValidUTF8(text[max(0, len(text)-limit):], "")
}
