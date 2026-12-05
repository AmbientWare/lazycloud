package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

const connectorInstructions = `LazyCloud runs Python on cloud CPUs and GPUs: functions, HTTP endpoints, web apps, long-running commands and sandboxes.

Write the code as plain files, then call deploy with every file and one entry per workload.
- A handler is module:name within the files, such as main:hello for hello in main.py.
- Kinds with a handler: function (called with arguments, returns a value, may run on a cron schedule), endpoint (one function behind an HTTP route, needs http.kind "endpoint") and asgi (an ASGI app object such as FastAPI, needs http.kind "asgi").
- Kinds with a command and no handler: a pod (pod.kind "pod") runs pod.command, such as a server, and serves pod.ports at its URL; a sandbox (pod.kind "sandbox") is a machine to work in.
- Python packages go in image.python_packages. The first deploy of an image builds it; deploy then answers status "building", and calling it again with the same arguments continues.
- Secrets never pass through chat. The person adds them in the dashboard, list_secrets shows their names, and a workload lists the names it needs in secrets.
- Test with call_function or send_request, and read get_logs and list_tasks when something fails.
- To try code on the cloud machine before deploying it for real, deploy a sandbox, then use start_sandbox, run_command, read_file and write_file, and stop_sandbox when done.
- If a source control tool is connected, offer to save the same files there so the code has history.`

const (
	maxConnectorFiles       = 200
	maxConnectorSourceBytes = 4 << 20
	// Chat hosts end a tool call after about a minute.
	connectorWait         = 45 * time.Second
	maxRecordedBodyBytes  = 256 << 10
	maxOperationBytes     = 4 << 20
	maxToolTextBytes      = 32 << 10
	defaultPythonVersion  = "3.12"
	defaultConnectorLines = 100
	connectorTaskPage     = 25
	processWaitSeconds    = 5
)

func (s *server) connector() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "lazycloud", Title: "LazyCloud", Version: "1"},
		&mcp.ServerOptions{Instructions: connectorInstructions + "\n- Dashboard: " + s.cfg.PublicURL + "/dashboard"})
	s.connectorTools(srv)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	challenge := fmt.Sprintf(`Bearer resource_metadata=%q`, s.cfg.PublicURL+connectorResourceMetadata)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := s.bearer(r)
		if err != nil {
			switch {
			case r.Header.Get("Authorization") == "":
				w.Header().Set("WWW-Authenticate", challenge)
			case errors.Is(err, identity.ErrUnauthenticated):
				w.Header().Set("WWW-Authenticate", challenge+`, error="invalid_token"`)
			}
			s.writeError(w, r, err)
			return
		}
		handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

type recorded struct {
	status    int
	header    http.Header
	body      bytes.Buffer
	limit     int
	truncated bool
}

func (r *recorded) Header() http.Header { return r.header }

func (r *recorded) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}

func (r *recorded) Write(p []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	kept := p
	if room := r.limit - r.body.Len(); len(p) > room {
		r.truncated = true
		kept = p[:room]
	}
	r.body.Write(kept)
	return len(p), nil
}

// Log streams need an http.Flusher; a recorded body has nothing to flush.
func (r *recorded) Flush() {}

func (r *recorded) refusal() error {
	if r.status < http.StatusBadRequest {
		return nil
	}
	refusal := &apitypes.Error{}
	if err := json.Unmarshal(r.body.Bytes(), refusal); err != nil || refusal.Code == "" {
		return fmt.Errorf("the operation answered %d", r.status)
	}
	return refusal
}

// serveInProcess runs one API request as the caller already in ctx. The MCP
// library runs tools outside net/http's recovery, so a panic in an
// operation is recovered here as it would be for a request.
func (s *server) serveInProcess(ctx context.Context, method, target string, header http.Header, body io.Reader, limit int) (out *recorded, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logger.ErrorContext(ctx, "connector operation panicked", "method", method, "target", target, "panic", recovered)
			out, err = nil, fmt.Errorf("%s %s failed", method, target)
		}
	}()
	if body == nil {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://connector"+target, body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	for name, values := range header {
		req.Header[name] = values
	}
	out = &recorded{header: http.Header{}, limit: limit}
	s.public.ServeHTTP(out, req)
	return out, nil
}

func (s *server) operation(ctx context.Context, method, target string, body, out any) error {
	var reader io.Reader
	header := http.Header{}
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		reader = bytes.NewReader(encoded)
		header.Set("Content-Type", "application/json")
	}
	answer, err := s.serveInProcess(ctx, method, target, header, reader, maxOperationBytes)
	if err != nil {
		return err
	}
	if err := answer.refusal(); err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if answer.truncated {
		return apitypes.Invalid("the answer is larger than %d MiB; read it through the API or the lazycloud CLI", maxOperationBytes>>20)
	}
	if err := json.Unmarshal(answer.body.Bytes(), out); err != nil {
		return fmt.Errorf("decode %s %s: %w", method, target, err)
	}
	return nil
}

func (s *server) connectorWorkspace(ctx context.Context, name string) (identity.Workspace, error) {
	if name != "" {
		return s.workspace(ctx, name)
	}
	p, ok := principalFrom(ctx)
	if !ok {
		return identity.Workspace{}, identity.ErrUnauthenticated
	}
	reachable, err := s.owners.Identity.Workspaces(ctx, p)
	if err != nil {
		return identity.Workspace{}, err
	}
	if len(reachable) != 1 {
		names := make([]string, len(reachable))
		for n, ws := range reachable {
			names[n] = ws.Name
		}
		return identity.Workspace{}, apitypes.Invalid("name a workspace: %s", strings.Join(names, ", "))
	}
	return s.workspace(ctx, reachable[0].Name)
}

