package lazycloud

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
)

const describeEnv = "LAZYCLOUD_DESCRIBE"

// Main is the body of a program that defines apps. In a container it serves
// their workloads, and for `lazycloud deploy` it describes them. Started any
// other way it calls run, whose context ends on an interrupt; a nil run prints
// how to deploy. It exits the process, with 1 when run fails.
//
// Call it from the package that defines the apps: that is the package calls
// from this machine deploy, unless App.File names another.
func Main(run func(context.Context) error, apps ...*App) {
	_, file, _, ok := runtime.Caller(1)
	if ok {
		for _, app := range apps {
			app.File = cmp.Or(app.File, file)
		}
	}
	if os.Getenv(runnerEnv) != "" {
		os.Exit(serveRunner(apps))
	}
	if err := start(run, apps, strings.TrimSuffix(filepath.Base(file), ".go")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func start(run func(context.Context) error, apps []*App, program string) error {
	if path := os.Getenv(describeEnv); path != "" {
		return writeManifest(path, apps)
	}
	if run == nil {
		if _, err := describe(apps); err != nil {
			return err
		}
		fmt.Println("This program defines LazyCloud apps. Deploy them from its directory with: lazycloud deploy " + program)
		return nil
	}
	if err := errors.Join(registrationProblems(apps)...); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	// A second interrupt ends a run that does not stop for the first.
	context.AfterFunc(ctx, stop)
	return run(ctx)
}
