// Command lazycloud-traffic carries the traffic of a host's containers beside
// the agent, which starts it with its configuration on standard input. It
// goes on when the agent restarts and ends once an agent has started another
// build and what it carried has ended.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/AmbientWare/lazycloud/internal/telemetry"
	"github.com/AmbientWare/lazycloud/internal/traffic"
)

const onlyServerSampled = 0.0

func main() {
	os.Exit(run())
}

func run() int {
	logger, err := telemetry.LoggerFromEnv("traffic", telemetry.LogText)
	if err != nil {
		fmt.Fprintln(os.Stderr, "traffic:", err)
		return 2
	}
	cfg, err := traffic.ReadConfig(os.Stdin)
	if err != nil {
		logger.Error("the agent starts this program", "error", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	tel, err := telemetry.StartOnHost(ctx, "traffic", cfg.Build, new(onlyServerSampled))
	if err != nil {
		logger.Error("telemetry failed", "error", err)
		return 1
	}
	defer func() { _ = tel.Shutdown(context.WithoutCancel(ctx)) }()
	// The agent waits for the end of standard output.
	ready := func() { _ = os.Stdout.Close() }
	if err := traffic.Run(ctx, cfg, logger.With("build", cfg.Build), tel, ready); err != nil {
		logger.Error("the traffic program failed", "error", err)
		return 1
	}
	return 0
}