func workspacePath(ws identity.Workspace, format string, args ...any) string {
	escaped := make([]any, len(args))
	for n, arg := range args {
		escaped[n] = url.PathEscape(fmt.Sprint(arg))
	}
	return "/v1/workspaces/" + url.PathEscape(ws.Name) + fmt.Sprintf(format, escaped...)
}

func (s *server) connectorTools(srv *mcp.Server) {
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	changes := &mcp.ToolAnnotations{DestructiveHint: new(false)}

	srv.AddTool(&mcp.Tool{
		Name: "deploy", Title: "Deploy an app", Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false), IdempotentHint: true},
		Description: "Deploy Python files as an app's workloads and return their URLs. Workloads of the app that are not listed keep running unless prune is set.",
		InputSchema: s.deploySchema,
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in deployInput
		if err := json.Unmarshal(req.Params.Arguments, &in); err != nil {
			return toolResult(nil, apitypes.Invalid("arguments: %v", err)), nil
		}
		return toolResult(s.connectorDeploy(ctx, in)), nil
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "list_workloads", Title: "List deployed workloads", Annotations: readOnly,
		Description: "List the workspace's deployed workloads with their app, state, version and URL.",
	}, tool(s.connectorListWorkloads))
	mcp.AddTool(srv, &mcp.Tool{
		Name: "call_function", Title: "Call a function", Annotations: changes,
		Description: "Run a deployed function with arguments and wait up to a minute for its result. A longer run answers with a task id for get_task.",
	}, tool(s.connectorCallFunction))
	mcp.AddTool(srv, &mcp.Tool{
		Name: "get_task", Title: "Get a task", Annotations: readOnly,
		Description: "Read a task's status, and its result once it succeeded.",
	}, tool(s.connectorGetTask))
	mcp.AddTool(srv, &mcp.Tool{
		Name: "send_request", Title: "Send an HTTP request", Annotations: changes,
		Description: "Send an HTTP request to a deployed endpoint or ASGI app and return its status and body.",
	}, tool(s.connectorSendRequest))
	mcp.AddTool(srv, &mcp.Tool{
		Name: "get_logs", Title: "Read logs", Annotations: readOnly,
		Description: "Read the latest log lines of a workload, or of one task when task_id is given.",
	}, tool(s.connectorLogs))
	mcp.AddTool(srv, &mcp.Tool{
		Name: "list_tasks", Title: "List tasks", Annotations: readOnly,
		Description: "List function runs, newest first, with their status. Filter by app, function or status to find failures.",
	}, tool(s.connectorListTasks))
	mcp.AddTool(srv, &mcp.Tool{
		Name: "list_secrets", Title: "List secret names", Annotations: readOnly,
		Description: "List the names of the workspace's secrets. Values are never returned; the person sets them in the dashboard.",
	}, tool(s.connectorListSecrets))
	mcp.AddTool(srv, &mcp.Tool{
		Name: "start_sandbox", Title: "Start a sandbox", Annotations: changes,
		Description: "Start a container of a deployed sandbox and wait until it is ready. It stops after its idle time; each command or file call keeps it up.",
	}, tool(s.connectorStartSandbox))
	mcp.AddTool(srv, &mcp.Tool{
		Name: "stop_sandbox", Title: "Stop a sandbox", Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), IdempotentHint: true},
		Description: "Stop a sandbox container now. Files in it are lost.",
	}, tool(s.connectorStopSandbox))
	mcp.AddTool(srv, &mcp.Tool{
		Name: "run_command", Title: "Run a command", Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true)},
		Description: "Run a shell command in a sandbox container and wait up to 45 seconds for it. A longer command answers running with a process_id; call again with that process_id to keep waiting.",
	}, tool(s.connectorRunCommand))
	mcp.AddTool(srv, &mcp.Tool{
		Name: "read_file", Title: "Read a file", Annotations: readOnly,
		Description: "Read a text file in a sandbox container.",
	}, tool(s.connectorReadFile))
	mcp.AddTool(srv, &mcp.Tool{
		Name: "write_file", Title: "Write a file", Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), IdempotentHint: true},
		Description: "Write a text file in a sandbox container, creating its directories and replacing any file there.",
	}, tool(s.connectorWriteFile))
	mcp.AddTool(srv, &mcp.Tool{
		Name: "delete_app", Title: "Delete an app", Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), IdempotentHint: true},
		Description: "Delete an app and every workload it deployed. This stops its containers and cannot be undone.",
	}, tool(s.connectorDeleteApp))
}

func tool[In, Out any](run func(context.Context, In) (Out, error)) mcp.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		out, err := run(ctx, in)
		return nil, out, toolError(err)
	}
}

func toolError(err error) error {
	var refusal *apitypes.Error
	if !errors.As(err, &refusal) {
		return err
	}
	encoded, encodeErr := json.Marshal(refusal)
	if encodeErr != nil {
		return err
	}
	return errors.New(string(encoded))
}

func toolResult(out any, err error) *mcp.CallToolResult {
	if err != nil {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: toolError(err).Error()}}}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(encoded)}}, StructuredContent: json.RawMessage(encoded)}
}

