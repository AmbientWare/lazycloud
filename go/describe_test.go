package lazycloud_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// describeProgram runs a program the way the CLI does.
func describeProgram(t *testing.T, name string) (manifest, stderr string, err error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "manifest.json")
	program := exec.CommandContext(t.Context(), os.Args[0])
	program.Env = append(os.Environ(), programEnv+"="+name, "LAZYCLOUD_DESCRIBE="+path, "REGISTRY_PASSWORD=hunter2")
	var written strings.Builder
	program.Stderr = &written
	if err := program.Run(); err != nil {
		return "", written.String(), err
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != 0o600 {
		t.Errorf("the manifest can hold credentials and has mode %v", info.Mode())
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content), written.String(), nil
}

// workloadsOf reads the manifest's workloads by name.
func workloadsOf(t *testing.T, program string) map[string]map[string]any {
	t.Helper()
	content, stderr, err := describeProgram(t, program)
	if err != nil {
		t.Fatalf("%v: %s", err, stderr)
	}
	var described struct {
		Apps []struct {
			Workloads []map[string]any `json:"workloads"`
		} `json:"apps"`
	}
	if err := json.Unmarshal([]byte(content), &described); err != nil {
		t.Fatal(err)
	}
	workloads := map[string]map[string]any{}
	for _, workload := range described.Apps[0].Workloads {
		workloads[workload["spec"].(map[string]any)["name"].(string)] = workload
	}
	return workloads
}

const noneContract = `"client_contract":{"parameters":[],"return_schema":{"type":"null"}}`

