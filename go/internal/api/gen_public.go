//go:build ignore

// Writes the package's public models, types.gen.go, from the bindings beside
// this file: the ones named below, under the name and description customers
// see. A contract model that a public one reaches must be named here too.
package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/doc/comment"
	"go/format"
	"go/parser"
	"go/token"
	"log"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	bindings = "../../go/internal/api/openapi.gen.go"
	output   = "../../go/types.gen.go"
)

type model struct {
	contract string
	name     string
	doc      string
	prefix   string
	bare     bool
}

var models = []model{
	{contract: "App", name: "AppInfo", doc: "is a deployed app as the platform describes it."},
	{contract: "AppState", name: "AppState", prefix: "App", doc: "is whether a deployed app runs."},
	{contract: "Artifact", name: "ArtifactInfo", doc: "is a saved artifact as the platform describes it."},
	{contract: "ArtifactState", name: "ArtifactState", prefix: "Artifact", doc: "is whether an artifact's bytes have arrived."},
	{contract: "CompletedPart", name: "CompletedPart", doc: "is a part of a multipart upload that the object store took."},
	{contract: "Container", name: "ContainerInfo", doc: "is a container as the platform describes it."},
	{contract: "ContainerFile", name: "FileInfo", doc: "is a file or directory of a sandbox."},
	{contract: "ContainerPurpose", name: "ContainerPurpose", prefix: "Purpose", doc: "is why a container was started. A PurposeServe one runs for its deployment; the others were started on request and have their own lifetime."},
	{contract: "ContainerState", name: "ContainerState", prefix: "Container", doc: "is where a container is in its life."},
	{contract: "Database", name: "DatabaseInfo", doc: "is a database as the platform describes it."},
	{contract: "DatabaseBackup", name: "DatabaseBackup", doc: "is a backup of a database. It outlives the database until it expires or is deleted."},
	{contract: "DatabaseBackupKind", name: "BackupKind", prefix: "Backup", doc: "is why a backup was taken. A BackupFinal one was taken when its database was deleted."},
	{contract: "DatabaseBackupState", name: "BackupState", prefix: "Backup", doc: "is whether a database backup can be restored."},
	{contract: "DatabaseCredential", name: "DatabaseCredentialInfo", doc: "is a user of a database. A workload that lists the credential receives its URLs inside the workspace; the secrets here hold its URLs on the internet."},
	{contract: "DatabaseCredentialAccess", name: "Access", bare: true, doc: "is what a database credential may do."},
	{contract: "DatabaseCredentialRotation", name: "CredentialRotation", doc: "is a credential with its new password and what restarts to use it."},
	{contract: "DatabaseCredentialSecret", name: "CredentialSecret", doc: "is a workspace secret that holds part of a credential."},
	{contract: "DatabaseCredentialSecretHolds", name: "CredentialSecretHolds", prefix: "Holds", doc: "is which part of a credential a secret holds. The public URLs connect from the internet, and the read URLs reach the standby."},
	{contract: "DatabaseCredentialState", name: "CredentialState", prefix: "Credential", doc: "is whether a database takes a credential's latest change."},
	{contract: "DatabaseDeletion", name: "DatabaseDeletion", doc: "names the backup a deleted database leaves."},
	{contract: "DatabaseEngine", name: "DatabaseEngine", prefix: "Engine", doc: "is the server a database runs."},
	{contract: "DatabaseEngineOption", name: "DatabaseEngineOption", doc: "is an engine a new database can run."},
	{contract: "DatabaseMode", name: "DatabaseMode", prefix: "Mode", doc: "is whether a database keeps its data on a volume or, as a cache, keeps none."},
	{contract: "DatabaseNode", name: "DatabaseNode", doc: "is one machine of a database, with its own engine and volume."},
	{contract: "DatabaseNodeRole", name: "DatabaseNodeRole", prefix: "Node", doc: "is what a node does in its database."},
	{contract: "DatabaseOptions", name: "DatabaseOptions", doc: "is which databases a workspace can create."},
	{contract: "DatabasePhase", name: "DatabasePhase", prefix: "Database", doc: "is where a database is in its life. A DatabaseCreating one has not served yet, and a DatabaseFailed one will not without a change."},
	{contract: "DatabaseSize", name: "DatabaseSize", doc: "is a size a database can have and what it costs."},
	{contract: "DatabaseStatus", name: "DatabaseStatus", doc: "is whether a database serves, and why not."},
	{contract: "DatabaseStatusReason", name: "DatabaseStatusReason", prefix: "Reason", doc: "is why a database does not serve, or what is wrong with its volume."},
	{contract: "DatabaseSyncState", name: "DatabaseSyncState", prefix: "Replication", doc: "is whether every commit waits for the standby. While it is ReplicationSolo the primary commits alone and the standby is not promoted."},
	{contract: "DatabaseUnavailableReason", name: "DatabaseUnavailableReason", prefix: "Unavailable", doc: "is why a workspace cannot create databases."},
	{contract: "DatabaseDisk", name: "DatabaseDisk", doc: "is the storage of each node of a database."},
	{contract: "DatabaseDiskAutoGrow", name: "DatabaseDiskAutoGrow", doc: "is how a volume that grows by itself does."},
	{contract: "DatabaseDiskOptions", name: "DatabaseDiskOptions", doc: "is which volumes a database can have."},
	{contract: "Deployment", name: "Deployment", doc: "is what a deploy did."},
	{contract: "DeploymentGate", name: "RefusalGate", prefix: "Gate", doc: "is the limit or requirement a refused deploy broke."},
	{contract: "DeploymentPlan", name: "DeploymentPlan", doc: "is what a deploy would do."},
	{contract: "DeploymentPlanAction", name: "PlanAction", prefix: "Plan", doc: "is what a deploy would do to one workload: PlanAdd deploys a new one and PlanRedeploy one that exists, PlanRetain leaves one the app no longer defines deployed, and PlanRemove deletes it, which takes Prune."},
	{contract: "DeploymentPlanItem", name: "DeploymentPlanItem", doc: "is what a deploy would do to one workload."},
	{contract: "DeploymentRefusal", name: "Refusal", doc: "is why the platform will not deploy a workload, and what fixes it."},
	{contract: "Disk", name: "DiskInfo", doc: "is a disk as the platform describes it."},
	{contract: "DiskFailure", name: "DiskFailure", doc: "is why a disk's last save failed. It clears once a later one succeeds."},
	{contract: "DiskOperation", name: "DiskOperation", prefix: "Disk", doc: "is a way to save a disk: DiskPublish while its container runs, and DiskRelease after it stopped."},
	{contract: "DiskStatus", name: "DiskStatus", prefix: "Disk", doc: "is whether a container holds a disk."},
	{contract: "ErrorCode", name: "ErrorCode", prefix: "Code", doc: "is the API's reason for refusing a request."},
	{contract: "FailureKind", name: "FailureKind", prefix: "Failure", doc: "is why an attempt ended without a result."},
	{contract: "FileMatch", name: "FileMatch", doc: "is one place a search of a sandbox's files found."},
	{contract: "FileMatches", name: "FileMatches", doc: "is what a search of a sandbox's files found."},
	{contract: "GPUType", name: "GPUType", bare: true, doc: "is a GPU model, or AnyGPU for whichever has capacity."},
	{contract: "Image", name: "ImageInfo", doc: "is an image as the platform describes it."},
	{contract: "ImageArchitecture", name: "Architecture", bare: true, doc: "is a CPU architecture images are built for."},
	{contract: "ImageKind", name: "ImageKind", prefix: "Image", doc: "is where an image came from: an ImageBuilt one from a definition and an ImageFilesystem one from a sandbox. ImageMirror is a copy the platform made to convert another image."},
	{contract: "LogEntry", name: "LogEntry", doc: "is one line of a task's, container's, database's or image build's output. Only a task's has a TaskID, and an image build's has no ContainerID."},
	{contract: "LogEntryStream", name: "LogStream", prefix: "Log", doc: "is where a line of output was written. LogSystem ones are the platform's."},
	{contract: "MultipartUpload", name: "MultipartUpload", doc: "is a started multipart upload with an address for each part."},
	{contract: "PodRole", name: "PodRole", prefix: "Role", doc: "is whether a workload of KindPod is a pod or a devbox."},
	{contract: "PresignVolumeFileRequestMethod", name: "PresignMethod", prefix: "Presign", doc: "is what a presigned URL allows."},
	{contract: "PresignedURL", name: "PresignedURL", doc: "is an address anyone can use until it expires."},
	{contract: "Process", name: "ProcessInfo", doc: "is a sandbox's process and the start of its output. A process that signal N ended has the ExitCode 128+N."},
	{contract: "Release", name: "Release", doc: "is one version of a workload."},
	{contract: "ReplacedFiles", name: "ReplacedFiles", doc: "is how much a replacement in a sandbox's files changed."},
	{contract: "RetryPolicyBackoff", name: "Backoff", prefix: "Backoff", doc: "is how the delay between attempts grows."},
	{contract: "RetryPolicyRetryOn", name: "RetryKind", prefix: "Retry", doc: "is a failure a RetryPolicy may follow with another attempt."},
	{contract: "Sandbox", name: "SandboxInfo", doc: "is a sandbox as the platform describes it."},
	{contract: "SandboxCreatedBucket", name: "SandboxCreatedBucket", doc: "is how many sandboxes were created on one day."},
	{contract: "SandboxStats", name: "SandboxStats", doc: "counts a workspace's or an app's sandboxes."},
	{contract: "SandboxStatus", name: "SandboxStatus", prefix: "Sandbox", doc: "is where a sandbox is in its life."},
	{contract: "Scaling", name: "Scaling", doc: "is the containers a pod keeps."},
	{contract: "Secret", name: "SecretInfo", doc: "is a workspace secret without its value."},
	{contract: "StopReason", name: "StopReason", prefix: "Stop", doc: "is why a container stopped. StopExited means a pod's command ended on its own."},
	{contract: "Task", name: "TaskInfo", doc: "is a task as the platform describes it."},
	{contract: "TaskFailure", name: "TaskFailure", doc: "is why a task failed."},
	{contract: "TaskPendingProgress", name: "TaskPending", doc: "is why a queued task has not started."},
	{contract: "TaskPendingReason", name: "PendingReason", prefix: "Pending", doc: "is why a queued task has not started."},
	{contract: "TaskStatus", name: "TaskStatus", prefix: "Task", doc: "is where a task is in its life."},
	{contract: "UploadPart", name: "UploadPart", doc: "is one part of a multipart upload and where it goes."},
	{contract: "Volume", name: "VolumeInfo", doc: "is a volume as the platform describes it."},
	{contract: "VolumeFile", name: "VolumeFile", doc: "is a file or directory of a volume."},
	{contract: "Workload", name: "WorkloadInfo", doc: "is a deployed workload as the platform describes it."},
	{contract: "WorkloadKind", name: "WorkloadKind", prefix: "Kind", doc: "is what a deployed workload is. A realtime app is a web app and a devbox is a pod."},
	{contract: "WorkloadRef", name: "WorkloadRef", doc: "names a deployed workload."},
	{contract: "WorkloadState", name: "WorkloadState", prefix: "Workload", doc: "is whether a deployed workload runs. Workloads of a paused app are paused."},

	{contract: "ArtifactUpload", name: "artifactUpload"},
	{contract: "CompleteArtifactRequest", name: "completeArtifactRequest"},
	{contract: "CompleteVolumeUploadRequest", name: "completeVolumeUploadRequest"},
	{contract: "ContainerFileList", name: "containerFileList"},
	{contract: "DatabaseBackupPage", name: "databaseBackupPage"},
	{contract: "DatabaseCredentialPage", name: "databaseCredentialPage"},
	{contract: "DatabasePage", name: "databasePage"},
	{contract: "DiskPage", name: "diskPage"},
	{contract: "Error", name: "errorAnswer"},
	{contract: "FinishedTask", name: "finishedTaskAnswer"},
	{contract: "ImagePage", name: "imagePage"},
	{contract: "ImageResolution", name: "imageResolution"},
	{contract: "Instance", name: "instance"},
	{contract: "SandboxPage", name: "sandboxPage"},
	{contract: "TaskRunEvent", name: "taskRunEvent"},
	{contract: "Upload", name: "uploadPlan"},
	{contract: "VolumeFilePage", name: "volumeFilePage"},
	{contract: "VolumePage", name: "volumePage"},
	{contract: "WaitTasksResponse", name: "waitTasksResponse"},
	{contract: "WorkloadPage", name: "workloadPage"},
}