func deployOmits(schema string) []string {
	switch schema {
	case "WorkloadSpec":
		setByDeploy := []string{"source", "image"}
		beyondChat := []string{
			"disks", "docker_enabled", "checkpoint", "client_contract", "lifecycle_hooks", "placement", "callback_url", "in_process", "metadata",
		}
		return append(setByDeploy, beyondChat...)
	case "ImageDefinition":
		return []string{"base_image_credentials", "context", "micromamba", "architecture"}
	case "PodSpec":
		return []string{"ssh", "tcp"}
	}
	return nil
}

func deploySchema(document *openapi3.T) (json.RawMessage, error) {
	defs := map[string]any{}
	pending := []string{"WorkloadSpec", "ImageDefinition", "AppName"}
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]
		if _, done := defs[name]; done {
			continue
		}
		component := document.Components.Schemas[name]
		if component == nil || component.Value == nil {
			return nil, fmt.Errorf("the API document has no schema %s", name)
		}
		encoded, err := json.Marshal(component.Value)
		if err != nil {
			return nil, fmt.Errorf("encode schema %s: %w", name, err)
		}
		var schema map[string]any
		if err := json.Unmarshal(encoded, &schema); err != nil {
			return nil, fmt.Errorf("decode schema %s: %w", name, err)
		}
		if properties, ok := schema["properties"].(map[string]any); ok {
			for _, omitted := range deployOmits(name) {
				delete(properties, omitted)
			}
		}
		omitRequired(schema, deployOmits(name))
		pending = append(pending, localizeRefs(schema)...)
		defs[name] = schema
	}
	text := func(description string) map[string]any {
		return map[string]any{"type": "string", "description": description}
	}
	encoded, err := json.Marshal(map[string]any{
		"type":     "object",
		"required": []string{"app", "files", "workloads"},
		"properties": map[string]any{
			"workspace": text("The workspace to deploy to. Omit it when the connector reaches one workspace."),
			"app":       map[string]any{"$ref": "#/$defs/AppName"},
			"files": map[string]any{
				"type": "array", "minItems": 1, "maxItems": maxConnectorFiles,
				"description": "Every file of the app; a deploy replaces the app's source with these.",
				"items": map[string]any{
					"type": "object", "required": []string{"path", "content"},
					"properties": map[string]any{
						"path":    text("Relative path, such as main.py or pkg/util.py."),
						"content": text("The file's text."),
					},
				},
			},
			"image": map[string]any{
				"$ref":        "#/$defs/ImageDefinition",
				"description": "What the containers have installed. Omit it for Python " + defaultPythonVersion + " with no packages.",
			},
			"workloads": map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"$ref": "#/$defs/WorkloadSpec"}},
			"prune":     map[string]any{"type": "boolean", "description": "Delete the app's workloads that are not listed."},
		},
		"$defs": defs,
	})
	if err != nil {
		return nil, fmt.Errorf("encode the deploy schema: %w", err)
	}
	return encoded, nil
}

func omitRequired(schema map[string]any, omitted []string) {
	required, ok := schema["required"].([]any)
	if !ok {
		return
	}
	schema["required"] = slices.DeleteFunc(required, func(field any) bool {
		name, _ := field.(string)
		return slices.Contains(omitted, name)
	})
}

func localizeRefs(node any) []string {
	var referenced []string
	switch value := node.(type) {
	case map[string]any:
		for key, child := range value {
			ref, isRef := child.(string)
			switch {
			case strings.HasPrefix(key, "x-"):
				delete(value, key)
			case key == "$ref" && isRef:
				name := strings.TrimPrefix(ref, "#/components/schemas/")
				value[key] = "#/$defs/" + name
				referenced = append(referenced, name)
			default:
				referenced = append(referenced, localizeRefs(child)...)
			}
		}
	case []any:
		for _, child := range value {
			referenced = append(referenced, localizeRefs(child)...)
		}
	}
	return referenced
}

type sourceFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type deployInput struct {
	Workspace string                       `json:"workspace"`
	App       string                       `json:"app"`
	Files     []sourceFile                 `json:"files"`
	Image     json.RawMessage              `json:"image"`
	Workloads []map[string]json.RawMessage `json:"workloads"`
	Prune     bool                         `json:"prune"`
}

type deployStatus string

const (
	deployDeployed deployStatus = "deployed"
	deployBuilding deployStatus = "building"
)

type deployedWorkload struct {
	Kind    apitypes.WorkloadKind `json:"kind"`
	Name    string                `json:"name"`
	Version *int                  `json:"version,omitempty"`
	URL     *string               `json:"url,omitempty"`
}

type deployOutput struct {
	Status    deployStatus       `json:"status"`
	Message   string             `json:"message,omitempty"`
	Workloads []deployedWorkload `json:"workloads,omitempty"`
	Pruned    []string           `json:"pruned,omitempty"`
}

