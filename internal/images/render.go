package images

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/parser"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
)

const (
	pythonBaseOS       = "docker.io/library/debian:trixie-slim@sha256:a29215f6a35e51e22adffa17f89e9d2ef06214e64a2bad10d765c46aea49f11f"
	poetryVersion      = "2.2.1"
	managedPython      = "/opt/runtime-python"
	projectEnvironment = "/opt/lazycloud/.venv"
	poetryEnvironment  = "/opt/lazycloud/poetry"
	workdir            = "/workspace"
	identityFormat     = 2
)

func pipBoundaryFlags() []string {
	return []string{
		"--no-deps", "--only-binary", "--no-binary", "--prefer-binary", "--require-hashes", "--pre",
		"--ignore-requires-python", "--no-pin", "--force-reinstall", "--freeze-installed",
		"--update-deps", "--no-update-deps",
	}
}

// PythonVersions are the Python minor versions images and the managed
// image support.
func PythonVersions() []string {
	return []string{
		string(apitypes.N311), string(apitypes.N312), string(apitypes.N313), string(apitypes.N314),
	}
}

var (
	pythonVersionPattern = regexp.MustCompile(`^(` + strings.ReplaceAll(strings.Join(PythonVersions(), "|"), ".", `\.`) + `)(\.[0-9]{1,3})?$`)
	envNamePattern       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	plainEnvValue        = regexp.MustCompile(`^[A-Za-z0-9_./:@+-]+$`)
)

type spec struct {
	python            *string
	micromamba        bool
	base              string
	architecture      string
	packages          []string
	steps             []apitypes.ImageStep
	commands          []string
	env               map[string]string
	dockerfile        string
	from              string
	context           []byte
	secrets           []string
	secretVersionsKey string
	gpu               string
}

func minorVersion(version string) string {
	parts := strings.SplitN(version, ".", 3)
	return parts[0] + "." + parts[1]
}

func validate(def apitypes.ImageDefinition) (spec, error) {
	if def.PythonVersion != nil && !pythonVersionPattern.MatchString(*def.PythonVersion) {
		versions := PythonVersions()
		return spec{}, apitypes.Invalid("python_version %q is not %s to %s or a patch release of them", *def.PythonVersion, versions[0], versions[len(versions)-1])
	}
	s := spec{python: def.PythonVersion, architecture: string(apitypes.ImageDefinitionArchitectureAmd64)}
	if def.Micromamba != nil {
		s.micromamba = *def.Micromamba
	}
	if def.Architecture != nil {
		s.architecture = string(*def.Architecture)
	}
	if def.BaseImage != nil {
		s.base = strings.TrimSpace(*def.BaseImage)
		if err := oneLine("base_image", s.base); err != nil {
			return spec{}, err
		}
	}
	if def.Dockerfile != nil && strings.TrimSpace(*def.Dockerfile) != "" {
		if s.base != "" {
			return spec{}, apitypes.Invalid("dockerfile builds cannot also set a base image")
		}
		s.dockerfile = strings.TrimRight(*def.Dockerfile, "\n") + "\n"
		if s.from = dockerfileBase(s.dockerfile); s.from == "" {
			return spec{}, apitypes.Invalid("the Dockerfile has no FROM instruction")
		}
	}
	if def.PythonPackages != nil {
		for _, p := range *def.PythonPackages {
			if err := oneLine("python_packages", p); err != nil {
				return spec{}, err
			}
		}
		s.packages = cleanPackages(*def.PythonPackages)
	}
	if def.Steps != nil {
		for n, step := range *def.Steps {
			clean, err := cleanStep(step)
			if err != nil {
				return spec{}, apitypes.Invalid("step %d: %v", n, err)
			}
			if clean != nil {
				s.steps = append(s.steps, *clean)
			}
		}
	}
	if !s.micromamba && slices.ContainsFunc(s.steps, func(step apitypes.ImageStep) bool {
		return step.Kind == apitypes.Micromamba || step.Kind == apitypes.MicromambaEnvironment
	}) {
		return spec{}, apitypes.Invalid("micromamba steps need micromamba enabled")
	}
	if def.Commands != nil {
		for _, command := range *def.Commands {
			if strings.ContainsRune(command, 0) {
				return spec{}, apitypes.Invalid("commands must not contain NUL")
			}
			if c := strings.TrimSpace(command); c != "" {
				s.commands = append(s.commands, c)
			}
		}
	}
	if def.Env != nil {
		for key := range *def.Env {
			if !envNamePattern.MatchString(key) {
				return spec{}, apitypes.Invalid("environment variable name %q is invalid", key)
			}
		}
		s.env = *def.Env
	}
	if def.Secrets != nil {
		for _, name := range *def.Secrets {
			if !envNamePattern.MatchString(name) {
				return spec{}, apitypes.Invalid("secret name %q is invalid", name)
			}
		}
		s.secrets = slices.Compact(slices.Sorted(slices.Values(*def.Secrets)))
	}
	if def.Gpu != nil && *def.Gpu != "" {
		if gpu := apitypes.GpuType(*def.Gpu); !gpu.Valid() || gpu == apitypes.Any {
			return spec{}, apitypes.Invalid("gpu %q is not a GPU model; name one such as L4 or L40S", *def.Gpu)
		}
		s.gpu = *def.Gpu
	}
	if def.Context != nil {
		digest, err := hostproto.ParseSHA256(def.Context.Sha256)
		if err != nil {
			return spec{}, apitypes.Invalid("context.sha256 is not a lowercase hex digest")
		}
		s.context = digest[:]
	}
	if s.python == nil {
		switch {
		case s.micromamba:
			return spec{}, apitypes.Invalid("micromamba needs python_version")
		case s.stepsUseUV():
			return spec{}, apitypes.Invalid("Python packages and projects need python_version")
		case s.base == "" && s.dockerfile == "":
			s.base = platformimages.BuildBase
		}
	}
	return s, nil
}