// The specs are what the Python SDK sends for the same options.
func TestOptionsReachTheSpecThePythonSDKSends(t *testing.T) {
	t.Parallel()
	directory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	const plainImage = `"image":{"definition":{},"follows_machine":true}`
	workloads := workloadsOf(t, "options")
	for name, want := range map[string]string{
		"fn": `{` + plainImage + `,"spec":{"kind":"function","name":"fn","runtime":"go","handler":"demo.function.fn",
			"resources":{"cpu_millis":125,"memory_mib":128},"timeout_seconds":3600,"concurrency":1,
			"retry_policy":{"max_attempts":4,"delay_seconds":0,"backoff":"fixed"},` + noneContract + `}}`,
		"en": `{` + plainImage + `,"spec":{"kind":"endpoint","name":"en","runtime":"go","handler":"demo.endpoint.en",
			"resources":{"cpu_millis":125,"memory_mib":128},"timeout_seconds":180,"concurrency":1,"keep_warm_seconds":180,
			"max_pending_tasks":100,"retry_policy":{"max_attempts":1,"delay_seconds":0,"backoff":"fixed"},
			"http":{"kind":"endpoint","route":"/","methods":["GET","POST"],"workers":1},` + noneContract + `}}`,
		"web": `{` + plainImage + `,"spec":{"kind":"web","name":"web","runtime":"go","handler":"demo.web.web",
			"resources":{"cpu_millis":125,"memory_mib":128},"timeout_seconds":180,"concurrency":1,"keep_warm_seconds":180,
			"max_pending_tasks":100,"http":{"kind":"web","workers":1}}}`,
		"rt": `{` + plainImage + `,"spec":{"kind":"web","name":"rt","runtime":"go","handler":"demo.web.rt",
			"resources":{"cpu_millis":125,"memory_mib":128},"timeout_seconds":180,"concurrency":1,"keep_warm_seconds":180,
			"max_pending_tasks":100,"http":{"kind":"realtime","workers":1}}}`,
		"pod": `{` + plainImage + `,"spec":{"kind":"pod","name":"pod","resources":{"cpu_millis":1000,"memory_mib":128},
			"keep_warm_seconds":600,"authorized":false,"pod":{"kind":"pod","ports":{"http":80}}}}`,
		"box": `{"image":{"definition":{},"follows_machine":true,"agent_harnesses":["codex"]},"spec":{"kind":"pod","name":"box",
			"resources":{"cpu_millis":1000,"memory_mib":1024},"keep_warm_seconds":1800,"placement":{"preemptible":false},
			"authorized":false,"pod":{"kind":"devbox"},"disks":[{"name":"box","size_bytes":21474836480,"mount_path":"/"}]}}`,
		"sb": `{` + plainImage + `,"sync_source":false,"spec":{"kind":"sandbox","name":"sb",
			"resources":{"cpu_millis":125,"memory_mib":128},"keep_warm_seconds":600,"authorized":false,
			"pod":{"kind":"sandbox","command":["tail","-f","/dev/null"],"ports":{"80":80}}}}`,
		"fn2": `{"image":{"image_id":"img_1"},"databases":[
				{"request":{"name":"main","size":"small","engine":"postgres","mode":"durable","volume_gib":20,"high_availability":true},
					"credentials":[{"name":"app","access":"read_write"}]},
				{"request":{"name":"cache","size":"small","engine":"valkey","mode":"cache"},
					"credentials":[{"name":"reader","access":"read_only"}]}],
			"spec":{"kind":"function","name":"fn2","runtime":"go","handler":"demo.function.fn2",
			"resources":{"cpu_millis":500,"cpu_limit_millis":2000,"memory_mib":512,"memory_limit_mib":1024,"disk_mib":20480,
				"gpu":["T4","any"],"gpu_count":2},
			"timeout_seconds":60,"concurrency":4,"in_process":true,"keep_warm_seconds":0,"max_pending_tasks":5,"cron":"@hourly",
			"retry_policy":{"max_attempts":2,"delay_seconds":1.5,"backoff":"exponential","max_delay_seconds":9,"retry_on":["timeout"]},
			"autoscaler":{"min_containers":1,"max_containers":3,"tasks_per_container":1},
			"environment":{"A":"1"},"metadata":{"team":"x"},"docker_enabled":true,"authorized":false,"callback_url":"https://x.test/cb",
			"secrets":["S","LAZYCLOUD_DB_MAIN_URL","LAZYCLOUD_DB_MAIN_PASSWORD","LAZYCLOUD_DB_MAIN_RO_URL",
				"LAZYCLOUD_DB_MAIN__APP_URL","LAZYCLOUD_DB_MAIN__APP_RO_URL","LAZYCLOUD_DB_CACHE__READER_URL"],
			"lifecycle_hooks":{"on_start":["demo.function.fn2.on_start.0"],"on_running":["demo.function.fn2.on_running.0"],
				"on_success":["demo.function.fn2.on_success.0"],"on_error":["demo.function.fn2.on_error.0"],
				"on_retry":["demo.function.fn2.on_retry.0"],"on_failure":["demo.function.fn2.on_failure.0"],
				"on_finish":["demo.function.fn2.on_finish.0"]},
			"placement":{"region":"us-east","availability_zone":"use1-az1","preemptible":false},
			"volumes":[{"name":"data","mount_path":"/volumes/data","read_only":false},
				{"name":"bkt","mount_path":"/b","read_only":true,"cloud_bucket":{"bucket":"bkt","prefix":"p/",
					"force_path_style":false,"access_key_secret":"AK","secret_key_secret":"SK"}}],` + noneContract + `}}`,
		"en2": `{"image":{"definition":{"base_image":"debian:trixie","base_image_credentials":{"REGISTRY_USERNAME":"me","REGISTRY_PASSWORD":"hunter2"},
				"steps":[{"kind":"shell","command":"true"}],"env":{"B":"2"},"secrets":["T"],"gpu":"T4","architecture":"arm64"},
				"context":{"directory":"` + directory + `","include":["doc.go","*"]}},
			"spec":{"kind":"endpoint","name":"en2","runtime":"go","handler":"demo.endpoint.en2",
			"resources":{"cpu_millis":125,"memory_mib":128},"timeout_seconds":180,"concurrency":3,"keep_warm_seconds":180,
			"max_pending_tasks":100,"retry_policy":{"max_attempts":3,"delay_seconds":1,"backoff":"fixed"},"checkpoint":{},
			"lifecycle_hooks":{"on_start":["demo.endpoint.en2.on_start.0"]},"placement":{"machine":"gpu-1"},
			"http":{"kind":"endpoint","route":"/x","methods":["GET"],"domain":"api.x.test","workers":2},` + noneContract + `}}`,
		"pod2": `{` + plainImage + `,"spec":{"kind":"pod","name":"pod2","resources":{"cpu_millis":1000,"memory_mib":128},
			"keep_warm_seconds":600,"authorized":true,"disks":[{"name":"root","size_bytes":53687091200,"mount_path":"/"}],
			"pod":{"kind":"pod","command":["run"],"tcp":true,"ssh":true,"health_check":{"path":"/h","port":81},
				"block_network":true,"allow_list":[]},
			"checkpoint":{"readiness_path":"/r","readiness_port":80,"readiness_timeout_seconds":600,"readiness_interval_seconds":1}}}`,
		"sb2": `{` + plainImage + `,"spec":{"kind":"sandbox","name":"sb2","resources":{"cpu_millis":125,"memory_mib":128},
			"keep_warm_seconds":-1,"authorized":false,"pod":{"kind":"sandbox","command":["sh"],"allow_list":["10.0.0.0/8"]}}}`,
	} {
		if got := any(workloads[name]); !reflect.DeepEqual(got, parsed(t, want)) {
			t.Errorf("%s is described as\n%s\nwant\n%s", name, indented(t, got), indented(t, parsed(t, want)))
		}
		delete(workloads, name)
	}
	if len(workloads) > 0 {
		t.Errorf("not checked: %v", workloads)
	}
}