func (s *server) connectorDeploy(ctx context.Context, in deployInput) (deployOutput, error) {
	ws, err := s.connectorWorkspace(ctx, in.Workspace)
	if err != nil {
		return deployOutput{}, err
	}
	archive, err := sourceArchive(in.Files)
	if err != nil {
		return deployOutput{}, err
	}
	image := apitypes.ImageSpec{PythonVersion: defaultPythonVersion}
	if len(in.Image) > 0 {
		var definition struct {
			PythonVersion string `json:"python_version"`
		}
		if err := json.Unmarshal(in.Image, &definition); err != nil {
			return deployOutput{}, apitypes.Invalid("image: %v", err)
		}
		var resolution apitypes.ImageResolution
		if err := s.operation(ctx, http.MethodPost, workspacePath(ws, "/images"), in.Image, &resolution); err != nil {
			return deployOutput{}, err
		}
		if !resolution.Image.Ready && resolution.Build != nil {
			phase, built, err := s.awaitBuild(ctx, ws, resolution.Build.Id)
			if err != nil {
				return deployOutput{}, err
			}
			if !built {
				return deployOutput{
					Status:  deployBuilding,
					Message: fmt.Sprintf("The image is still building (%s). Call deploy again with the same arguments to continue.", phase),
				}, nil
			}
		}
		image = apitypes.ImageSpec{PythonVersion: minorVersion(definition.PythonVersion), ImageId: &resolution.Image.Id}
	}
	digest, err := s.owners.Storage.StoreSource(ctx, ws.ID, archive)
	if err != nil {
		return deployOutput{}, err
	}
	source, err := json.Marshal(apitypes.SourceRef{Sha256: digest.String()})
	if err != nil {
		return deployOutput{}, fmt.Errorf("encode source: %w", err)
	}
	imageSpec, err := json.Marshal(image)
	if err != nil {
		return deployOutput{}, fmt.Errorf("encode image: %w", err)
	}
	for n, workload := range in.Workloads {
		if workload == nil {
			return deployOutput{}, apitypes.Invalid("workloads[%d] must be an object", n)
		}
		workload["source"], workload["image"] = source, imageSpec
	}
	var deployment apitypes.Deployment
	request := map[string]any{"workloads": in.Workloads, "prune": in.Prune}
	if err := s.operation(ctx, http.MethodPost, workspacePath(ws, "/apps/%s/deployments", in.App), request, &deployment); err != nil {
		return deployOutput{}, err
	}
	out := deployOutput{Status: deployDeployed}
	for _, release := range deployment.Releases {
		out.Workloads = append(out.Workloads, deployedWorkload{Kind: release.Spec.Kind, Name: release.Name, Version: release.Version, URL: release.Url})
	}
	out.Pruned = deployment.Pruned
	return out, nil
}

func minorVersion(version string) apitypes.ImageSpecPythonVersion {
	parts := strings.SplitN(version, ".", 3)
	return apitypes.ImageSpecPythonVersion(strings.Join(parts[:min(2, len(parts))], "."))
}

func (s *server) awaitBuild(ctx context.Context, ws identity.Workspace, id uuid.UUID) (phase apitypes.ImageBuildPhase, built bool, err error) {
	var build apitypes.ImageBuild
	target := workspacePath(ws, "/image-builds/%s", id) + "?wait_seconds=" + strconv.Itoa(int(connectorWait/time.Second))
	if err := s.operation(ctx, http.MethodGet, target, nil, &build); err != nil {
		return "", false, err
	}
	switch build.Status {
	case apitypes.ImageBuildStatusSucceeded:
		return build.Phase, true, nil
	case apitypes.ImageBuildStatusFailed:
		failure := "the image build failed"
		if build.Failure != nil {
			failure += ": " + *build.Failure
		}
		return "", false, apitypes.Invalid("%s", failure)
	case apitypes.ImageBuildStatusBuilding:
	}
	return build.Phase, false, nil
}

func sourceArchive(files []sourceFile) ([]byte, error) {
	if len(files) == 0 || len(files) > maxConnectorFiles {
		return nil, apitypes.Invalid("a deploy takes 1 to %d files", maxConnectorFiles)
	}
	// The earliest time a zip entry can carry.
	epoch := time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)
	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b sourceFile) int { return strings.Compare(a.Path, b.Path) })
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	total := 0
	for n, file := range files {
		switch {
		case file.Path == "" || path.IsAbs(file.Path) || path.Clean(file.Path) != file.Path || strings.HasPrefix(file.Path, "..") ||
			strings.ContainsAny(file.Path, "\\\x00") || !utf8.ValidString(file.Path):
			return nil, apitypes.Invalid("file path %q must be relative, such as main.py or pkg/util.py", file.Path)
		case n > 0 && files[n-1].Path == file.Path:
			return nil, apitypes.Invalid("file %s is listed twice", file.Path)
		}
		if total += len(file.Content); total > maxConnectorSourceBytes {
			return nil, apitypes.Invalid("the files exceed %d MiB; deploy larger projects with the lazycloud CLI", maxConnectorSourceBytes>>20)
		}
		entry, err := archive.CreateHeader(&zip.FileHeader{Name: file.Path, Method: zip.Deflate, Modified: epoch})
		if err != nil {
			return nil, fmt.Errorf("archive %s: %w", file.Path, err)
		}
		if _, err := io.WriteString(entry, file.Content); err != nil {
			return nil, fmt.Errorf("archive %s: %w", file.Path, err)
		}
	}
	if err := archive.Close(); err != nil {
		return nil, fmt.Errorf("close archive: %w", err)
	}
	return buffer.Bytes(), nil
}

type workspaceInput struct {
	Workspace string `json:"workspace,omitempty" jsonschema:"The workspace. Omit it when the connector reaches one workspace."`
}

type listWorkloadsInput struct {
	workspaceInput
	App    string `json:"app,omitempty" jsonschema:"Only this app's workloads."`
	Cursor string `json:"cursor,omitempty" jsonschema:"The next_cursor of the previous page."`
}