func oneLine(field, value string) error {
	if strings.ContainsAny(value, "\r\n\x00") {
		return apitypes.Invalid("%s must not contain line breaks", field)
	}
	return nil
}

func cleanPackages(values []string) []string {
	var out []string
	for _, raw := range values {
		line := stripComment(strings.TrimSpace(raw))
		switch {
		case line == "":
		case strings.HasPrefix(line, "-"):
			out = append(out, line)
		default:
			out = append(out, strings.Join(strings.Fields(line), ""))
		}
	}
	return out
}

func stripComment(value string) string {
	for n, c := range value {
		if c == '#' && (n == 0 || value[n-1] == ' ' || value[n-1] == '\t') {
			return strings.TrimSpace(value[:n])
		}
	}
	return value
}

func projectKind(kind apitypes.ImageStepKind) bool {
	switch kind {
	case apitypes.UvProject, apitypes.PoetryProject, apitypes.Pyproject, apitypes.MicromambaEnvironment:
		return true
	case apitypes.Shell, apitypes.Docker, apitypes.Pip, apitypes.Micromamba:
	}
	return false
}

func cleanStep(step apitypes.ImageStep) (*apitypes.ImageStep, error) {
	var args, groups []string
	if step.Args != nil {
		args = *step.Args
	}
	if step.Groups != nil {
		groups = *step.Groups
	}
	for _, value := range append(slices.Clone(args), groups...) {
		if err := oneLine("step arguments", value); err != nil {
			return nil, err
		}
	}
	out := apitypes.ImageStep{Kind: step.Kind}
	switch step.Kind {
	case apitypes.Docker:
		return &out, nil
	case apitypes.Shell:
		if step.Command == nil || strings.TrimSpace(*step.Command) == "" {
			return nil, nil // An empty command is no step.
		}
		command := strings.TrimSpace(*step.Command)
		out.Command = &command
	case apitypes.Pip:
		args = cleanPackages(args)
	case apitypes.Micromamba:
		var kept []string
		for _, a := range args {
			if a = strings.TrimSpace(a); a != "" {
				kept = append(kept, a)
			}
		}
		args = kept
	case apitypes.UvProject, apitypes.PoetryProject, apitypes.Pyproject, apitypes.MicromambaEnvironment:
		if len(args) == 0 || args[0] == "" {
			return nil, fmt.Errorf("%s needs a project path", step.Kind)
		}
		if step.Kind == apitypes.MicromambaEnvironment && len(args) != 2 {
			return nil, fmt.Errorf("micromamba_environment needs the environment file and the Python version")
		}
	default:
		return nil, fmt.Errorf("unknown step kind %q", step.Kind)
	}
	if step.Kind != apitypes.Shell {
		if len(args) == 0 {
			return nil, nil // An install of nothing is no step.
		}
		out.Args = &args
	}
	if len(groups) > 0 {
		out.Groups = &groups
	}
	return &out, nil
}