func indented(t *testing.T, value any) string {
	t.Helper()
	text, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// The schemas are what the Python SDK builds for the same signatures.
func TestClientContractsDescribeGoTypesAsJSONSchema(t *testing.T) {
	t.Parallel()
	const pointSchema = `{"type":"object","title":"point","required":["x"],"properties":{
		"x":{"type":"integer"},"y":{"type":"number","default":2},
		"note":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null}}}`
	const nodeSchema = `{"$ref":"#/$defs/node","$defs":{"node":{"type":"object","title":"node","required":["name"],"properties":{
		"name":{"type":"string"},"children":{"type":"array","items":{"$ref":"#/$defs/node"},"default":[]}}}}}`
	workloads := workloadsOf(t, "demo")
	for name, want := range map[string]string{
		"add": `{"parameters":[
			{"name":"a","kind":"either","required":true,"json_schema":{"type":"integer"}},
			{"name":"b","kind":"either","required":true,"json_schema":{"type":"integer"}},
			{"name":"scale","kind":"either","required":false,"default":1,"json_schema":{"anyOf":[{"type":"integer"},{"type":"null"}]}}],
			"return_schema":{"type":"integer"}}`,
		"tree":     `{"parameters":[],"return_schema":` + nodeSchema + `}`,
		"download": `{"parameters":[],"return_schema":{"type":"string","format":"binary"}}`,
		"every_type": `{"parameters":[
			{"name":"points","kind":"either","required":true,"json_schema":{"type":"array","items":{"$ref":"#/$defs/point"},"$defs":{"point":` + pointSchema + `}}},
			{"name":"loose","kind":"either","required":true,"json_schema":{"type":"object","additionalProperties":true}},
			{"name":"counts","kind":"either","required":true,"json_schema":{"type":"object","additionalProperties":{"type":"integer"}}},
			{"name":"when","kind":"either","required":true,"json_schema":{"type":"string","format":"date-time"}},
			{"name":"point","kind":"either","required":true,"json_schema":` + pointSchema + `},
			{"name":"level","kind":"either","required":false,"default":"low","json_schema":{"type":"string","enum":["low","high"]}},
			{"name":"limit","kind":"either","required":false,"default":null,"json_schema":{"anyOf":[{"type":"integer"},{"type":"null"}]}},
			{"name":"tags","kind":"either","required":false,"default":[],"json_schema":{"type":"array","items":{"type":"string","enum":["a","b"]}}},
			{"name":"raw","kind":"either","required":false,"default":null,"json_schema":{}},
			{"name":"exact","kind":"either","required":false,"default":false,"json_schema":{"type":"boolean"}},
			{"name":"labels","kind":"either","required":false,"default":{"k":"v"},"json_schema":{"type":"object","additionalProperties":{"type":"string"}}},
			{"name":"day","kind":"either","required":false,"default":"2026-12-25","json_schema":{"type":"string","format":"date"}},
			{"name":"tree","kind":"either","required":false,"default":{"name":"root"},"json_schema":` + nodeSchema + `}]}`,
	} {
		contract := workloads[name]["spec"].(map[string]any)["client_contract"].(map[string]any)
		if name == "every_type" { // Its result is the same type again.
			delete(contract, "return_schema")
		}
		if !reflect.DeepEqual(any(contract), parsed(t, want)) {
			t.Errorf("%s is described as\n%s\nwant\n%s", name, indented(t, contract), indented(t, parsed(t, want)))
		}
	}
}

func TestDescribeReportsEveryDefinitionErrorAtOnce(t *testing.T) {
	t.Parallel()
	_, stderr, err := describeProgram(t, "broken")
	if err == nil {
		t.Fatal("a program with definition errors was described")
	}
	for _, want := range []string{
		`defines the function "twice" twice`,
		`two apps are named "demo"`,
		`app "My App": a name is`,
		`"takes_bytes": parameter Data: bytes cannot be sent as JSON; put a file in a volume and pass its path`,
		`"takes_text": its input is a string; use a struct`,
		`its result: chan int cannot be sent as JSON`,
		`"bad_default": parameter N: its default`,
		`its result: a time.Duration has no JSON form`,
		`"bad options": a name is`,
		`Memory: "lots" is not a size`,
		`a Machine cannot be combined with a Region`,
		`GPU: AnyGPU takes whatever has capacity`,
		`CallbackURL: it must use http or https`,
		`Timeout: 1ms is not whole seconds`,
		`Autoscaler: MinContainers cannot exceed MaxContainers`,
		`Methods: "FETCH" is not a value it takes`,
		`Image: a Dockerfile names its own base image`,
		`database main-ro: a name cannot end in -ro`,
		`database v: a cache has no disk`,
		`Volumes: bucket "bkt" needs`,
		`a devbox needs Memory`,
		`RootDisk: a devbox's disk must be at least 10Gi`,
		`Agents are installed while an image builds`,
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("no problem says %s", want)
		}
	}
	if t.Failed() {
		t.Log(stderr)
	}
}

func TestMainRunsTheProgramOutsideAContainer(t *testing.T) {
	t.Parallel()
	directory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	program := exec.CommandContext(t.Context(), os.Args[0])
	program.Env = append(os.Environ(), programEnv+"=local")
	output, err := program.CombinedOutput()
	if err == nil || string(output) != "ran in "+directory+"\n" {
		t.Errorf("%v, %s", err, output)
	}
}