type listedWorkload struct {
	App               string                 `json:"app"`
	Kind              apitypes.WorkloadKind  `json:"kind"`
	Name              string                 `json:"name"`
	State             apitypes.WorkloadState `json:"state"`
	Version           *int                   `json:"version,omitempty"`
	URL               *string                `json:"url,omitempty"`
	RunningContainers int                    `json:"running_containers"`
}

type listWorkloadsOutput struct {
	Workloads  []listedWorkload `json:"workloads"`
	NextCursor *string          `json:"next_cursor,omitempty"`
}

func (s *server) connectorListWorkloads(ctx context.Context, in listWorkloadsInput) (listWorkloadsOutput, error) {
	ws, err := s.connectorWorkspace(ctx, in.Workspace)
	if err != nil {
		return listWorkloadsOutput{}, err
	}
	query := url.Values{}
	if in.App != "" {
		query.Set("app", in.App)
	}
	if in.Cursor != "" {
		query.Set("cursor", in.Cursor)
	}
	var page apitypes.WorkloadPage
	if err := s.operation(ctx, http.MethodGet, workspacePath(ws, "/workloads")+"?"+query.Encode(), nil, &page); err != nil {
		return listWorkloadsOutput{}, err
	}
	out := listWorkloadsOutput{Workloads: make([]listedWorkload, len(page.Workloads)), NextCursor: page.NextCursor}
	for n, w := range page.Workloads {
		out.Workloads[n] = listedWorkload{
			App: w.App, Kind: w.Kind, Name: w.Name, State: w.State, Version: w.Version, URL: w.Url, RunningContainers: w.RunningContainers,
		}
	}
	return out, nil
}

type callFunctionInput struct {
	workspaceInput
	App       string         `json:"app" jsonschema:"The app the function belongs to."`
	Function  string         `json:"function" jsonschema:"The function's workload name."`
	Arguments map[string]any `json:"arguments,omitempty" jsonschema:"Keyword arguments for the function."`
}

type taskOutput struct {
	TaskID string              `json:"task_id"`
	Status apitypes.TaskStatus `json:"status"`
	// Result holds the value's raw JSON; typed any so its schema allows
	// every JSON value.
	Result  any          `json:"result,omitempty"`
	Failure *taskFailure `json:"failure,omitempty"`
}

type taskFailure struct {
	Kind      apitypes.FailureKind `json:"kind"`
	Message   string               `json:"message"`
	Type      string               `json:"type,omitempty"`
	Traceback string               `json:"traceback,omitempty"`
}

func taskOut(task apitypes.Task) taskOutput {
	out := taskOutput{TaskID: task.Id.String(), Status: task.Status}
	if f := task.Failure; f != nil {
		out.Failure = &taskFailure{Kind: f.Kind, Message: f.Message, Type: pick.Value(f.Type), Traceback: pick.Value(f.Traceback)}
	}
	return out
}

func (s *server) connectorCallFunction(ctx context.Context, in callFunctionInput) (taskOutput, error) {
	ws, err := s.connectorWorkspace(ctx, in.Workspace)
	if err != nil {
		return taskOutput{}, err
	}
	arguments := in.Arguments
	if arguments == nil {
		arguments = map[string]any{}
	}
	var invocation apitypes.Invocation
	target := workspacePath(ws, "/apps/%s/workloads/function/%s/invoke", in.App, in.Function)
	if err := s.operation(ctx, http.MethodPost, target, map[string]any{"kwargs": arguments}, &invocation); err != nil {
		return taskOutput{}, err
	}
	out := taskOut(invocation.Task)
	if invocation.Result != nil {
		out.Result = *invocation.Result
	}
	return out, nil
}

type getTaskInput struct {
	workspaceInput
	TaskID      string `json:"task_id" jsonschema:"The task's id."`
	WaitSeconds int    `json:"wait_seconds,omitempty" jsonschema:"Wait up to this many seconds, at most 60, for the task to finish."`
}

func (s *server) connectorGetTask(ctx context.Context, in getTaskInput) (taskOutput, error) {
	ws, err := s.connectorWorkspace(ctx, in.Workspace)
	if err != nil {
		return taskOutput{}, err
	}
	var task apitypes.Task
	target := workspacePath(ws, "/tasks/%s", in.TaskID) + "?wait_seconds=" + strconv.Itoa(in.WaitSeconds)
	if err := s.operation(ctx, http.MethodGet, target, nil, &task); err != nil {
		return taskOutput{}, err
	}
	out := taskOut(task)
	if task.Status != apitypes.TaskStatusSucceeded {
		return out, nil
	}
	var result apitypes.Payload
	if err := s.operation(ctx, http.MethodGet, workspacePath(ws, "/tasks/%s/result", in.TaskID), nil, &result); err != nil {
		return taskOutput{}, err
	}
	switch {
	case result.Value != nil:
		out.Result = *result.Value
	case result.Display != nil:
		out.Result = result.Display.Text
	}
	return out, nil
}

type sendRequestInput struct {
	workspaceInput
	App     string            `json:"app" jsonschema:"The app the workload belongs to."`
	Kind    string            `json:"kind" jsonschema:"The workload's kind: endpoint or asgi."`
	Name    string            `json:"name" jsonschema:"The workload's name."`
	Method  string            `json:"method,omitempty" jsonschema:"The HTTP method; GET when omitted."`
	Path    string            `json:"path,omitempty" jsonschema:"The path under the workload, such as /items/3."`
	Query   map[string]string `json:"query,omitempty" jsonschema:"Query parameters."`
	Headers map[string]string `json:"headers,omitempty" jsonschema:"Request headers."`
	Body    string            `json:"body,omitempty" jsonschema:"The request body as text; set a Content-Type header for JSON."`
}