func (s spec) project() bool {
	return slices.ContainsFunc(s.steps, func(step apitypes.ImageStep) bool { return projectKind(step.Kind) })
}

func (s spec) readsContext(step apitypes.ImageStep) bool {
	return projectKind(step.Kind) || step.Kind == apitypes.Shell && s.context != nil && s.dockerfile == ""
}

func (s spec) managed() bool { return s.base == "" && s.dockerfile == "" }

func (s spec) baseReference(managedBase string) string {
	switch {
	case s.dockerfile != "":
		return s.from
	case s.base != "":
		return s.base
	}
	return strings.ReplaceAll(managedBase, "{version}", minorVersion(*s.python))
}

func (s spec) render(managedBase string, pin func(string) (string, error)) (string, error) {
	var lines []string
	if s.dockerfile != "" {
		lines = strings.Split(strings.TrimRight(s.dockerfile, "\n"), "\n")
	} else {
		lines = []string{"FROM " + s.baseReference(managedBase)}
		if slices.ContainsFunc(s.ordered(), s.readsContext) {
			lines = append(lines, "WORKDIR "+workdir)
		}
	}
	user := len(lines)
	for _, key := range slices.Sorted(maps.Keys(s.env)) {
		lines = append(lines, "ENV "+key+"="+dockerValue(s.env[key]))
	}
	python, setup := s.pythonSetup()
	lines = append(lines, setup...)
	commands, err := s.installCommands(python)
	if err != nil {
		return "", err
	}
	for _, cmd := range commands {
		lines = append(lines, cmd...)
	}
	if s.project() {
		parts := strings.Split(*s.python, ".")
		tuple := strings.Join(parts, ", ")
		check := fmt.Sprintf("import sys; assert sys.version_info[:%d] == (%s), sys.version", len(parts), tuple)
		lines = append(lines, "RUN python -c "+hostproto.ShellQuote(check))
	}
	s.addRunFlags(lines[user:])
	return pinDockerfile(strings.Join(s.withSecretVersions(lines), "\n")+"\n", pin)
}

const secretVersionsArg = "LAZYCLOUD_BUILD_SECRET_VERSIONS" //nolint:gosec // A name, not a credential.

// withSecretVersions declares secretVersionsArg after every FROM. BuildKit
// keeps a secret's value out of a step's cache key, so without it a rotated
// secret would reuse the workspace's cached steps; a declared argument is
// part of the environment of every RUN after it, which makes the version
// part of their key. The digest names versions, not values.
func (s spec) withSecretVersions(lines []string) []string {
	if s.secretVersionsKey == "" {
		return lines
	}
	out := make([]string, 0, len(lines)+1)
	for _, line := range lines {
		out = append(out, line)
		if fields := strings.Fields(line); len(fields) > 0 && strings.EqualFold(fields[0], "FROM") {
			out = append(out, "ARG "+secretVersionsArg+"="+s.secretVersionsKey)
		}
	}
	return out
}

// gpuDevice names every GPU in the build container's CDI spec, which lists
// only the GPUs the container holds.
const gpuDevice = "nvidia.com/gpu=*"

func (s spec) addRunFlags(lines []string) {
	var flags []string
	for _, name := range s.secrets {
		flags = append(flags, "--mount=type=secret,id="+name+",env="+name+",required=true")
	}
	if s.gpu != "" {
		flags = append(flags, "--device="+gpuDevice)
	}
	if len(flags) == 0 {
		return
	}
	prefix := "RUN " + strings.Join(flags, " ") + " "
	for n, line := range lines {
		if strings.HasPrefix(line, "RUN ") {
			lines[n] = prefix + strings.TrimPrefix(line, "RUN ")
		}
	}
}

