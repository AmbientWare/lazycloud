package images

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
)

const (
	testManagedBase = "registry.example.com/lazycloud/release/python:{version}-1.0.0"
	pathPython      = `"$(command -v python)"`
)

func renderLines(t *testing.T, def apitypes.ImageDefinition) []string {
	t.Helper()
	s, err := validate(def)
	if err != nil {
		t.Fatal(err)
	}
	dockerfile, err := s.render(testManagedBase, func(ref string) (string, error) { return ref, nil })
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(dockerfile, "\n"), "\n")
}

func installs(t *testing.T, lines []string) []string {
	t.Helper()
	var pythons []string
	copied := false
	for _, line := range lines {
		if strings.HasPrefix(line, "COPY --from="+platformimages.UV+" ") {
			copied = true
		}
		if strings.Contains(line, "pip install") && !strings.Contains(line, "uv pip install") {
			t.Errorf("a pip install without uv: %s", line)
		}
		if (strings.Contains(line, "uv pip install") || strings.Contains(line, "uv python install")) && !copied {
			t.Errorf("uv runs before it is copied in: %s", line)
		}
		_, after, ok := strings.Cut(line, "uv pip install --python ")
		if !ok || strings.Contains(line, "poetry==") {
			continue
		}
		python, _, _ := strings.Cut(after, " --")
		pythons = append(pythons, python)
	}
	return pythons
}

func installsPython(lines []string, version string) bool {
	for _, line := range lines {
		if strings.Contains(line, "uv python install "+version+" ") {
			return true
		}
	}
	return false
}

func TestEveryBaseInstallsPackagesWithUV(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		def     apitypes.ImageDefinition
		from    string
		python  string
		install string
	}{
		"managed base": {
			def:  apitypes.ImageDefinition{PythonVersion: new("3.12"), PythonPackages: &[]string{"numpy"}},
			from: "FROM registry.example.com/lazycloud/release/python:3.12-1.0.0", python: pathPython,
		},
		"managed base, patch release": {
			def:  apitypes.ImageDefinition{PythonVersion: new("3.12.4"), PythonPackages: &[]string{"numpy"}},
			from: "FROM registry.example.com/lazycloud/release/python:3.12-1.0.0", python: pathPython, install: "3.12.4",
		},
		"user base with Python": {
			def:  apitypes.ImageDefinition{PythonVersion: new("3.11"), BaseImage: new("docker.io/library/python:3.11-slim"), PythonPackages: &[]string{"numpy"}},
			from: "FROM docker.io/library/python:3.11-slim", python: pathPython,
		},
		"user base with another Python": {
			def:  apitypes.ImageDefinition{PythonVersion: new("3.12"), BaseImage: new("docker.io/library/python:3.11-slim"), PythonPackages: &[]string{"numpy"}},
			from: "FROM docker.io/library/python:3.11-slim", python: "/usr/local/bin/python3.12", install: "3.12",
		},
		"Dockerfile without Python": {
			def:  apitypes.ImageDefinition{PythonVersion: new("3.11"), Dockerfile: new("FROM docker.io/library/debian:trixie-slim\nRUN true\n"), PythonPackages: &[]string{"numpy"}},
			from: "FROM docker.io/library/debian:trixie-slim", python: "/usr/local/bin/python3.11", install: "3.11",
		},
		"micromamba": {
			def: apitypes.ImageDefinition{
				PythonVersion: new("3.12"), Micromamba: new(true), PythonPackages: &[]string{"numpy"},
				Steps: &[]apitypes.ImageStep{{Kind: apitypes.Micromamba, Args: &[]string{"ffmpeg"}}},
			},
			from: "FROM registry.example.com/lazycloud/release/python:3.12-1.0.0", python: pathPython,
		},
	} {
		t.Run(name, func(t *testing.T) {
			lines := renderLines(t, tc.def)
			if lines[0] != tc.from {
				t.Errorf("starts %q, want %q", lines[0], tc.from)
			}
			if pythons := installs(t, lines); len(pythons) != 1 || pythons[0] != tc.python {
				t.Errorf("installs into %q, want %q:\n%s", pythons, tc.python, strings.Join(lines, "\n"))
			}
			for _, version := range []string{"3.11", "3.12", "3.12.4", "3.13", "3.14"} {
				if got := installsPython(lines, version); got != (version == tc.install) {
					t.Errorf("installs Python %s: %v, want it only for %q", version, got, tc.install)
				}
			}
		})
	}
}