var (
	fieldNames = map[string]string{"Cwd": "CWD", "Etag": "ETag", "MemoryMib": "MemoryMiB"}
	valueNames = map[string]string{
		"A100-40": "A100With40GB", "any": "AnyGPU",
		"amd64": "AMD64", "arm64": "ARM64",
		"url": "URL", "read_url": "ReadURL", "public_url": "PublicURL", "public_read_url": "PublicReadURL",
		"gpu_count": "GPUCount", "gpu_model": "GPUModel", "gpu_unavailable": "GPUUnavailable",
	}
	termNames  = strings.NewReplacer("size_gib", "SizeGib", "`Sandbox.connect`", "ConnectSandbox")
	fieldTypes = map[string]string{"Release.Spec": "jsontext.Value"}
)

var (
	source    = map[string]*ast.TypeSpec{}
	described = map[string]string{}
	values    = map[string][]string{}
	named     = map[string]model{}
	words     = regexp.MustCompile(`[^A-Za-z0-9]+`)
)

func main() {
	log.SetFlags(0)
	file, err := parser.ParseFile(token.NewFileSet(), bindings, nil, parser.ParseComments)
	if err != nil {
		log.Fatal(err)
	}
	for _, decl := range file.Decls {
		general, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range general.Specs {
			switch spec := spec.(type) {
			case *ast.TypeSpec:
				source[spec.Name.Name] = spec
				described[spec.Name.Name] = description(spec.Name.Name, general.Doc)
			case *ast.ValueSpec:
				of := spec.Type.(*ast.Ident).Name
				value, err := strconv.Unquote(spec.Values[0].(*ast.BasicLit).Value)
				if err != nil {
					log.Fatal(err)
				}
				values[of] = append(values[of], value)
			}
		}
	}
	for _, m := range models {
		named[m.contract] = m
	}
	var body bytes.Buffer
	for _, m := range models {
		write(&body, m)
	}
	imports := []string{}
	for _, path := range []string{"encoding/json/jsontext", "time", "uuid", "", "github.com/AmbientWare/lazycloud-go/internal/api"} {
		name := path[strings.LastIndex(path, "/")+1:]
		if path == "" || strings.Contains(body.String(), name+".") {
			imports = append(imports, quoted(path))
		}
	}
	text := "// Code generated by internal/api/gen_public.go; DO NOT EDIT.\n\npackage lazycloud\n\nimport (\n" +
		strings.Join(imports, "\n") + "\n)\n" + body.String()
	formatted, err := format.Source([]byte(text))
	if err != nil {
		log.Fatalf("%v\n%s", err, text)
	}
	if err := os.WriteFile(output, formatted, 0o644); err != nil {
		log.Fatal(err)
	}
}