func (s spec) pythonSetup() (string, []string) {
	if s.python == nil {
		return "", nil
	}
	python, install := "python", ""
	switch {
	case s.micromamba:
	case s.managed():
		if *s.python != minorVersion(*s.python) {
			install = "RUN python -c " + versionCheck(*s.python) + " 2>/dev/null || (" + managedPythonInstall(*s.python) + ")"
		}
	case !s.baseProvidesPython():
		python, install = "/usr/local/bin/python"+minorVersion(*s.python), "RUN "+managedPythonInstall(*s.python)
	}
	var lines []string
	if s.micromamba {
		lines = append(lines,
			"COPY --from="+platformimages.Micromamba+" /bin/micromamba /usr/local/bin/",
			"ENV MAMBA_ROOT_PREFIX=/opt/micromamba",
			"ENV PATH=${MAMBA_ROOT_PREFIX}/bin:${PATH}",
		)
	}
	if install != "" || s.stepsUseUV() {
		lines = append(lines, "COPY --from="+platformimages.UV+" /uv /uvx /usr/local/bin/")
	}
	if s.micromamba && !slices.ContainsFunc(s.steps, func(step apitypes.ImageStep) bool { return step.Kind == apitypes.MicromambaEnvironment }) {
		lines = append(lines, "RUN micromamba create -y -n base -c conda-forge python="+*s.python+" pip && micromamba clean --all --yes")
	}
	if install != "" {
		lines = append(lines, install)
	}
	return python, lines
}

func (s spec) stepsUseUV() bool {
	return len(s.packages) > 0 || slices.ContainsFunc(s.steps, func(step apitypes.ImageStep) bool {
		return step.Kind == apitypes.Pip || projectKind(step.Kind) && step.Kind != apitypes.MicromambaEnvironment
	})
}

func (s spec) baseProvidesPython() bool {
	repository, tag, digest := splitReference(s.baseReference(""))
	if repository[strings.LastIndex(repository, "/")+1:] != "python" {
		return false
	}
	if digest != "" && tag == "" {
		return true
	}
	return tag == *s.python || strings.HasPrefix(tag, *s.python+"-") || strings.HasPrefix(tag, *s.python+".")
}

func versionCheck(version string) string {
	parts := strings.Split(version, ".")
	return hostproto.ShellQuote(fmt.Sprintf("import sys; raise SystemExit(0 if sys.version_info[:%d] == (%s) else 1)", len(parts), strings.Join(parts, ", ")))
}

// Python never checks unchecked-hash bytecode against its sources, so layer
// time rewrites leave it valid.
const compileStdlib = "import compileall, py_compile, sysconfig; " +
	"raise SystemExit(not compileall.compile_dir(sysconfig.get_path('stdlib'), force=True, quiet=1, " +
	"invalidation_mode=py_compile.PycInvalidationMode.UNCHECKED_HASH))"

// stdlibPath prints where the standard library is, which holds uv's
// externally managed marker.
const stdlibPath = "import sysconfig; print(sysconfig.get_path('stdlib'))"

func managedPythonInstall(version string) string {
	quoted := hostproto.ShellQuote(version)
	return strings.Join([]string{
		"set -eu",
		"export UV_PYTHON_INSTALL_DIR=" + managedPython + " UV_NO_CACHE=1",
		"/usr/local/bin/uv python install " + quoted + " --managed-python --no-bin",
		"python=$(/usr/local/bin/uv python find " + quoted + " --managed-python --no-project)",
		`"$python" -c ` + versionCheck(version),
		`"$python" -m pip --version >/dev/null 2>&1 || "$python" -m ensurepip`,
		`rm -f "$("$python" -c ` + hostproto.ShellQuote(stdlibPath) + `)/EXTERNALLY-MANAGED"`,
		"for link in python python3 python" + minorVersion(version) + `; do ln -sf "$python" /usr/local/bin/$link; done`,
		`ln -sf "$(dirname "$python")/pip" /usr/local/bin/pip`,
		`"$python" -c ` + hostproto.ShellQuote(compileStdlib),
	}, "; ")
}