type sendRequestOutput struct {
	Status      int    `json:"status"`
	ContentType string `json:"content_type,omitempty"`
	Body        string `json:"body"`
	Truncated   bool   `json:"truncated,omitempty"`
}

func (s *server) connectorSendRequest(ctx context.Context, in sendRequestInput) (sendRequestOutput, error) {
	ws, err := s.connectorWorkspace(ctx, in.Workspace)
	if err != nil {
		return sendRequestOutput{}, err
	}
	kind := apitypes.WorkloadKind(in.Kind)
	if kind != apitypes.WorkloadKindEndpoint && kind != apitypes.WorkloadKindAsgi {
		return sendRequestOutput{}, apitypes.Invalid("kind must be endpoint or asgi; call a function with call_function and open a pod at its URL")
	}
	query := url.Values{}
	for name, value := range in.Query {
		query.Set(name, value)
	}
	header := http.Header{}
	for name, value := range in.Headers {
		header.Set(name, value)
	}
	target := workspacePath(ws, "/apps/%s/workloads/%s/%s/invoke", in.App, in.Kind, in.Name)
	for _, segment := range strings.Split(strings.TrimPrefix(in.Path, "/"), "/") {
		target += "/" + url.PathEscape(segment)
	}
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	method := strings.ToUpper(in.Method)
	if method == "" {
		method = http.MethodGet
	}
	answer, err := s.serveInProcess(ctx, method, target, header, strings.NewReader(in.Body), maxRecordedBodyBytes)
	if err != nil {
		return sendRequestOutput{}, err
	}
	return sendRequestOutput{
		Status: answer.status, ContentType: answer.header.Get("Content-Type"),
		Body: strings.ToValidUTF8(answer.body.String(), "\uFFFD"), Truncated: answer.truncated,
	}, nil
}

type logsInput struct {
	workspaceInput
	TaskID string `json:"task_id,omitempty" jsonschema:"Read this task's logs instead of a workload's."`
	App    string `json:"app,omitempty" jsonschema:"The app the workload belongs to."`
	Kind   string `json:"kind,omitempty" jsonschema:"The workload's kind: function, endpoint, asgi, pod or sandbox."`
	Name   string `json:"name,omitempty" jsonschema:"The workload's name."`
	Lines  int    `json:"lines,omitempty" jsonschema:"How many of the latest lines to read; 100 when omitted."`
}

type logsOutput struct {
	Logs      string `json:"logs"`
	Truncated bool   `json:"truncated,omitempty"`
}

func (s *server) connectorLogs(ctx context.Context, in logsInput) (logsOutput, error) {
	ws, err := s.connectorWorkspace(ctx, in.Workspace)
	if err != nil {
		return logsOutput{}, err
	}
	target := workspacePath(ws, "/apps/%s/workloads/%s/%s/logs", in.App, in.Kind, in.Name)
	switch {
	case in.TaskID != "":
		target = workspacePath(ws, "/tasks/%s/logs", in.TaskID)
	case in.App == "" || in.Kind == "" || in.Name == "":
		return logsOutput{}, apitypes.Invalid("give task_id, or app, kind and name")
	}
	lines := in.Lines
	if lines <= 0 {
		lines = defaultConnectorLines
	}
	answer, err := s.serveInProcess(ctx, http.MethodGet, target+"?tail="+strconv.Itoa(lines), nil, nil, maxRecordedBodyBytes)
	if err != nil {
		return logsOutput{}, err
	}
	if err := answer.refusal(); err != nil {
		return logsOutput{}, err
	}
	var text strings.Builder
	decoder := json.NewDecoder(&answer.body)
	for {
		var entry apitypes.LogEntry
		err := decoder.Decode(&entry)
		if errors.Is(err, io.EOF) || err != nil && answer.truncated {
			break
		}
		if err != nil {
			return logsOutput{}, fmt.Errorf("decode log entry: %w", err)
		}
		text.WriteString(entry.Time.UTC().Format(time.TimeOnly) + " " + entry.Data)
		if !strings.HasSuffix(entry.Data, "\n") {
			text.WriteByte('\n')
		}
	}
	return logsOutput{Logs: text.String(), Truncated: answer.truncated}, nil
}

type deleteAppInput struct {
	workspaceInput
	App string `json:"app" jsonschema:"The app to delete."`
}

type deleteAppOutput struct {
	App   string            `json:"app"`
	State apitypes.AppState `json:"state"`
}

func (s *server) connectorDeleteApp(ctx context.Context, in deleteAppInput) (deleteAppOutput, error) {
	ws, err := s.connectorWorkspace(ctx, in.Workspace)
	if err != nil {
		return deleteAppOutput{}, err
	}
	var app apitypes.App
	if err := s.operation(ctx, http.MethodDelete, workspacePath(ws, "/apps/%s", in.App), nil, &app); err != nil {
		return deleteAppOutput{}, err
	}
	return deleteAppOutput{App: app.Name, State: app.State}, nil
}