func quoted(path string) string {
	if path == "" {
		return ""
	}
	return strconv.Quote(path)
}

func write(out *bytes.Buffer, m model) {
	spec, ok := source[m.contract]
	if !ok {
		log.Fatalf("the contract has no model %s", m.contract)
	}
	fmt.Fprintln(out)
	if ast.IsExported(m.name) {
		if m.doc == "" {
			log.Fatalf("%s has no description", m.name)
		}
		out.WriteString(wrapped(m.name+" "+m.doc, ""))
	}
	fields, isStruct := spec.Type.(*ast.StructType)
	if !isStruct {
		enumeration(out, m)
		return
	}
	fmt.Fprintf(out, "type %s struct {\n", m.name)
	for _, field := range fields.Fields.List {
		name := field.Names[0].Name
		tag := field.Tag.Value
		text := description(name, field.Doc)
		if text != "" && text != described[reached(field.Type)] && ast.IsExported(m.name) {
			out.WriteString(wrapped(termNames.Replace(strings.ToUpper(text[:1])+text[1:]), "\t"))
		}
		of := fieldTypes[m.contract+"."+name]
		if of == "" {
			of = typeName(m, field.Type)
		}
		if renamed, ok := fieldNames[name]; ok {
			name = renamed
		}
		if optional := strings.TrimPrefix(of, "*"); optional != of && (strings.HasPrefix(optional, "[]") || strings.HasPrefix(optional, "map[")) {
			of = optional
		}
		fmt.Fprintf(out, "%s %s %s\n", name, of, tag)
	}
	fmt.Fprintln(out, "}")
}