// PythonBaseDockerfile is deploy/images/python/Dockerfile, the managed base:
// one image per PYTHON_VERSION of uv's managed build of that release on
// Debian.
func PythonBaseDockerfile() string {
	return `# The platform's Python base, one image per PYTHON_VERSION: uv's managed
# build of that exact release (python-build-standalone) on Debian. Images
# without a base of their own build on it and containers without an image
# run it, so the server converts it at start (LAZYCLOUD_IMAGE_TEMPLATE).
# Build it with ` + "`docker buildx bake -f deploy/images/docker-bake.hcl python`" + `.
# Logs are removed and timestamps clamped, so equal inputs build the same
# digest from one release to the next.

FROM ` + pythonBaseOS + `
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && \
    rm -rf /var/lib/apt/lists/* /var/log/*
ARG PYTHON_VERSION
ENV UV_PYTHON_INSTALL_DIR=` + managedPython + `
# uv marks its Pythons externally managed; this one is the image's own, so
# pip installs into it as into a python image's. The standard library's
# bytecode uses unchecked hashes: imports never stat the sources, and
# clamped file times leave it valid.
RUN --mount=from=` + platformimages.UV + `,source=/uv,target=/usr/local/bin/uv \
    set -eu; \
    export UV_NO_CACHE=1; \
    uv python install "$PYTHON_VERSION" --managed-python --no-bin; \
    python=$(uv python find "$PYTHON_VERSION" --managed-python --no-project); \
    "$python" -c "import sys; raise SystemExit(sys.version.split()[0] != '$PYTHON_VERSION')"; \
    "$python" -m pip --version >/dev/null 2>&1 || "$python" -m ensurepip; \
    rm -f "$("$python" -c "` + stdlibPath + `")/EXTERNALLY-MANAGED"; \
    minor=${PYTHON_VERSION%.*}; \
    for link in python python3 "python$minor"; do ln -s "$python" "/usr/local/bin/$link"; done; \
    ln -s "$(dirname "$python")/pip" /usr/local/bin/pip; \
    "$python" -c "` + compileStdlib + `"
CMD ["python3"]
`
}

func (s spec) ordered() []apitypes.ImageStep {
	ordered := make([]apitypes.ImageStep, 0, len(s.steps)+len(s.commands)+1)
	if len(s.packages) > 0 {
		packages := s.packages
		ordered = append(ordered, apitypes.ImageStep{Kind: apitypes.Pip, Args: &packages})
	}
	ordered = append(ordered, s.steps...)
	for _, c := range s.commands {
		command := c
		ordered = append(ordered, apitypes.ImageStep{Kind: apitypes.Shell, Command: &command})
	}
	return ordered
}

func (s spec) installCommands(python string) ([][]string, error) {
	var out [][]string
	var pendingKind apitypes.ImageStepKind
	var pending []string
	flush := func() {
		if len(pending) > 0 {
			out = append(out, []string{"RUN " + installCommand(pendingKind, pending, python)})
		}
		pendingKind, pending = "", nil
	}
	copied := false
	for _, step := range s.ordered() {
		if !copied && s.readsContext(step) {
			flush()
			out = append(out, []string{`COPY ["./", "./"]`})
			copied = true
		}
		switch step.Kind {
		case apitypes.Pip, apitypes.Micromamba:
			args := *step.Args
			isolated := slices.ContainsFunc(args, func(a string) bool {
				return slices.ContainsFunc(pipBoundaryFlags(), func(flag string) bool { return strings.Contains(a, flag) })
			})
			if pendingKind != step.Kind || isolated {
				flush()
				pendingKind = step.Kind
			}
			pending = append(pending, args...)
			if isolated {
				flush()
			}
		case apitypes.Shell, apitypes.Docker:
			flush()
			commands := dockerInstall()
			if step.Kind == apitypes.Shell {
				commands = []string{*step.Command}
			}
			for _, command := range commands {
				run, err := runShell(command)
				if err != nil {
					return nil, err
				}
				out = append(out, []string{run})
			}
		case apitypes.UvProject, apitypes.PoetryProject, apitypes.Pyproject, apitypes.MicromambaEnvironment:
			flush()
			out = append(out, projectInstall(step, python))
			python = "python"
		}
	}
	flush()
	return out, nil
}

// uv's cache would stay in the layer, and from a cache mount uv copies each
// file instead of linking it.
func installCommand(kind apitypes.ImageStepKind, args []string, python string) string {
	var tokens []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			for _, f := range strings.Fields(a) {
				tokens = append(tokens, hostproto.ShellQuote(f))
			}
			continue
		}
		tokens = append(tokens, hostproto.ShellQuote(a))
	}
	if kind == apitypes.Micromamba {
		return "micromamba install -y -n base " + strings.Join(tokens, " ")
	}
	if python == "python" {
		// uv pip takes an interpreter's bare name only for a virtual
		// environment; a path names any environment.
		python = `"$(command -v python)"`
	}
	return "UV_NO_CACHE=1 uv pip install --python " + python + " --break-system-packages --compile-bytecode " + strings.Join(tokens, " ")
}