type listTasksInput struct {
	workspaceInput
	App      string `json:"app,omitempty" jsonschema:"Only this app's tasks."`
	Function string `json:"function,omitempty" jsonschema:"Only this function's tasks; needs app."`
	Status   string `json:"status,omitempty" jsonschema:"Only tasks with this status, such as failed."`
	Cursor   string `json:"cursor,omitempty" jsonschema:"The next_cursor of the previous page."`
}

type listedTask struct {
	TaskID    string              `json:"task_id"`
	App       string              `json:"app"`
	Function  string              `json:"function"`
	Status    apitypes.TaskStatus `json:"status"`
	CreatedAt time.Time           `json:"created_at"`
}

type listTasksOutput struct {
	Tasks      []listedTask `json:"tasks"`
	NextCursor *string      `json:"next_cursor,omitempty"`
}

func (s *server) connectorListTasks(ctx context.Context, in listTasksInput) (listTasksOutput, error) {
	ws, err := s.connectorWorkspace(ctx, in.Workspace)
	if err != nil {
		return listTasksOutput{}, err
	}
	query := url.Values{"limit": {strconv.Itoa(connectorTaskPage)}}
	for name, value := range map[string]string{"app": in.App, "function": in.Function, "status": in.Status, "cursor": in.Cursor} {
		if value != "" {
			query.Set(name, value)
		}
	}
	var page apitypes.TaskPage
	if err := s.operation(ctx, http.MethodGet, workspacePath(ws, "/tasks")+"?"+query.Encode(), nil, &page); err != nil {
		return listTasksOutput{}, err
	}
	out := listTasksOutput{Tasks: make([]listedTask, len(page.Tasks)), NextCursor: page.NextCursor}
	for n, task := range page.Tasks {
		out.Tasks[n] = listedTask{TaskID: task.Id.String(), App: task.App, Function: task.Function, Status: task.Status, CreatedAt: task.CreatedAt}
	}
	return out, nil
}

type listSecretsInput struct {
	workspaceInput
	Cursor string `json:"cursor,omitempty" jsonschema:"The next_cursor of the previous page."`
}

type listSecretsOutput struct {
	Names      []string `json:"names"`
	NextCursor *string  `json:"next_cursor,omitempty"`
}

func (s *server) connectorListSecrets(ctx context.Context, in listSecretsInput) (listSecretsOutput, error) {
	ws, err := s.connectorWorkspace(ctx, in.Workspace)
	if err != nil {
		return listSecretsOutput{}, err
	}
	query := url.Values{}
	if in.Cursor != "" {
		query.Set("cursor", in.Cursor)
	}
	var page apitypes.SecretPage
	if err := s.operation(ctx, http.MethodGet, workspacePath(ws, "/secrets")+"?"+query.Encode(), nil, &page); err != nil {
		return listSecretsOutput{}, err
	}
	out := listSecretsOutput{Names: make([]string, len(page.Secrets)), NextCursor: page.NextCursor}
	for n, secret := range page.Secrets {
		out.Names[n] = secret.Name
	}
	return out, nil
}

type startSandboxInput struct {
	workspaceInput
	App         string `json:"app,omitempty" jsonschema:"The app the sandbox belongs to."`
	Name        string `json:"name,omitempty" jsonschema:"The sandbox's workload name."`
	ContainerID string `json:"container_id,omitempty" jsonschema:"Keep waiting for this container instead of starting one."`
}

type sandboxOutput struct {
	ContainerID string                  `json:"container_id"`
	State       apitypes.ContainerState `json:"state"`
	URL         *string                 `json:"url,omitempty"`
	Message     string                  `json:"message,omitempty"`
}

func (s *server) connectorStartSandbox(ctx context.Context, in startSandboxInput) (sandboxOutput, error) {
	ws, err := s.connectorWorkspace(ctx, in.Workspace)
	if err != nil {
		return sandboxOutput{}, err
	}
	container := in.ContainerID
	if container == "" {
		if in.App == "" || in.Name == "" {
			return sandboxOutput{}, apitypes.Invalid("give app and name, or container_id")
		}
		var detail apitypes.WorkloadDetail
		if err := s.operation(ctx, http.MethodGet, workspacePath(ws, "/apps/%s/workloads/sandbox/%s", in.App, in.Name), nil, &detail); err != nil {
			return sandboxOutput{}, err
		}
		var created apitypes.Instance
		request := apitypes.CreateInstanceRequest{ReleaseId: &detail.Release.Id}
		if err := s.operation(ctx, http.MethodPost, workspacePath(ws, "/instances"), request, &created); err != nil {
			return sandboxOutput{}, err
		}
		container = created.Id.String()
	}
	var ready apitypes.Instance
	target := workspacePath(ws, "/containers/%s/connect", container) + "?wait_seconds=" + strconv.Itoa(int(connectorWait/time.Second))
	err = s.operation(ctx, http.MethodPost, target, nil, &ready)
	var refusal *apitypes.Error
	if errors.As(err, &refusal) && refusal.Code == apitypes.Unavailable {
		return sandboxOutput{
			ContainerID: container, State: apitypes.ContainerStateStarting,
			Message: "The sandbox is still starting. Call start_sandbox again with this container_id to keep waiting.",
		}, nil
	}
	if err != nil {
		return sandboxOutput{}, err
	}
	return sandboxOutput{ContainerID: container, State: ready.State, URL: ready.Url}, nil
}

type containerInput struct {
	workspaceInput
	ContainerID string `json:"container_id" jsonschema:"The container start_sandbox returned."`
}

