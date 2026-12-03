package images

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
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
		if strings.HasPrefix(line, "COPY --from="+uvImage+" ") {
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
			def:  apitypes.ImageDefinition{PythonVersion: "3.12", PythonPackages: &[]string{"numpy"}},
			from: "FROM registry.example.com/lazycloud/release/python:3.12-1.0.0", python: pathPython,
		},
		"managed base, patch release": {
			def:  apitypes.ImageDefinition{PythonVersion: "3.12.4", PythonPackages: &[]string{"numpy"}},
			from: "FROM registry.example.com/lazycloud/release/python:3.12-1.0.0", python: pathPython, install: "3.12.4",
		},
		"user base with Python": {
			def:  apitypes.ImageDefinition{PythonVersion: "3.11", BaseImage: new("docker.io/library/python:3.11-slim"), PythonPackages: &[]string{"numpy"}},
			from: "FROM docker.io/library/python:3.11-slim", python: pathPython,
		},
		"user base with another Python": {
			def:  apitypes.ImageDefinition{PythonVersion: "3.12", BaseImage: new("docker.io/library/python:3.11-slim"), PythonPackages: &[]string{"numpy"}},
			from: "FROM docker.io/library/python:3.11-slim", python: "/usr/local/bin/python3.12", install: "3.12",
		},
		"user base without Python": {
			def:  apitypes.ImageDefinition{PythonVersion: "3.13", BaseImage: new("docker.io/library/ubuntu:24.04"), PythonPackages: &[]string{"numpy"}},
			from: "FROM docker.io/library/ubuntu:24.04", python: "/usr/local/bin/python3.13", install: "3.13",
		},
		"Dockerfile without Python": {
			def:  apitypes.ImageDefinition{PythonVersion: "3.10", Dockerfile: new("FROM docker.io/library/debian:trixie-slim\nRUN true\n"), PythonPackages: &[]string{"numpy"}},
			from: "FROM docker.io/library/debian:trixie-slim", python: "/usr/local/bin/python3.10", install: "3.10",
		},
		"Dockerfile with Python": {
			def:  apitypes.ImageDefinition{PythonVersion: "3.14", Dockerfile: new("FROM docker.io/library/python:3.14-slim\n"), PythonPackages: &[]string{"numpy"}},
			from: "FROM docker.io/library/python:3.14-slim", python: pathPython,
		},
		"micromamba": {
			def: apitypes.ImageDefinition{
				PythonVersion: "3.12", Micromamba: new(true), PythonPackages: &[]string{"numpy"},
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
			for _, version := range []string{"3.10", "3.11", "3.12", "3.12.4", "3.13", "3.14"} {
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