func projectInstall(step apitypes.ImageStep, python string) []string {
	args := *step.Args
	path, extras := args[0], args[1:]
	var groups []string
	if step.Groups != nil {
		groups = *step.Groups
	}
	if step.Kind == apitypes.MicromambaEnvironment {
		return []string{
			"RUN " + shellJoin("micromamba", "create", "-y", "-n", "base", "--file", path, "python="+extras[0], "pip") + " && micromamba clean --all --yes",
		}
	}
	var command string
	switch step.Kind {
	case apitypes.UvProject, apitypes.Pyproject:
		parts := []string{"uv", "sync", "--no-default-groups", "--no-install-project", "--no-editable", "--no-python-downloads", "--compile-bytecode", "--python", python, "--project", path}
		if step.Kind == apitypes.UvProject {
			parts = append(parts, "--locked")
		} else {
			parts = append(parts, "--no-config", "--no-sources", "--upgrade")
		}
		for _, e := range extras {
			parts = append(parts, "--extra", e)
		}
		for _, g := range groups {
			parts = append(parts, "--group", g)
		}
		command = shellJoin(parts...)
	case apitypes.PoetryProject:
		poetry := poetryEnvironment + "/bin/poetry"
		sync := []string{poetry, "--directory", path, "sync", "--no-root", "--no-interaction", "--only", strings.Join(append([]string{"main"}, groups...), ",")}
		for _, e := range extras {
			sync = append(sync, "--extras", e)
		}
		env := "VIRTUAL_ENV=" + projectEnvironment + " POETRY_VIRTUALENVS_CREATE=false "
		command = strings.Join([]string{
			shellJoin("uv", "venv", "--python", python, "--no-python-downloads", poetryEnvironment),
			shellJoin("uv", "pip", "install", "--python", poetryEnvironment+"/bin/python", "poetry=="+poetryVersion),
			shellJoin("uv", "venv", "--python", python, "--no-python-downloads", projectEnvironment),
			env + shellJoin(poetry, "--directory", path, "check", "--lock"),
			env + shellJoin(sync...),
		}, " && ")
	case apitypes.Shell, apitypes.Docker, apitypes.Pip, apitypes.Micromamba, apitypes.MicromambaEnvironment:
	}
	return []string{
		"ENV UV_PROJECT_ENVIRONMENT=" + projectEnvironment,
		"RUN export UV_NO_CACHE=1 && " + command,
		"ENV VIRTUAL_ENV=${UV_PROJECT_ENVIRONMENT}",
		"ENV PATH=${VIRTUAL_ENV}/bin:${PATH}",
	}
}

const npmCache = "--mount=type=cache,id=lazycloud-npm,target=/root/.npm"

func runShell(command string) (string, error) {
	sum := sha256.Sum256([]byte(command))
	delimiter := "LAZYCLOUD_" + hex.EncodeToString(sum[:8])
	if slices.Contains(strings.Split(command, "\n"), delimiter) {
		return "", apitypes.Invalid("a command contains the line %s", delimiter)
	}
	return "RUN " + npmCache + " <<'" + delimiter + "'\n" + command + "\n" + delimiter, nil
}

func toolImage(ref string) bool { return ref == platformimages.UV || ref == platformimages.Micromamba }

var directive = regexp.MustCompile(`^#\s*[A-Za-z][A-Za-z0-9]*\s*=`)