func (s *server) connectorStopSandbox(ctx context.Context, in containerInput) (sandboxOutput, error) {
	ws, err := s.connectorWorkspace(ctx, in.Workspace)
	if err != nil {
		return sandboxOutput{}, err
	}
	var stopped apitypes.Container
	if err := s.operation(ctx, http.MethodPost, workspacePath(ws, "/containers/%s/stop", in.ContainerID), nil, &stopped); err != nil {
		return sandboxOutput{}, err
	}
	return sandboxOutput{ContainerID: in.ContainerID, State: stopped.State}, nil
}

type runCommandInput struct {
	containerInput
	Command   string `json:"command,omitempty" jsonschema:"A shell command, run with sh -c."`
	Cwd       string `json:"cwd,omitempty" jsonschema:"The directory to run in; /workspace when omitted."`
	ProcessID string `json:"process_id,omitempty" jsonschema:"Keep waiting for this process instead of starting one."`
}

type runCommandOutput struct {
	ProcessID string `json:"process_id"`
	Running   bool   `json:"running"`
	ExitCode  *int   `json:"exit_code,omitempty"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated,omitempty"`
}

func (s *server) connectorRunCommand(ctx context.Context, in runCommandInput) (runCommandOutput, error) {
	ws, err := s.connectorWorkspace(ctx, in.Workspace)
	if err != nil {
		return runCommandOutput{}, err
	}
	processes := workspacePath(ws, "/containers/%s/processes", in.ContainerID)
	var process apitypes.Process
	switch {
	case in.ProcessID != "":
		process.ProcessId, process.Running = in.ProcessID, true
	case in.Command == "":
		return runCommandOutput{}, apitypes.Invalid("give command, or process_id")
	default:
		request := apitypes.ProcessRequest{Args: []string{"sh", "-c", in.Command}}
		if in.Cwd != "" {
			request.Cwd = &in.Cwd
		}
		if err := s.operation(ctx, http.MethodPost, processes, request, &process); err != nil {
			return runCommandOutput{}, err
		}
	}
	target := processes + "/" + url.PathEscape(process.ProcessId) + "?wait_seconds=" + strconv.Itoa(processWaitSeconds)
	for waited := 0; process.Running && waited < int(connectorWait/time.Second); waited += processWaitSeconds {
		if err := s.operation(ctx, http.MethodGet, target, nil, &process); err != nil {
			return runCommandOutput{}, err
		}
	}
	stdout, stdoutCut := lastText(process.Stdout)
	stderr, stderrCut := lastText(process.Stderr)
	return runCommandOutput{
		ProcessID: process.ProcessId, Running: process.Running, ExitCode: process.ExitCode, Stdout: stdout, Stderr: stderr,
		Truncated: stdoutCut || stderrCut || process.StdoutTruncated || process.StderrTruncated,
	}, nil
}

func lastText(text string) (string, bool) {
	text = strings.ToValidUTF8(text, "\uFFFD")
	if len(text) <= maxToolTextBytes {
		return text, false
	}
	return strings.ToValidUTF8(text[len(text)-maxToolTextBytes:], ""), true
}

type readFileInput struct {
	containerInput
	Path string `json:"path" jsonschema:"The file's path; a relative one is under /workspace."`
}

type readFileOutput struct {
	Content   string `json:"content"`
	Truncated bool   `json:"truncated,omitempty"`
}

func (s *server) connectorReadFile(ctx context.Context, in readFileInput) (readFileOutput, error) {
	ws, err := s.connectorWorkspace(ctx, in.Workspace)
	if err != nil {
		return readFileOutput{}, err
	}
	query := url.Values{"path": {in.Path}, "max_bytes": {strconv.Itoa(maxRecordedBodyBytes)}, "truncate": {"true"}}
	target := workspacePath(ws, "/containers/%s/files/content", in.ContainerID) + "?" + query.Encode()
	answer, err := s.serveInProcess(ctx, http.MethodGet, target, nil, nil, maxRecordedBodyBytes)
	if err != nil {
		return readFileOutput{}, err
	}
	if err := answer.refusal(); err != nil {
		return readFileOutput{}, err
	}
	return readFileOutput{
		Content:   strings.ToValidUTF8(answer.body.String(), "\uFFFD"),
		Truncated: answer.truncated || answer.header.Get("Lazycloud-Truncated") == "true",
	}, nil
}

type writeFileInput struct {
	containerInput
	Path    string `json:"path" jsonschema:"The file's path; a relative one is under /workspace."`
	Content string `json:"content" jsonschema:"The file's text."`
}

type writeFileOutput struct {
	Path string `json:"path"`
}

func (s *server) connectorWriteFile(ctx context.Context, in writeFileInput) (writeFileOutput, error) {
	ws, err := s.connectorWorkspace(ctx, in.Workspace)
	if err != nil {
		return writeFileOutput{}, err
	}
	target := workspacePath(ws, "/containers/%s/files/content", in.ContainerID) + "?" + url.Values{"path": {in.Path}}.Encode()
	header := http.Header{"Content-Type": {"application/octet-stream"}}
	answer, err := s.serveInProcess(ctx, http.MethodPut, target, header, strings.NewReader(in.Content), maxRecordedBodyBytes)
	if err != nil {
		return writeFileOutput{}, err
	}
	if err := answer.refusal(); err != nil {
		return writeFileOutput{}, err
	}
	return writeFileOutput{Path: in.Path}, nil
}
