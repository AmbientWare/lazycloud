package control

import (
	"fmt"
	"strings"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/callbacks"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/runtimes"
	"github.com/AmbientWare/lazycloud/internal/schedules"
)

const (
	defaultKeepWarmSeconds   = 10
	scheduledKeepWarmSeconds = 0
	plannerKeepWarmSeconds   = -1
)

func keepsWarmFloor(spec apitypes.WorkloadSpec) bool {
	a := spec.Autoscaler
	return a != nil && a.MinContainers != nil && *a.MinContainers > 0
}

func requiredInput(contract *apitypes.ClientContract) (string, bool) {
	if contract == nil {
		return "", false
	}
	for _, p := range contract.Parameters {
		if p.Required && p.Kind != apitypes.RestPositional && p.Kind != apitypes.RestKeyword {
			return p.Name, true
		}
	}
	return "", false
}

func resolveLifecycle(spec apitypes.WorkloadSpec, out *apitypes.WorkloadSpec) error {
	if spec.Cron != nil {
		cron, err := schedules.ParseCron(*spec.Cron)
		if err != nil {
			return invalidSpec(spec.Name, err.Error())
		}
		if input, ok := requiredInput(spec.ClientContract); ok {
			return invalidSpec(spec.Name, fmt.Sprintf("a scheduled run passes no inputs, and input %q has no default; give it one or remove cron", input))
		}
		normalized := cron.String()
		out.Cron = &normalized
	}
	warmFloor := keepsWarmFloor(*out)
	if spec.KeepWarmSeconds != nil && *spec.KeepWarmSeconds < 0 && !warmFloor && spec.Pod == nil {
		return invalidSpec(spec.Name, "keep_warm_seconds of -1 is only supported for functions with a warm floor (autoscaler.min_containers above zero)")
	}
	keepWarm := defaultKeepWarmSeconds
	switch {
	case warmFloor:
		keepWarm = plannerKeepWarmSeconds
	case spec.KeepWarmSeconds != nil:
		keepWarm = *spec.KeepWarmSeconds
	case spec.Cron != nil:
		keepWarm = scheduledKeepWarmSeconds
	}
	out.KeepWarmSeconds = &keepWarm

	if spec.CallbackUrl != nil {
		out.CallbackUrl = nil
		if strings.TrimSpace(*spec.CallbackUrl) != "" {
			target, err := callbacks.TargetURL(*spec.CallbackUrl)
			if err != nil {
				return invalidSpec(spec.Name, "callback_url "+err.Error())
			}
			out.CallbackUrl = &target
		}
	}
	out.InProcess = new(pick.Or(spec.InProcess, false))
	secrets := []string{}
	if spec.Secrets != nil {
		secrets = append(secrets, *spec.Secrets...)
	}
	out.Secrets = &secrets
	hooks := apitypes.LifecycleHooks{}
	if spec.LifecycleHooks != nil {
		hooks = *spec.LifecycleHooks
	}
	for _, refs := range []**apitypes.HookReferences{
		&hooks.OnStart, &hooks.OnRunning, &hooks.OnSuccess, &hooks.OnError, &hooks.OnRetry, &hooks.OnFailure, &hooks.OnFinish, &hooks.OnStop,
	} {
		*refs = new(pick.Or(*refs, apitypes.HookReferences{}))
	}
	out.LifecycleHooks = &hooks
	return nil
}

// checkHandler takes a spec whose defaults are resolved.
func checkHandler(spec apitypes.WorkloadSpec) error {
	invalid := func(reason string) error { return invalidSpec(spec.Name, reason) }
	switch {
	case spec.Handler == nil:
		return invalid("handler is required")
	case spec.Runtime == nil:
		return invalid("runtime is required with a handler")
	case spec.Checkpoint != nil && (spec.Checkpoint.ReadinessPath != nil || spec.Checkpoint.ReadinessPort != nil):
		return invalid("checkpoint readiness applies to pods; a handler is snapshotted once it has loaded")
	}
	runtime, err := runtimes.Of(*spec.Runtime)
	if err != nil {
		return invalid(err.Error())
	}
	if err := runtime.Check(spec); err != nil {
		return invalid(err.Error())
	}
	return nil
}