func description(name string, doc *ast.CommentGroup) string {
	return strings.TrimSpace(strings.TrimPrefix(doc.Text(), name))
}

func reached(t ast.Expr) string {
	switch t := t.(type) {
	case *ast.StarExpr:
		return reached(t.X)
	case *ast.Ident:
		return t.Name
	}
	return ""
}

func enumeration(out *bytes.Buffer, m model) {
	listed := values[m.contract]
	if len(listed) == 0 {
		log.Fatalf("%s is neither a struct nor an enumeration", m.contract)
	}
	fmt.Fprintf(out, "type %s string\n\nconst (\n", m.name)
	prefix := m.prefix
	if prefix == "" && !m.bare {
		prefix = m.name
	}
	for _, value := range slices.Sorted(slices.Values(listed)) {
		fmt.Fprintf(out, "%s%s %s = %q\n", prefix, valueName(value), m.name, value)
	}
	fmt.Fprintln(out, ")")
}

func valueName(value string) string {
	if name, ok := valueNames[value]; ok {
		return name
	}
	var name strings.Builder
	for _, word := range words.Split(value, -1) {
		name.WriteString(strings.ToUpper(word[:1]) + word[1:])
	}
	return name.String()
}

func typeName(owner model, t ast.Expr) string {
	switch t := t.(type) {
	case *ast.StarExpr:
		return "*" + typeName(owner, t.X)
	case *ast.ArrayType:
		return "[]" + typeName(owner, t.Elt)
	case *ast.MapType:
		return "map[" + typeName(owner, t.Key) + "]" + typeName(owner, t.Value)
	case *ast.SelectorExpr:
		if pkg := t.X.(*ast.Ident).Name; pkg != "json" {
			return pkg + "." + t.Sel.Name
		}
		return "jsontext.Value"
	case *ast.Ident:
		if m, ok := named[t.Name]; ok {
			return m.name
		}
		spec, declared := source[t.Name]
		if !declared {
			return t.Name
		}
		if basic, ok := spec.Type.(*ast.Ident); ok && len(values[t.Name]) == 0 {
			return typeName(owner, basic)
		}
		if ast.IsExported(owner.name) {
			log.Fatalf("%s reaches the contract's %s; name it here", owner.name, t.Name)
		}
		return "api." + t.Name
	}
	log.Fatalf("%s has a field of an unexpected type %T", owner.name, t)
	return ""
}

func wrapped(text, indent string) string {
	var parser comment.Parser
	printer := comment.Printer{TextWidth: 77 - len(indent), TextPrefix: indent + "// "}
	return string(printer.Text(parser.Parse(text)))
}
