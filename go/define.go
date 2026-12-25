package lazycloud

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/api"
	"github.com/AmbientWare/lazycloud-go/internal/manifest"
)

// What a workload gets for the options left unset.
const (
	defaultCPU             = 0.125
	defaultPodCPU          = 1.0
	defaultMemory          = "128Mi"
	defaultFunctionRetries = 3
	defaultFunctionTimeout = time.Hour
	defaultHTTPTimeout     = 3 * time.Minute
	defaultHTTPKeepWarm    = 3 * time.Minute
	defaultHTTPPending     = 100
	defaultPodKeepWarm     = 10 * time.Minute
	defaultDevboxKeepWarm  = 30 * time.Minute
	defaultReadyTimeout    = 10 * time.Minute
	defaultReadyInterval   = time.Second
)

var (
	appName      = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	workloadName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,62}$`)
)

// writeManifest describes apps in a file only this user can read, since a
// manifest can hold registry credentials.
func writeManifest(path string, apps []*App) error {
	described, err := describe(apps)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(described)
	if err != nil {
		return fmt.Errorf("encode the manifest: %w", err)
	}
	if err := os.WriteFile(path, encoded, 0o600); err != nil { //nolint:gosec // G703: the CLI that starts the program names the file.
		return fmt.Errorf("write the manifest: %w", err)
	}
	return nil
}

func describe(apps []*App) (manifest.Manifest, error) {
	described := manifest.Manifest{ProtocolVersion: manifest.N1, Apps: []manifest.App{}}
	problems := registrationProblems(apps)
	for i, app := range apps {
		if !appName.MatchString(app.name) {
			problems = append(problems, fmt.Errorf("app %q: a name is lowercase letters, digits and underscores, starts with a letter and has at most 63 characters", app.name))
		}
		if slices.ContainsFunc(apps[:i], func(other *App) bool { return other.name == app.name }) {
			problems = append(problems, fmt.Errorf("two apps are named %q", app.name))
		}
		workloads := []manifest.Workload{}
		for _, w := range app.workloads {
			workload, err := describeWorkload(app, w)
			workloads = append(workloads, workload)
			problems = append(problems, err)
		}
		described.Apps = append(described.Apps, manifest.App{Name: app.name, Workloads: workloads})
	}
	return described, errors.Join(problems...)
}

func registrationProblems(apps []*App) []error {
	var problems []error
	for _, app := range apps {
		problems = append(problems, app.problems...)
	}
	return problems
}

// definition is a workload's manifest entry while its options fill it in.
type definition struct {
	app, name string
	spec      api.WorkloadSpec
	workload  manifest.Workload
	problems  []error
}

func define(app *App, w workload) (*definition, error) {
	kind, name := w.identity()
	d := &definition{app: app.name, name: name, spec: api.WorkloadSpec{Kind: kind, Name: name}}
	if !workloadName.MatchString(name) {
		d.failf("a name is letters, digits, underscores and hyphens, starts with a letter or underscore and has at most 63 characters")
	}
	w.define(d)
	problems := make([]error, len(d.problems))
	for i, problem := range d.problems {
		problems[i] = fmt.Errorf("app %s, %s %q: %w", app.name, kind, name, problem)
	}
	return d, errors.Join(problems...)
}

func describeWorkload(app *App, w workload) (manifest.Workload, error) {
	d, problems := define(app, w)
	// The manifest's spec has no source and no image: the CLI adds them.
	spec, err := json.Marshal(struct {
		api.WorkloadSpec
		Source *struct{} `json:"source,omitempty"`
		Image  *struct{} `json:"image,omitempty"`
	}{WorkloadSpec: d.spec})
	if err != nil {
		problems = errors.Join(problems, fmt.Errorf("encode %s.%s: %w", app.name, d.name, err))
	}
	d.workload.Spec = spec
	return d.workload, problems
}

func (d *definition) failf(format string, args ...any) {
	d.problems = append(d.problems, fmt.Errorf(format, args...))
}

// fail records err, when there is one, as a problem with option.
func (d *definition) fail(option string, err error) {
	switch {
	case err == nil:
	case option == "":
		d.problems = append(d.problems, err)
	default:
		d.failf("%s: %w", option, err)
	}
}

// known refuses a value the public API has no name for.
func (d *definition) known(option string, value interface{ Valid() bool }) {
	if !value.Valid() {
		d.failf("%s: %q is not a value it takes", option, value)
	}
}

func (f *Function[In, Out]) define(d *definition) {
	o := f.options
	d.container(o.Resources, defaultCPU, o.Placement, true, o.Environment)
	d.handler(f.handler == nil, len(o.OnStart), o.Hooks)
	d.contract(clientContract(reflect.TypeFor[In](), reflect.TypeFor[Out](), resultSchema))
	d.retries(o.Retries, o.RetryDelay, o.RetryPolicy, defaultFunctionRetries)
	d.queue(o.MaxPendingTasks, o.Autoscaler, o.CallbackURL)
	d.spec.TimeoutSeconds = d.seconds("Timeout", cmp.Or(o.Timeout, defaultFunctionTimeout))
	d.spec.Concurrency = new(cmp.Or(o.Concurrency, 1))
	if o.KeepWarm != nil {
		d.spec.KeepWarmSeconds = d.seconds("KeepWarm", *o.KeepWarm)
	}
	d.spec.Cron = unlessZero(o.Cron)
	d.spec.InProcess = unlessZero(o.InProcess)
	d.spec.Authorized = onlyFalse(o.Authorized)
}

func (e *Endpoint[In, Out]) define(d *definition) {
	o := e.options
	d.container(o.Resources, defaultCPU, o.Placement, true, o.Environment)
	d.handler(e.handler == nil, len(o.OnStart), Hooks{})
	d.contract(clientContract(reflect.TypeFor[In](), reflect.TypeFor[Out](), responseSchema))
	d.retries(o.Retries, o.RetryDelay, o.RetryPolicy, 0)
	d.http(api.HttpKindEndpoint, o.HTTPOptions)
	d.spec.Http.Route = new("/" + strings.TrimLeft(o.Route, "/"))
	methods := []api.HttpMethod{api.HttpMethodGET, api.HttpMethodPOST}
	if len(o.Methods) > 0 {
		methods = nil
	}
	for _, name := range o.Methods {
		method := api.HttpMethod(strings.ToUpper(strings.TrimSpace(name)))
		d.known("Methods", method)
		methods = append(methods, method)
	}
	d.spec.Http.Methods = &methods
}

func (w *Web) define(d *definition) {
	d.web(api.HttpKindWeb, w.handler == nil, w.options)
}

func (r *Realtime[In, Out]) define(d *definition) {
	d.web(api.HttpKindRealtime, r.handler == nil, r.options)
	d.fail("its messages", messageTypes[In, Out]())
}

func (d *definition) web(kind api.HttpKind, unhandled bool, o WebOptions) {
	d.container(o.Resources, defaultCPU, o.Placement, true, o.Environment)
	d.handler(unhandled, len(o.OnStart), Hooks{})
	d.http(kind, o.HTTPOptions)
}

func (p *Pod) define(d *definition) {
	if p.devbox != nil {
		d.devbox(*p.devbox)
		return
	}
	o := p.options
	d.container(o.Resources, defaultPodCPU, o.Placement, true, o.Environment)
	d.spec.KeepWarmSeconds = d.seconds("KeepWarm", valueOr(o.KeepWarm, defaultPodKeepWarm))
	d.spec.Authorized = new(valueOr(o.Authorized, false))
	d.pod(api.PodKindPod, o.Command, o.Ports, o.Network)
	d.spec.Pod.Tcp = unlessZero(o.TCP)
	d.spec.Pod.Ssh = unlessZero(o.SSH)
	d.disks(nil, o.Disks)
	if check := o.HealthCheck; check != nil {
		if !strings.HasPrefix(check.Path, "/") {
			d.failf("HealthCheck needs a Path that starts with /")
		}
		d.spec.Pod.HealthCheck = &api.HealthCheck{Path: check.Path, Port: unlessZero(check.Port)}
	}
	if checkpoint := o.Checkpoint; checkpoint != nil {
		if !strings.HasPrefix(checkpoint.ReadinessPath, "/") || checkpoint.ReadinessPort == 0 {
			d.failf("Checkpoint needs a ReadinessPath that starts with / and a ReadinessPort")
		}
		interval := cmp.Or(checkpoint.ReadinessInterval, defaultReadyInterval)
		d.spec.Checkpoint = &api.CheckpointSpec{
			ReadinessPath:            &checkpoint.ReadinessPath,
			ReadinessPort:            &checkpoint.ReadinessPort,
			ReadinessTimeoutSeconds:  d.seconds("ReadinessTimeout", cmp.Or(checkpoint.ReadinessTimeout, defaultReadyTimeout)),
			ReadinessIntervalSeconds: new(float32(interval.Seconds())),
		}
	}
}

func (d *definition) devbox(o DevboxOptions) {
	if o.Memory == "" {
		d.failf("a devbox needs Memory, such as 8Gi")
	}
	d.container(o.Resources, defaultPodCPU, o.Placement, false, o.Environment)
	d.agents(o.Image, o.Agents)
	d.spec.KeepWarmSeconds = d.seconds("KeepWarm", valueOr(o.KeepWarm, defaultDevboxKeepWarm))
	d.spec.Authorized = new(false)
	d.pod(api.PodKindDevbox, o.Command, o.Ports, Network{})
	size, err := diskBytes(o.RootDisk)
	d.fail("RootDisk", err)
	if err == nil && size < minDevboxDiskBytes {
		d.failf("RootDisk: a devbox's disk must be at least 10Gi, not %s", o.RootDisk)
	}
	d.disks([]api.DiskMountSpec{{Name: d.name, SizeBytes: size, MountPath: "/"}}, o.Disks)
}

func (s *Sandbox) define(d *definition) {
	o := s.options
	d.container(o.Resources, defaultCPU, o.Placement, true, o.Environment)
	d.spec.KeepWarmSeconds = d.seconds("KeepWarm", valueOr(o.KeepWarm, defaultPodKeepWarm))
	d.spec.Authorized = new(valueOr(o.Authorized, false))
	command := o.Command
	if len(command) == 0 {
		command = []string{"tail", "-f", "/dev/null"}
	}
	ports := map[string]int{}
	for _, port := range o.Ports {
		if port < 1 || port > math.MaxUint16 {
			d.failf("Ports: %d is not a port between 1 and 65535", port)
		}
		ports[strconv.Itoa(port)] = port
	}
	d.pod(api.PodKindSandbox, command, ports, o.Network)
	if !o.SyncLocalDir {
		d.workload.SyncSource = new(false)
	}
}

func (d *definition) container(r Resources, cpu float64, p Placement, preemptible bool, e Environment) {
	d.resources(r, cpu)
	d.placement(p, preemptible)
	d.environment(e)
}

func (d *definition) resources(r Resources, cpu float64) {
	resources := &d.spec.Resources
	resources.CpuMillis = *millis(cmp.Or(r.CPU, cpu))
	if r.CPULimit != 0 {
		resources.CpuLimitMillis = millis(r.CPULimit)
	}
	resources.MemoryMib = *d.mebibytes("Memory", cmp.Or(r.Memory, defaultMemory))
	if r.MemoryLimit != "" {
		resources.MemoryLimitMib = d.mebibytes("MemoryLimit", r.MemoryLimit)
	}
	if r.Disk != "" {
		resources.DiskMib = d.mebibytes("Disk", r.Disk)
	}
	var models []api.GpuType
	for _, model := range r.GPU {
		gpu := api.GpuType(model)
		d.known("GPU", gpu)
		if !slices.Contains(models, gpu) {
			models = append(models, gpu)
		}
	}
	if i := slices.Index(models, api.Any); i >= 0 && i < len(models)-1 {
		d.failf("GPU: AnyGPU takes whatever has capacity, so nothing after it is reached; put it last")
	}
	if models != nil {
		resources.Gpu = &models
	}
	if r.GPUCount < 0 {
		d.failf("GPUCount cannot be negative")
	}
	resources.GpuCount = unlessZero(r.GPUCount)
}

func millis(cores float64) *int { return new(int(math.RoundToEven(cores * 1000))) }

func (d *definition) mebibytes(option, size string) *int {
	mib, err := mebibytes(size)
	d.fail(option, err)
	return &mib
}

func (d *definition) placement(p Placement, preemptible bool) {
	if p.Machine != "" && (p.Region != "" || p.AvailabilityZone != "") {
		d.failf("a Machine cannot be combined with a Region or AvailabilityZone")
	}
	placement := api.Placement{
		Machine:          unlessZero(p.Machine),
		Region:           unlessZero(api.Region(p.Region)),
		AvailabilityZone: unlessZero(p.AvailabilityZone),
		Preemptible:      onlyFalse(new(valueOr(p.Preemptible, preemptible))),
	}
	if placement.Region != nil {
		d.known("Region", *placement.Region)
	}
	if placement != (api.Placement{}) {
		d.spec.Placement = &placement
	}
}

func (d *definition) environment(e Environment) {
	image, err := e.Image.describe()
	d.fail("Image", err)
	d.workload.Image = image
	if len(e.Env) > 0 {
		d.spec.Environment = &e.Env
	}
	if len(e.Metadata) > 0 {
		d.spec.Metadata = &e.Metadata
	}
	databases, secrets, err := describeDatabases(e.Databases)
	d.fail("Databases", err)
	if len(databases) > 0 {
		d.workload.Databases = &databases
	}
	if secrets = unique(slices.Concat(e.Secrets, secrets)); len(secrets) > 0 {
		d.spec.Secrets = &secrets
	}
	var volumes []api.VolumeMountSpec
	for _, volume := range e.Volumes {
		spec, err := volume.volumeSpec()
		d.fail("Volumes", err)
		volumes = append(volumes, spec)
	}
	if volumes != nil {
		d.spec.Volumes = &volumes
	}
	d.spec.DockerEnabled = unlessZero(e.Docker)
}

// handler names what the runner loads: the workload, and each hook by its
// event and position.
func (d *definition) handler(missing bool, startHooks int, hooks Hooks) {
	if missing {
		d.failf("its handler is nil")
	}
	name := handlerName(d.app, d.spec.Kind, d.name)
	d.spec.Runtime = new(api.Go)
	d.spec.Handler = &name
	references := func(event string, count int) *api.HookReferences {
		var names api.HookReferences
		for i := range count {
			names = append(names, hookName(name, event, i))
		}
		if names == nil {
			return nil
		}
		return &names
	}
	lifecycle := api.LifecycleHooks{
		OnStart:   references(onStart, startHooks),
		OnRunning: references(onRunning, len(hooks.OnRunning)),
		OnSuccess: references(onSuccess, len(hooks.OnSuccess)),
		OnError:   references(onError, len(hooks.OnError)),
		OnRetry:   references(onRetry, len(hooks.OnRetry)),
		OnFailure: references(onFailure, len(hooks.OnFailure)),
		OnFinish:  references(onFinish, len(hooks.OnFinish)),
	}
	if lifecycle != (api.LifecycleHooks{}) {
		d.spec.LifecycleHooks = &lifecycle
	}
}

func (d *definition) contract(contract *api.ClientContract, err error) {
	d.fail("", err)
	d.spec.ClientContract = contract
}

func (d *definition) http(kind api.HttpKind, o HTTPOptions) {
	domain := strings.ToLower(strings.TrimRight(strings.TrimSpace(o.Domain), "."))
	d.spec.Http = &api.HttpSpec{Kind: kind, Workers: new(cmp.Or(o.Workers, 1)), Domain: unlessZero(domain)}
	d.queue(cmp.Or(o.MaxPendingTasks, defaultHTTPPending), o.Autoscaler, o.CallbackURL)
	d.spec.TimeoutSeconds = d.seconds("Timeout", cmp.Or(o.Timeout, defaultHTTPTimeout))
	d.spec.Concurrency = new(cmp.Or(o.Concurrency, 1))
	d.spec.KeepWarmSeconds = d.seconds("KeepWarm", valueOr(o.KeepWarm, defaultHTTPKeepWarm))
	d.spec.Authorized = onlyFalse(o.Authorized)
	if o.Checkpoint {
		d.spec.Checkpoint = &api.CheckpointSpec{}
	}
}

func (d *definition) queue(maxPending int, autoscaler *Autoscaler, callbackURL string) {
	d.spec.MaxPendingTasks = unlessZero(maxPending)
	if autoscaler != nil {
		most := cmp.Or(autoscaler.MaxContainers, 1)
		if autoscaler.MinContainers > most {
			d.failf("Autoscaler: MinContainers cannot exceed MaxContainers, which is %d", most)
		}
		d.spec.Autoscaler = &api.Autoscaler{
			MinContainers:     &autoscaler.MinContainers,
			MaxContainers:     &most,
			TasksPerContainer: new(cmp.Or(autoscaler.TasksPerContainer, 1)),
		}
	}
	if callbackURL = strings.TrimSpace(callbackURL); callbackURL != "" {
		d.fail("CallbackURL", checkCallbackURL(callbackURL))
		d.spec.CallbackUrl = &callbackURL
	}
}

func checkCallbackURL(text string) error {
	parsed, err := url.Parse(text)
	switch {
	case err != nil:
		return fmt.Errorf("read the URL: %w", err)
	case parsed.Scheme != "http" && parsed.Scheme != "https":
		return errors.New("it must use http or https")
	case parsed.Hostname() == "":
		return errors.New("it must include a hostname")
	case parsed.User != nil:
		return errors.New("it must not contain credentials")
	case parsed.Fragment != "":
		return errors.New("it must not contain a fragment")
	}
	return nil
}

func (d *definition) retries(retries *int, delay time.Duration, policy *RetryPolicy, standard int) {
	if policy == nil {
		policy = &RetryPolicy{MaxAttempts: max(valueOr(retries, standard), 0) + 1, Delay: delay}
	} else if retries != nil || delay != 0 {
		d.failf("set RetryPolicy, or Retries and RetryDelay, not both")
	}
	spec := &api.RetryPolicy{
		MaxAttempts:  cmp.Or(policy.MaxAttempts, 1),
		DelaySeconds: new(float32(policy.Delay.Seconds())),
		Backoff:      new(api.RetryPolicyBackoff(cmp.Or(policy.Backoff, BackoffFixed))),
	}
	d.known("RetryPolicy.Backoff", *spec.Backoff)
	if policy.MaxDelay != 0 {
		if policy.MaxDelay < policy.Delay {
			d.failf("RetryPolicy: MaxDelay cannot be lower than Delay")
		}
		spec.MaxDelaySeconds = new(float32(policy.MaxDelay.Seconds()))
	}
	var kinds []api.RetryPolicyRetryOn
	for _, kind := range unique(policy.RetryOn) {
		d.known("RetryPolicy.RetryOn", api.RetryPolicyRetryOn(kind))
		kinds = append(kinds, api.RetryPolicyRetryOn(kind))
	}
	if kinds != nil {
		spec.RetryOn = &kinds
	}
	d.spec.RetryPolicy = spec
}

func (d *definition) pod(kind api.PodKind, command []string, ports map[string]int, network Network) {
	pod := &api.PodSpec{Kind: kind, BlockNetwork: unlessZero(network.BlockNetwork)}
	if len(command) > 0 {
		pod.Command = &command
	}
	if len(ports) > 0 {
		pod.Ports = &ports
	}
	if network.AllowList != nil {
		pod.AllowList = &network.AllowList
	}
	d.spec.Pod = pod
}

func (d *definition) disks(mounts []api.DiskMountSpec, disks []Disk) {
	for _, disk := range disks {
		mount, err := disk.mount()
		d.fail("Disks", err)
		mounts = append(mounts, mount)
	}
	if mounts != nil {
		d.spec.Disks = &mounts
	}
}

// agents asks for coding agents in the image: all of them when nil.
func (d *definition) agents(image *Image, agents []AgentHarness) {
	all := []AgentHarness{Codex, ClaudeCode, OpenCode, Pi}
	if agents == nil {
		agents = all
	}
	names := []string{}
	for _, agent := range unique(agents) {
		if !slices.Contains(all, agent) {
			d.failf("Agents: %q is not an agent a devbox can install", agent)
		}
		names = append(names, string(agent))
	}
	if len(names) == 0 {
		return
	}
	if image != nil && image.ID != "" {
		d.failf("Agents are installed while an image builds, and Image.ID names a built one; set Agents to an empty list to skip them")
	}
	d.workload.Image.AgentHarnesses = &names
}

func (d *definition) seconds(option string, value time.Duration) *int {
	if value%time.Second != 0 {
		d.failf("%s: %s is not whole seconds", option, value)
	}
	return new(int(value / time.Second))
}

var sizeText = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)(ki?|m[ib]?|g[ib]?|t[ib]?)?$`)

