//go:build unix

package lazycloud_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func describeProgram(t *testing.T, name string) (manifest, stderr string, err error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "manifest.json")
	program := exec.CommandContext(t.Context(), os.Args[0])
	program.Env = append(os.Environ(), programEnv+"="+name, "LAZYCLOUD_DESCRIBE="+path)
	var written strings.Builder
	program.Stderr = &written
	if err := program.Run(); err != nil {
		return "", written.String(), err
	}
	return path, written.String(), nil
}

func TestAManifestWithCredentialsIsReadOnlyByItsOwner(t *testing.T) {
	t.Parallel()
	path, stderr, err := describeProgram(t, "demo")
	if err != nil {
		t.Fatalf("%v: %s", err, stderr)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != 0o600 {
		t.Errorf("the manifest has mode %v", info.Mode())
	}
}

func TestADefaultStandsForAnArgumentLeftOutAndNotForAZeroInAResult(t *testing.T) {
	t.Parallel()
	path, stderr, err := describeProgram(t, "demo")
	if err != nil {
		t.Fatalf("%v: %s", err, stderr)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	type described struct {
		Name    string `json:"name"`
		Default any    `json:"default"`
	}
	var manifest struct {
		Apps []struct {
			Workloads []struct {
				Spec struct {
					Name     string `json:"name"`
					Contract struct {
						Parameters []described `json:"parameters"`
						Result     struct {
							Properties map[string]described `json:"properties"`
						} `json:"return_schema"`
					} `json:"client_contract"`
				} `json:"spec"`
			} `json:"workloads"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(content, &manifest); err != nil {
		t.Fatal(err)
	}
	for _, workload := range manifest.Apps[0].Workloads {
		if workload.Spec.Name != "every_type" {
			continue
		}
		contract := workload.Spec.Contract
		given := slices.IndexFunc(contract.Parameters, func(p described) bool { return p.Name == "width" })
		if got, zero := contract.Parameters[given].Default, contract.Result.Properties["width"].Default; got != 1024.0 || zero != 0.0 {
			t.Errorf("an argument left out is %v and a result's is %v", got, zero)
		}
		return
	}
	t.Error("every_type is not described")
}

func TestDescribeReportsEveryDefinitionErrorAtOnce(t *testing.T) {
	t.Parallel()
	_, stderr, err := describeProgram(t, "broken")
	if err == nil {
		t.Fatal("a program with definition errors was described")
	}
	for _, workload := range []string{"takes_bytes", "takes_text", "bad_default", "two_images", "points", "hides", "never_runs", "box", "sends_files"} {
		if !regexp.MustCompile(`program_test\.go:\d+: app demo, \w+ "` + workload + `"`).MatchString(stderr) {
			t.Errorf("no problem names %s and its place", workload)
		}
	}
	if t.Failed() {
		t.Log(stderr)
	}
}

func TestMainRunsTheProgramOutsideAContainerOrChecksItsDefinitions(t *testing.T) {
	t.Parallel()
	directory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"local":  "ran as " + filepath.Join(directory, "program_test.go") + "\n",
		"broken": `"takes_bytes"`,
	} {
		program := exec.CommandContext(t.Context(), os.Args[0])
		program.Env = append(os.Environ(), programEnv+"="+name)
		if output, err := program.CombinedOutput(); err == nil || !strings.Contains(string(output), want) {
			t.Errorf("%s: %v, %s", name, err, output)
		}
	}
}