// A "# syntax=" parser directive makes BuildKit run the image it names as the
// frontend.
func pinDockerfile(dockerfile string, pin func(string) (string, error)) (string, error) {
	data := []byte(dockerfile)
	if _, _, _, found := parser.DetectSyntax(data); found {
		return "", apitypes.Invalid("Dockerfile parser directives such as # syntax= are not supported")
	}
	for _, line := range strings.Split(dockerfile, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if directive.MatchString(line) {
			return "", apitypes.Invalid("Dockerfile parser directives such as %q are not supported", line)
		}
		if !strings.HasPrefix(line, "#") {
			break
		}
	}
	result, err := parser.Parse(bytes.NewReader(data))
	if err != nil {
		return "", apitypes.Invalid("the Dockerfile does not parse: %v", err)
	}
	lines := strings.Split(dockerfile, "\n")
	stages := map[string]bool{}
	count := 0
	checkFrom := func(from, what string) error {
		if from == "" || stages[strings.ToLower(from)] || toolImage(from) {
			return nil
		}
		if n, err := strconv.Atoi(from); err == nil && n >= 0 && n < count {
			return nil
		}
		return apitypes.Invalid("%s names %q; name an image in FROM ... AS <stage> and use the stage", what, from)
	}
	for _, node := range result.AST.Children {
		instruction, err := instructions.ParseInstruction(node)
		if err != nil {
			return "", apitypes.Invalid("the Dockerfile does not parse: %v", err)
		}
		switch c := instruction.(type) {
		case *instructions.Stage:
			base := c.BaseName
			if strings.Contains(base, "$") {
				return "", apitypes.Invalid("FROM %s uses a variable; name the image directly", base)
			}
			if !stages[strings.ToLower(base)] && !strings.EqualFold(base, "scratch") {
				pinned, err := pin(base)
				if err != nil {
					return "", err
				}
				from := append([]string{"FROM"}, node.Flags...)
				from = append(from, pinned)
				if c.Name != "" {
					from = append(from, "AS", c.Name)
				}
				lines[node.StartLine-1] = strings.Join(from, " ")
				for n := node.StartLine; n < node.EndLine; n++ {
					lines[n] = ""
				}
			}
			if c.Name != "" {
				stages[strings.ToLower(c.Name)] = true
			}
			count++
		case *instructions.CopyCommand:
			if err := checkFrom(c.From, "COPY --from"); err != nil {
				return "", err
			}
		case *instructions.RunCommand:
			for _, mount := range instructions.GetMounts(c) {
				if err := checkFrom(mount.From, "RUN --mount from="); err != nil {
					return "", err
				}
			}
		}
	}
	return strings.Join(lines, "\n"), nil
}

func dockerfileBase(dockerfile string) string {
	result, err := parser.Parse(strings.NewReader(dockerfile))
	if err != nil {
		return ""
	}
	for _, node := range result.AST.Children {
		if strings.EqualFold(node.Value, "from") && node.Next != nil {
			return node.Next.Value
		}
	}
	return ""
}

func splitReference(ref string) (repository, tag, digest string) {
	repository, digest, _ = strings.Cut(ref, "@")
	if slash := strings.LastIndex(repository, "/"); strings.LastIndex(repository, ":") > slash {
		colon := strings.LastIndex(repository, ":")
		repository, tag = repository[:colon], repository[colon+1:]
	}
	return repository, tag, digest
}

type buildInputs struct {
	Workspace     string            `json:"workspace,omitempty"`
	Secrets       map[string]string `json:"secrets,omitempty"`
	GPU           string            `json:"gpu,omitempty"`
	WithoutPython bool              `json:"without_python,omitempty"`
}

func (s spec) inputs(workspace identity.WorkspaceID, secretVersions map[string]string) buildInputs {
	inputs := buildInputs{Secrets: secretVersions, GPU: s.gpu, WithoutPython: s.python == nil}
	if len(s.secrets) > 0 {
		inputs.Workspace = uuid.UUID(workspace).String()
	}
	return inputs
}

func imageDigest(dockerfile, architecture string, context []byte, inputs buildInputs) []byte {
	encoded, _ := json.Marshal(struct { // Strings, bytes and string maps always encode.
		Version      int    `json:"version"`
		Architecture string `json:"architecture"`
		Dockerfile   string `json:"dockerfile"`
		Context      []byte `json:"context"`
		buildInputs
	}{identityFormat, architecture, dockerfile, context, inputs})
	sum := sha256.Sum256(encoded)
	return sum[:]
}

func dockerValue(value string) string {
	if plainEnvValue.MatchString(value) {
		return value
	}
	quoted, _ := json.Marshal(value) // A string always encodes.
	return string(quoted)
}

func shellJoin(parts ...string) string {
	quoted := make([]string, len(parts))
	for n, p := range parts {
		quoted[n] = hostproto.ShellQuote(p)
	}
	return strings.Join(quoted, " ")
}
