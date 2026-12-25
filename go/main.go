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
)

// describeEnv names the file a program writes its manifest to instead of
// running.
const describeEnv = "LAZYCLOUD_DESCRIBE"

// Main is the body of a program that defines apps. In a container it serves
// their workloads, and for `lazycloud deploy` it describes them. Started any
// other way it calls run, whose context ends on an interrupt; a nil run prints
// how to deploy. It exits the process, with 1 when run fails.
//
// Call it from the package that defines the apps: that is the package calls
// from this machine deploy, unless App.Package names another.
func Main(run func(context.Context) error, apps ...*App) {
	if _, file, _, ok := runtime.Caller(1); ok {
		for _, app := range apps {
			app.Package = cmp.Or(app.Package, filepath.Dir(file))
		}
	}
	if os.Getenv(runnerEnv) != "" {
		os.Exit(serveRunner(apps))
	}
	if err := start(run, apps); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func start(run func(context.Context) error, apps []*App) error {
	if path := os.Getenv(describeEnv); path != "" {
		return writeManifest(path, apps)
	}
	if err := errors.Join(registrationProblems(apps)...); err != nil {
		return err
	}
	if run == nil {
		fmt.Println("This program defines LazyCloud apps. Deploy them from its directory with: lazycloud deploy .")
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	// A second interrupt ends a run that does not stop for the first.
	context.AfterFunc(ctx, stop)
	return run(ctx)
}