// mebibytes reads a size such as 512Mi or 4Gi. A bare number is mebibytes.
func mebibytes(size string) (int, error) {
	parts := sizeText.FindStringSubmatch(strings.ToLower(strings.TrimSpace(size)))
	if parts == nil {
		return 0, fmt.Errorf("%q is not a size such as 512Mi or 4Gi", size)
	}
	number, err := strconv.ParseFloat(parts[1], 64)
	if err != nil {
		return 0, fmt.Errorf("read the size %q: %w", size, err)
	}
	switch {
	case strings.HasPrefix(parts[2], "k"):
		number /= 1 << 10
	case strings.HasPrefix(parts[2], "g"):
		number *= 1 << 10
	case strings.HasPrefix(parts[2], "t"):
		number *= 1 << 20
	}
	return int(number), nil
}

func valueOr[T any](value *T, standard T) T {
	if value == nil {
		return standard
	}
	return *value
}

func unlessZero[T comparable](value T) *T {
	var zero T
	if value == zero {
		return nil
	}
	return &value
}

// onlyFalse drops a true the public API assumes anyway.
func onlyFalse(value *bool) *bool {
	if value == nil || *value {
		return nil
	}
	return value
}

func unique[T comparable](values []T) []T {
	var kept []T
	for _, value := range values {
		if !slices.Contains(kept, value) {
			kept = append(kept, value)
		}
	}
	return kept
}