func TestImageIdentityStaysAcrossReleases(t *testing.T) {
	t.Parallel()
	got := hex.EncodeToString(imageDigest("FROM scratch\n", "amd64", []byte{1}, buildInputs{Workspace: "w", Secrets: map[string]string{"A": "1"}, GPU: "L4"}))
	if want := "3e81eb3e00e0a6e45ae286b05979ae5f6eba9646cc91de78d79bbd22849c2d13"; got != want {
		t.Errorf("an unchanged definition's identity is %s, was %s; every image would build again", got, want)
	}
}

func TestAnImageWithoutPythonGetsNone(t *testing.T) {
	t.Parallel()
	base := "docker.io/library/python:3.12-slim"
	def := apitypes.ImageDefinition{BaseImage: &base, Commands: &[]string{"true"}}
	if lines := renderLines(t, def); len(installs(t, lines)) != 0 || strings.Contains(strings.Join(lines, "\n"), "/uv ") {
		t.Errorf("Python is set up:\n%s", strings.Join(lines, "\n"))
	}
	lines := renderLines(t, apitypes.ImageDefinition{Commands: &[]string{"true"}})
	if len(installs(t, lines)) != 0 || !strings.HasPrefix(lines[0], "FROM docker.io/") || !strings.Contains(lines[0], "@sha256:") {
		t.Errorf("an image that names no base renders %q, want its command on a pinned public base", lines)
	}
	digest := func(python *string) []byte {
		s, err := validate(apitypes.ImageDefinition{BaseImage: &base, PythonVersion: python})
		if err != nil {
			t.Fatal(err)
		}
		return imageDigest("FROM "+base+"\n", s.architecture, s.context, s.inputs(identity.WorkspaceID{}, nil))
	}
	if bytes.Equal(digest(nil), digest(new("3.12"))) {
		t.Error("one base with and without Python is one image")
	}
	for name, def := range map[string]apitypes.ImageDefinition{
		"Python packages": {BaseImage: &base, PythonPackages: &[]string{"numpy"}},
		"micromamba":      {BaseImage: &base, Micromamba: new(true)},
	} {
		if _, err := validate(def); apitypes.CodeOf(err) != apitypes.InvalidRequest {
			t.Errorf("%s without python_version: %v, want an invalid request", name, err)
		}
	}
}

func TestIncludedFilesAreBesideTheCommandsThatReadThem(t *testing.T) {
	t.Parallel()
	files := &apitypes.SourceRef{Sha256: strings.Repeat("a", 64)}
	def := apitypes.ImageDefinition{PythonVersion: new("3.12"), PythonPackages: &[]string{"numpy"}, Commands: &[]string{"ls assets"}, Context: files}
	dockerfile := strings.Join(renderLines(t, def), "\n")
	folder, install := strings.Index(dockerfile, "WORKDIR "+workdir), strings.Index(dockerfile, "uv pip install")
	copied, command := strings.Index(dockerfile, `COPY ["./", "./"]`), strings.Index(dockerfile, "ls assets")
	if folder < 0 || folder > copied || copied < install || command < copied {
		t.Errorf("the files are not copied after the packages and before the commands:\n%s", dockerfile)
	}
	def = apitypes.ImageDefinition{Dockerfile: new("FROM scratch\nCOPY assets /assets\n"), Commands: &[]string{"ls /assets"}, Context: files}
	if dockerfile := strings.Join(renderLines(t, def), "\n"); strings.Contains(dockerfile, `COPY ["./"`) {
		t.Errorf("files a Dockerfile did not copy are in its image:\n%s", dockerfile)
	}
}
