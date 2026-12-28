// Package images owns image identity, deduplication, build attempts and
// publication. An image is global and content-addressed; a workspace may use
// one after it resolved the image's definition itself. Builds run in
// execution containers placed by scheduling, so images has no scheduler and
// no container lifecycle of its own.
package images

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	// BuildTimeout bounds one build across its attempts.
	BuildTimeout     = time.Hour
	maxAttempts      = 2
	buildMemoryBytes = 8 << 30
	maxFailureBytes  = 64 << 10
	maxLogBytes      = 8 << 20
	maxLogLines      = 100_000
	recoveryBatch    = 100
)

var (
	// ErrNotFound means the workspace has not resolved the image or build.
	ErrNotFound error = &apitypes.Error{Code: apitypes.NotFound, Message: "not found"}
	// ErrNotReady means the image has not been published yet.
	ErrNotReady = errors.New("image is not ready")
	// ErrStaleBuild means the build already finished; its late outcome is
	// discarded.
	ErrStaleBuild = errors.New("the build already finished")
)

// Config locates the platform registry builds publish to and the managed
// base images.
type Config struct {
	// Registry is the platform registry host[:port].
	Registry string
	// Repository is the path under Registry for images and the build cache.
	Repository string
	// Insecure registries speak plain HTTP.
	Insecure bool
	// Auth logs in to Registry; nil reads and pushes anonymously.
	Auth *Auth
	// ECR, when set, logs in to Registry, an ECR registry, with tokens minted
	// from these AWS credentials instead of Auth.
	ECR *aws.Config
	// HostRole is the role ECR logins for hosts are minted from, each in a
	// session whose policy names the repositories of one command. It may
	// read and write every repository under Repository.
	HostRole string
	// ManagedBase is the image a definition without a base starts from;
	// {version} is replaced with its Python version.
	ManagedBase string
	// BuildCPU is what a build container reserves. Package installs,
	// bytecode compiles and layer compression scale with cores, and a build
	// lands only on a host with this much free.
	BuildCPU cpu.Millis
	// PlatformTransferBackoff is the wait before the first retry of a
	// platform image's registry read or store write, doubling after;
	// PlatformTransferBackoff in production.
	PlatformTransferBackoff time.Duration
}

// PlatformTransferBackoff is Config.PlatformTransferBackoff in production.
const PlatformTransferBackoff = time.Second

func (c Config) validate() error {
	if c.PlatformTransferBackoff <= 0 {
		return fmt.Errorf("images: the platform transfer backoff must be positive, not %s", c.PlatformTransferBackoff)
	}
	if c.ECR != nil && c.HostRole == "" {
		return errors.New("images: an ECR image registry needs LAZYCLOUD_IMAGE_REGISTRY_HOST_ROLE_ARN, the role host logins are scoped from")
	}
	return nil
}

func (c Config) imageRepository(digest []byte) string {
	return c.Repository + "/images/" + hex.EncodeToString(digest)
}

func (c Config) workspaceImageRepository(workspace uuid.UUID, digest []byte) string {
	return c.Repository + "/workspace-images/" + workspace.String() + "/" + hex.EncodeToString(digest)
}

func (c Config) cacheRepository(workspace uuid.UUID) string {
	return c.Repository + "/cache/" + workspace.String()
}

func (c Config) filesystemRepository(workspace identity.WorkspaceID) string {
	return c.Repository + "/filesystems/" + workspace.String()
}

func (c Config) platformNames() []name.Option {
	if c.Insecure {
		return []name.Option{name.Insecure}
	}
	return nil
}

func (c Config) repositoryOf(reference string) (string, bool) {
	path, ok := strings.CutPrefix(reference, c.Registry+"/")
	if !ok {
		return "", false
	}
	path, _, _ = splitReference(path)
	return path, strings.HasPrefix(path, c.Repository+"/")
}

type buildTarget struct {
	repository string
	scoped     bool
}

func (c Config) targetOf(platformHost bool, workspace uuid.UUID, digest []byte, forced bool) buildTarget {
	if forced || !platformHost {
		return buildTarget{repository: c.workspaceImageRepository(workspace, digest), scoped: true}
	}
	return buildTarget{repository: c.imageRepository(digest)}
}

type Images struct {
	pool      *pgxpool.Pool
	queries   *Queries
	execution *execution.Execution
	secrets   *secrets.Secrets
	storage   *storage.Storage
	resolver  *resolver
	config    Config
	login     *platformLogin
	transfer  *http.Client

	managedMu sync.Mutex
	managed   map[string]string
}

// NewImages returns the images owner, or the error of a config it cannot
// run with.
func NewImages(pool *pgxpool.Pool, exec *execution.Execution, vault *secrets.Secrets, store *storage.Storage, config Config) (*Images, error) {
	if err := config.validate(); err != nil {
		return nil, err
	}
	return &Images{
		pool: pool, queries: New(pool), execution: exec, secrets: vault, storage: store, resolver: newResolver(config.Registry), config: config,
		login: newPlatformLogin(config), transfer: &http.Client{}, managed: map[string]string{},
	}, nil
}

type Image struct {
	ID            string
	Kind          apitypes.ImageKind
	PythonVersion *string
	Architecture  string
	// Reference is the pullable reference by digest once published, as the
	// workspace that read the image sees it.
	Reference       *string
	globalReference *string
	unconverted     *string
	digest          []byte
	CreatedAt       time.Time
	// ReadyAt is when Reference was last published.
	ReadyAt *time.Time
}

type BuildStatus string

const (
	BuildBuilding  BuildStatus = "building"
	BuildSucceeded BuildStatus = "succeeded"
	BuildFailed    BuildStatus = "failed"
)

type BuildPhase string

const (
	PhaseQueued   BuildPhase = "queued"
	PhaseStarting BuildPhase = "starting"
	PhaseBuilding BuildPhase = "building"
	PhaseFinished BuildPhase = "finished"
)

type Build struct {
	ID          uuid.UUID
	ImageID     string
	Status      BuildStatus
	Phase       BuildPhase
	Attempt     int
	Failure     string
	CreatedAt   time.Time
	FinishedAt  *time.Time
	traceparent string
}

// Resolution is an image and the build that runs for it, if any.
type Resolution struct {
	Image Image
	Build *Build
}

type prepared struct {
	kind           apitypes.ImageKind
	spec           spec
	dockerfile     string
	digest         []byte
	id             string
	auth           map[string]Auth
	secretVersions map[string]string
}

func (i *Images) prepare(ctx context.Context, workspace identity.WorkspaceID, def apitypes.ImageDefinition) (prepared, error) {
	s, err := validate(def)
	if err != nil {
		return prepared{}, err
	}
	if s.context != nil {
		ok, err := i.queries.SourceRegistered(ctx, SourceRegisteredParams{WorkspaceID: uuid.UUID(workspace), Sha256: s.context})
		if err != nil {
			return prepared{}, fmt.Errorf("read build context: %w", err)
		}
		if !ok {
			return prepared{}, apitypes.Invalid("context %s is not uploaded to this workspace", hex.EncodeToString(s.context))
		}
	}
	base := s.baseReference(i.config.ManagedBase)
	baseHost, err := registryHost(base)
	if err != nil {
		return prepared{}, err
	}
	var given map[string]string
	if def.BaseImageCredentials != nil {
		given = *def.BaseImageCredentials
	}
	baseAuth, err := registryAuth(ctx, baseHost, given, exchangeECR)
	if err != nil {
		return prepared{}, err
	}
	out := prepared{kind: apitypes.Built, auth: map[string]Auth{}, secretVersions: map[string]string{}}
	if baseAuth != nil {
		out.auth[baseHost] = *baseAuth
	}
	for _, name := range s.secrets {
		secret, err := i.secrets.Get(ctx, workspace, name)
		var missing *secrets.NotFoundError
		if errors.As(err, &missing) {
			return prepared{}, apitypes.Invalid("secret %s does not exist in this workspace", name)
		}
		if err != nil {
			return prepared{}, fmt.Errorf("read build secret: %w", err)
		}
		out.secretVersions[name] = secret.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	if len(out.secretVersions) > 0 {
		versions, err := json.Marshal(out.secretVersions)
		if err != nil {
			return prepared{}, fmt.Errorf("encode secret versions: %w", err)
		}
		sum := sha256.Sum256(versions)
		s.secretVersionsKey = hex.EncodeToString(sum[:16])
	}
	managed := ""
	if s.managed() {
		managed = base
	}
	pin := func(ref string) (string, error) {
		host, err := registryHost(ref)
		if err != nil {
			return "", err
		}
		if slices.Contains(platformimages.Builds(), ref) {
			return ref, nil
		}
		if ref != managed {
			if host == i.config.Registry {
				return "", apitypes.Invalid("%s is in the platform registry; use a built image by its ID", ref)
			}
			if err := checkRegistryHost(host); err != nil {
				return "", err
			}
		}
		var auth *Auth
		if host == baseHost {
			auth = baseAuth
		}
		pinned, err := i.pin(ctx, ref, host, auth)
		if err != nil || ref != managed {
			return pinned, err
		}
		return untagged(pinned), nil
	}
	if out.dockerfile, err = s.render(i.config.ManagedBase, pin); err != nil {
		return prepared{}, err
	}
	out.spec = s
	out.digest = imageDigest(out.dockerfile, s.architecture, s.context, s.inputs(workspace, out.secretVersions))
	out.id = imageID(out.digest)
	return out, nil
}

func (i *Images) pin(ctx context.Context, ref, host string, auth *Auth) (string, error) {
	login, insecure, err := i.registryLogin(ctx, host)
	if err != nil {
		return "", err
	}
	if host == i.config.Registry {
		auth = login
	}
	return i.resolver.pin(ctx, ref, auth, insecure)
}

func (i *Images) registryLogin(ctx context.Context, host string) (*Auth, bool, error) {
	if host != i.config.Registry {
		return nil, false, nil
	}
	auth, err := i.login.auth(ctx)
	return auth, i.config.Insecure, err
}

func (i *Images) layersOf(ctx context.Context, reference, architecture string) ([]registryLayer, error) {
	host, err := registryHost(reference)
	if err != nil {
		return nil, err
	}
	auth, insecure, err := i.registryLogin(ctx, host)
	if err != nil {
		return nil, err
	}
	return i.resolver.layers(ctx, reference, auth, insecure, architecture)
}

// Resolve computes def's image and grants workspace access to it. It never
// starts a build.
func (i *Images) Resolve(ctx context.Context, workspace identity.WorkspaceID, def apitypes.ImageDefinition) (Resolution, error) {
	p, err := i.prepare(ctx, workspace, def)
	if err != nil {
		return Resolution{}, err
	}
	var out Resolution
	err = pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		q := i.queries.WithTx(tx)
		image, err := i.upsert(ctx, q, workspace, p)
		if err != nil {
			return err
		}
		out.Image = image
		out.Build, err = i.activeBuild(ctx, q, image, workspace, false)
		return err
	})
	if err != nil {
		return Resolution{}, fmt.Errorf("resolve image: %w", err)
	}
	return out, nil
}

// Build resolves def and starts a build unless the image is ready, or joins
// the build already running for it. force builds a published image again for
// workspace alone: the result replaces the image for that workspace, and
// other workspaces keep the published one.
func (i *Images) Build(ctx context.Context, workspace identity.WorkspaceID, def apitypes.ImageDefinition, force bool) (Resolution, error) {
	p, err := i.prepare(ctx, workspace, def)
	if err != nil {
		return Resolution{}, err
	}
	return i.build(ctx, workspace, p, force, buildDefinition)
}

type buildKind string

const (
	buildDefinition   buildKind = "definition"
	buildSharedMirror buildKind = "shared_mirror"
	buildOwnMirror    buildKind = "own_mirror"
)

func (i *Images) buildsAlone(ctx context.Context, q *Queries, workspace identity.WorkspaceID, image Image, force bool, kind buildKind) (bool, error) {
	if force && image.globalReference != nil {
		return true, nil
	}
	switch kind {
	case buildSharedMirror:
		return false, nil
	case buildOwnMirror:
		return true, nil
	case buildDefinition:
	}
	customer, err := q.WorkspaceOnCustomerHosts(ctx, uuid.UUID(workspace))
	if err != nil {
		return false, fmt.Errorf("read workspace hosts: %w", err)
	}
	return customer, nil
}

func (i *Images) activeBuild(ctx context.Context, q *Queries, image Image, workspace identity.WorkspaceID, alone bool) (*Build, error) {
	row, err := q.ActiveBuild(ctx, ActiveBuildParams{ImageDigest: image.digest, Forced: alone, WorkspaceID: uuid.UUID(workspace)})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // No build runs.
	}
	if err != nil {
		return nil, fmt.Errorf("read active build: %w", err)
	}
	b, err := i.buildOut(ctx, q, row.ID, image.ID, row.State, row.Failure, row.CreatedAt, row.FinishedAt)
	b.traceparent = pick.Value(row.Traceparent)
	return &b, err
}

func (i *Images) build(ctx context.Context, workspace identity.WorkspaceID, p prepared, force bool, kind buildKind) (Resolution, error) {
	var auth []byte
	var err error
	if len(p.auth) > 0 {
		if auth, err = json.Marshal(p.auth); err != nil { //nolint:gosec // The build needs the password.
			return Resolution{}, fmt.Errorf("encode registry logins: %w", err)
		}
	}
	var out Resolution
	reconvert := false
	err = pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		q := i.queries.WithTx(tx)
		image, err := i.upsert(ctx, q, workspace, p)
		if err != nil {
			return err
		}
		out = Resolution{Image: image}
		if !force && image.Reference != nil {
			return nil
		}
		if !force && kind == buildDefinition && image.unconverted != nil {
			reconvert = true
			return nil
		}
		alone, err := i.buildsAlone(ctx, q, workspace, image, force, kind)
		if err != nil {
			return err
		}
		if out.Build, err = i.activeBuild(ctx, q, image, workspace, alone); err != nil || out.Build != nil {
			return err
		}
		row, err := q.InsertBuild(ctx, InsertBuildParams{
			ImageDigest: p.digest, WorkspaceID: uuid.UUID(workspace), Forced: alone, Mirror: kind == buildSharedMirror, ContextSha256: p.spec.context,
			RegistryAuth: auth, TimeoutSeconds: BuildTimeout.Seconds(), Traceparent: telemetry.StoredTraceParent(ctx),
		})
		if err != nil {
			return fmt.Errorf("insert build: %w", err)
		}
		if kind == buildSharedMirror {
			_, err = i.execution.CreatePlatformBuildContainer(ctx, tx, workspace, row.ID, i.config.BuildCPU, buildMemoryBytes)
		} else {
			_, err = i.execution.CreateBuildContainer(ctx, tx, workspace, row.ID, i.config.BuildCPU, buildMemoryBytes, p.spec.gpu)
		}
		if err != nil {
			return err
		}
		if err := database.Notify(ctx, tx, database.ChannelImageBuild, row.ID.String()); err != nil {
			return err
		}
		out.Build = &Build{
			ID: row.ID, ImageID: image.ID, Status: BuildBuilding, Phase: PhaseQueued, Attempt: 1, CreatedAt: row.CreatedAt,
			traceparent: telemetry.TraceParentOf(ctx),
		}
		return nil
	})
	if err != nil {
		return Resolution{}, fmt.Errorf("build image: %w", err)
	}
	if reconvert {
		return i.Prepare(ctx, workspace, p.id)
	}
	return out, nil
}

func (i *Images) upsert(ctx context.Context, q *Queries, workspace identity.WorkspaceID, p prepared) (Image, error) {
	versions, err := json.Marshal(p.secretVersions)
	if err != nil {
		return Image{}, fmt.Errorf("encode secret versions: %w", err)
	}
	id, err := q.InsertImage(ctx, InsertImageParams{
		Digest: p.digest, ID: p.id, Dockerfile: p.dockerfile, PythonVersion: p.spec.python,
		Architecture: p.spec.architecture, BuildSecrets: versions, BuildGpu: p.spec.gpu,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		var row LockImageRow
		row, err = q.LockImage(ctx, p.digest)
		id = row.ID
	}
	if err != nil {
		return Image{}, fmt.Errorf("upsert image: %w", err)
	}
	if err := q.GrantImage(ctx, GrantImageParams{WorkspaceID: uuid.UUID(workspace), ImageDigest: p.digest, Kind: string(p.kind)}); err != nil {
		return Image{}, fmt.Errorf("grant image: %w", err)
	}
	return i.workspaceImage(ctx, q, workspace, id)
}

func (i *Images) workspaceImage(ctx context.Context, q *Queries, workspace identity.WorkspaceID, id string) (Image, error) {
	row, err := q.WorkspaceImage(ctx, WorkspaceImageParams{WorkspaceID: uuid.UUID(workspace), ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return Image{}, apitypes.Missing(ErrNotFound, "image %s", id)
	}
	if err != nil {
		return Image{}, fmt.Errorf("read image: %w", err)
	}
	return viewOf(row), nil
}

func viewOf(row WorkspaceImageView) Image {
	image := Image{
		ID: row.ID, Kind: apitypes.ImageKind(row.Kind), PythonVersion: row.PythonVersion, Architecture: row.Architecture, digest: row.Digest,
		Reference: row.Reference, globalReference: row.GlobalReference, CreatedAt: row.CreatedAt, ReadyAt: row.ReadyAt,
	}
	if !row.Converted {
		image.unconverted, image.Reference, image.ReadyAt = row.Reference, nil, nil
	}
	if !row.GlobalConverted {
		image.globalReference = nil
	}
	return image
}

// Get returns an image the workspace resolved, as that workspace sees it.
func (i *Images) Get(ctx context.Context, workspace identity.WorkspaceID, id string) (Image, error) {
	return i.workspaceImage(ctx, i.queries, workspace, id)
}

// BuildSecrets names the workspace secrets image id was built with, which
// its layers may hold.
func (i *Images) BuildSecrets(ctx context.Context, workspace identity.WorkspaceID, id string) ([]string, error) {
	names, err := i.queries.WorkspaceImageBuildSecrets(ctx, WorkspaceImageBuildSecretsParams{WorkspaceID: uuid.UUID(workspace), ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apitypes.Missing(ErrNotFound, "image %s", id)
	}
	if err != nil {
		return nil, fmt.Errorf("read image build secrets: %w", err)
	}
	return names, nil
}

func (i *Images) Deployable(ctx context.Context, workspace identity.WorkspaceID, id string, python *apitypes.ImageSpecPythonVersion) (string, error) {
	image, err := i.Get(ctx, workspace, id)
	if err != nil {
		return "", err
	}
	switch {
	case python != nil && image.PythonVersion == nil:
		return "", apitypes.Invalid("image %s has no Python, not %s", id, *python)
	case python != nil && minorVersion(*image.PythonVersion) != string(*python):
		return "", apitypes.Invalid("image %s has Python %s, not %s", id, *image.PythonVersion, *python)
	}
	if image.Reference != nil {
		return *image.Reference, nil
	}
	if image.unconverted == nil {
		return "", ErrNotReady
	}
	if err := i.convertReference(ctx, workspace, image.PythonVersion, image.Architecture, *image.unconverted); err != nil {
		return "", err
	}
	return *image.unconverted, nil
}

type Pull struct {
	Reference string
	// Auth logs in to the platform registry; nil for other registries,
	// which are public.
	Auth       *Auth
	Platform   string
	Filesystem bool
}

func (i *Images) pull(ctx context.Context, reference, architecture string, window time.Duration) (Pull, error) {
	pull := Pull{Reference: reference, Platform: "linux/" + architecture}
	if !strings.HasPrefix(reference, i.config.Registry+"/") {
		return pull, nil
	}
	repository, ok := i.config.repositoryOf(reference)
	if !ok {
		return Pull{}, fmt.Errorf("image %s is outside the platform's workload repositories", reference)
	}
	auth, err := i.login.host(ctx, hostAccess{pull: []string{repository}}, time.Now().Add(window))
	if err != nil {
		return Pull{}, err
	}
	pull.Auth = auth
	return pull, nil
}

func (i *Images) buildOut(ctx context.Context, q *Queries, id uuid.UUID, imageID, state string, failure *string, created time.Time, finished *time.Time) (Build, error) {
	b := Build{ID: id, ImageID: imageID, Status: BuildStatus(state), Failure: pick.Value(failure), CreatedAt: created, FinishedAt: finished}
	phase, err := q.BuildPhase(ctx, &id)
	if err != nil {
		return Build{}, fmt.Errorf("read build phase: %w", err)
	}
	b.Attempt = int(phase.Attempts)
	switch {
	case b.Status != BuildBuilding:
		b.Phase = PhaseFinished
	case phase.ContainerState == string(execution.ContainerStarting):
		b.Phase = PhaseStarting
	case phase.ContainerState == string(execution.ContainerReady), phase.ContainerState == string(execution.ContainerDraining):
		b.Phase = PhaseBuilding
	default:
		b.Phase = PhaseQueued
	}
	return b, nil
}

// GetBuild reads a build of an image the workspace resolved, waiting up to
// wait for it to finish.
func (i *Images) GetBuild(ctx context.Context, listener *database.Listener, workspace identity.WorkspaceID, id uuid.UUID, wait time.Duration) (Build, error) {
	var wake <-chan struct{}
	if wait > 0 {
		var cancel func()
		wake, cancel = listener.Subscribe(database.ChannelImageBuild, id.String())
		defer cancel()
	}
	deadline := time.Now().Add(wait)
	for {
		row, err := i.queries.WorkspaceBuild(ctx, WorkspaceBuildParams{WorkspaceID: uuid.UUID(workspace), ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return Build{}, apitypes.Missing(ErrNotFound, "image build %s", id)
		}
		if err != nil {
			return Build{}, fmt.Errorf("read build: %w", err)
		}
		build, err := i.buildOut(ctx, i.queries, row.ID, row.ImageID, row.State, row.Failure, row.CreatedAt, row.FinishedAt)
		if err != nil {
			return Build{}, err
		}
		remaining := time.Until(deadline)
		if build.Status != BuildBuilding || remaining <= 0 {
			return build, nil
		}
		timer := time.NewTimer(remaining)
		select {
		case <-wake:
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return build, nil
		}
		timer.Stop()
	}
}

type LogEntry struct {
	ID      int64
	Attempt int
	Data    string
	Time    time.Time
}

// StreamLogs emits the build's output after the cursor in batches. With
// follow it keeps going until the build finishes, and emits an empty batch
// after heartbeat without output.
func (i *Images) StreamLogs(ctx context.Context, listener *database.Listener, workspace identity.WorkspaceID, id uuid.UUID, after int64, follow bool, heartbeat time.Duration, emit func([]LogEntry) error) error {
	finished := func(ctx context.Context) (bool, error) {
		build, err := i.queries.WorkspaceBuild(ctx, WorkspaceBuildParams{WorkspaceID: uuid.UUID(workspace), ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, apitypes.Missing(ErrNotFound, "image build %s", id)
		}
		if err != nil {
			return false, fmt.Errorf("read build: %w", err)
		}
		return BuildStatus(build.State) != BuildBuilding, nil
	}
	if _, err := finished(ctx); err != nil {
		return err
	}
	return execution.IDOrderedLines[LogEntry]{
		Channel: database.ChannelImageBuildLog, FinishedOn: database.ChannelImageBuild, Key: id, Finished: finished,
		After: func(ctx context.Context, after int64) ([]LogEntry, error) {
			rows, err := i.queries.BuildLogsAfter(ctx, BuildLogsAfterParams{BuildID: id, After: after, MaxEntries: execution.LogPage})
			batch := make([]LogEntry, len(rows))
			for n, row := range rows {
				batch[n] = LogEntry{ID: row.ID, Attempt: int(row.Attempt), Data: row.Data, Time: row.LoggedAt}
			}
			return batch, err
		},
		ID: func(entry LogEntry) int64 { return entry.ID },
	}.Stream(ctx, listener, execution.LogQuery{After: after, Follow: follow, Heartbeat: heartbeat}, emit)
}

type BuildCommand struct {
	Build      uuid.UUID
	Attempt    int
	Dockerfile string
	Workspace  identity.WorkspaceID
	// CacheWorkspace is Workspace when the image is that workspace's alone,
	// and its builds on a host may share a local cache; nil otherwise.
	CacheWorkspace *identity.WorkspaceID
	Context        []byte
	Platform       string
	PushRepository string
	CacheRef       string
	Insecure       bool
	// Auth holds logins by registry host, the platform registry included.
	Auth     map[string]Auth
	Deadline time.Time
	// Secrets are the values of the build's secrets by name, current when
	// the build starts.
	Secrets map[string]string
	GPUs    int
}

func buildGPUs(gpu string) int {
	if gpu == "" {
		return 0
	}
	return 1
}

// BuildCommandOf returns the command for a build container starting on
// host. A build whose secret was deleted since it was requested fails, and
// ErrStaleBuild says so.
func (i *Images) BuildCommandOf(ctx context.Context, host compute.HostID, start execution.BuildStart) (BuildCommand, error) {
	row, err := i.queries.BuildToStart(ctx, BuildToStartParams{ID: start.Build, Host: uuid.UUID(host)})
	if err != nil {
		return BuildCommand{}, fmt.Errorf("read build %s: %w", start.Build, err)
	}
	var versions map[string]string
	if err := json.Unmarshal(row.BuildSecrets, &versions); err != nil {
		return BuildCommand{}, fmt.Errorf("decode build secrets: %w", err)
	}
	values, err := i.secrets.Resolve(ctx, identity.WorkspaceID(row.WorkspaceID), slices.Sorted(maps.Keys(versions)))
	var missing *secrets.NotFoundError
	if errors.As(err, &missing) {
		reason := fmt.Sprintf("secret %s was deleted before the build started", missing.Name)
		return BuildCommand{}, i.refuseBuild(ctx, start.Build, row.Digest, buildEnd{failure: reason, stop: true})
	}
	if err != nil {
		return BuildCommand{}, fmt.Errorf("read build secrets: %w", err)
	}
	auth := map[string]Auth{}
	if len(row.RegistryAuth) > 0 {
		if err := json.Unmarshal(row.RegistryAuth, &auth); err != nil {
			return BuildCommand{}, fmt.Errorf("decode registry logins: %w", err)
		}
	}
	dockerfile, copies, err := i.fromPlatformRegistry(ctx, row.Dockerfile, row.Architecture)
	var unconvertible *ConversionError
	if errors.As(err, &unconvertible) {
		return BuildCommand{}, i.refuseBuild(ctx, start.Build, row.Digest, buildEnd{failure: "the platform has no copy of an image it builds with: " + unconvertible.Reason, transient: true, stop: true})
	}
	if err != nil {
		return BuildCommand{}, err
	}
	base := dockerfileBase(row.Dockerfile)
	target := i.config.targetOf(row.PlatformHost, row.WorkspaceID, row.Digest, row.Forced)
	image := target.repository
	cache := i.config.cacheRepository(row.WorkspaceID)
	access := hostAccess{push: []string{image, cache}}
	for _, reference := range append(copies, base) {
		if repository, _ := i.config.repositoryOf(reference); repository != "" {
			access.pull = append(access.pull, repository)
		}
	}
	platform, err := i.login.host(ctx, access, row.DeadlineAt.Add(time.Minute))
	if err != nil {
		return BuildCommand{}, err
	}
	if platform != nil {
		auth[i.config.Registry] = *platform
	}
	command := BuildCommand{
		Build: start.Build, Attempt: start.Attempt, Dockerfile: dockerfile,
		Context: row.ContextSha256, Workspace: identity.WorkspaceID(row.WorkspaceID),
		Platform:       "linux/" + row.Architecture,
		PushRepository: i.config.Registry + "/" + image,
		CacheRef:       i.config.Registry + "/" + cache + ":" + workspaceBaseCacheTag(row.WorkspaceID, row.Architecture, base),
		Insecure:       i.config.Insecure, Auth: auth, Deadline: row.DeadlineAt,
		Secrets: values, GPUs: buildGPUs(row.BuildGpu),
	}
	if target.scoped {
		command.CacheWorkspace = &command.Workspace
	}
	return command, nil
}

func (i *Images) refuseBuild(ctx context.Context, build uuid.UUID, digest []byte, end buildEnd) error {
	if err := i.failBuild(ctx, build, digest, end); err != nil && !errors.Is(err, ErrStaleBuild) {
		return err
	}
	return ErrStaleBuild
}

func workspaceBaseCacheTag(workspace uuid.UUID, architecture, base string) string {
	sum := sha256.Sum256([]byte(workspace.String() + "\n" + architecture + "\n" + base))
	return hex.EncodeToString(sum[:16])
}

func (i *Images) BuildResources() (cpuMillis cpu.Millis, memoryBytes, memoryLimitBytes int64) {
	return i.config.BuildCPU, buildMemoryBytes, buildMemoryBytes
}

// BuildOutcome is what a build attempt produced: a pushed manifest digest or
// a failure. With the digest come the layers the host converted since an
// earlier completion named them, and those it uploaded to the URLs one
// returned.
type BuildOutcome struct {
	Digest  string
	Failure string
	// Transient says the failure is not the image's: a store or registry
	// stayed unreachable.
	Transient bool
	Converted []ConvertedLayer
	Uploaded  []UploadedLayer
}

// CompleteBuild records the outcome a host reports for its build container.
// A pushed image is read from the registry and published once every layer
// has a converted pair. Until then CompleteBuild returns the layers to
// convert, and the host reports the digest again with them converted.
func (i *Images) CompleteBuild(ctx context.Context, host compute.HostID, container execution.ContainerID, outcome BuildOutcome) ([]LayerUpload, error) {
	build, attempt, err := i.execution.LiveBuildContainer(ctx, host, container)
	if err != nil {
		return nil, err
	}
	started, err := i.queries.BuildToStart(ctx, BuildToStartParams{ID: build, Host: uuid.UUID(host)})
	if err != nil {
		return nil, fmt.Errorf("read build: %w", err)
	}
	fail := func(reason string, transient bool) error {
		if err := i.failBuild(ctx, build, started.Digest, buildEnd{failure: reason, transient: transient}); err != nil {
			return err
		}
		return i.endUploads(ctx, uuid.UUID(container))
	}
	if outcome.Transient && attempt < maxAttempts {
		return nil, i.endUploads(ctx, uuid.UUID(container))
	}
	if outcome.Failure != "" {
		return nil, fail(outcome.Failure, outcome.Transient)
	}
	if imagefs.Digest(outcome.Digest).Check() != nil {
		return nil, apitypes.Invalid("digest %q is not sha256:<hex>", outcome.Digest)
	}
	target := i.config.targetOf(started.PlatformHost, started.WorkspaceID, started.Digest, started.Forced)
	pushed := publication{
		reference: i.config.Registry + "/" + target.repository + "@" + outcome.Digest,
		owner:     uuid.UUID(container), deadline: started.DeadlineAt,
	}
	if target.scoped {
		pushed.scope = &started.WorkspaceID
	}
	if err := i.queries.DequeueReference(ctx, pushed.reference); err != nil {
		return nil, fmt.Errorf("keep pushed image: %w", err)
	}
	pushed.layers, err = i.layersOf(ctx, pushed.reference, started.Architecture)
	var rejected *apitypes.Error
	if errors.As(err, &rejected) && rejected.Code == apitypes.InvalidRequest {
		return nil, fail(rejected.Message, false)
	}
	if err != nil {
		return nil, fmt.Errorf("check pushed image: %w", err)
	}
	converted, failure, err := i.checkConversions(ctx, pushed, outcome.Uploaded)
	if err != nil {
		return nil, err
	}
	if failure != "" {
		return nil, fail(failure, false)
	}
	var offered []offer
	err = i.endBuild(ctx, build, started.Digest, func(_ pgx.Tx, q *Queries, row LockBuildRow) (*buildEnd, error) {
		var failure string
		var err error
		offered, failure, err = i.recordLayers(ctx, q, pushed, converted, outcome.Converted)
		switch {
		case err != nil || len(offered) > 0:
			return nil, err
		case failure != "":
			return &buildEnd{failure: failure}, nil
		}
		if target.scoped {
			err = q.PublishWorkspaceImage(ctx, PublishWorkspaceImageParams{
				WorkspaceID: row.WorkspaceID, ImageDigest: started.Digest, Reference: pushed.reference,
			})
		} else {
			err = q.PublishImage(ctx, PublishImageParams{Digest: started.Digest, Reference: &pushed.reference})
		}
		if err != nil {
			return nil, fmt.Errorf("publish image: %w", err)
		}
		return &buildEnd{}, nil
	})
	if err != nil {
		return nil, err
	}
	if len(offered) == 0 {
		return nil, i.endUploads(ctx, uuid.UUID(container))
	}
	return i.presignUploads(ctx, offered)
}

type buildEnd struct {
	failure         string
	transient, stop bool
}

func (i *Images) failBuild(ctx context.Context, build uuid.UUID, digest []byte, end buildEnd) error {
	return i.endBuild(ctx, build, digest, func(pgx.Tx, *Queries, LockBuildRow) (*buildEnd, error) { return &end, nil })
}

func (i *Images) endBuild(ctx context.Context, build uuid.UUID, digest []byte, fn func(pgx.Tx, *Queries, LockBuildRow) (*buildEnd, error)) error {
	var row LockBuildRow
	var end *buildEnd
	err := pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		q := i.queries.WithTx(tx)
		var err error
		if row, err = lockImageThenBuild(ctx, q, digest, build); err != nil {
			return err
		}
		if BuildStatus(row.State) != BuildBuilding {
			return ErrStaleBuild
		}
		if end, err = fn(tx, q, row); err != nil || end == nil {
			return err
		}
		if end.stop {
			if err := i.execution.StopBuildContainers(ctx, tx, build); err != nil {
				return err
			}
		}
		if end.failure == "" {
			err = q.SucceedBuild(ctx, build)
		} else {
			err = q.FailBuild(ctx, FailBuildParams{ID: build, Failure: database.TruncateTail(end.failure, maxFailureBytes), Transient: end.transient})
		}
		if err != nil {
			return fmt.Errorf("end build: %w", err)
		}
		return database.Notify(ctx, tx, database.ChannelImageBuild, build.String())
	})
	if err != nil {
		return fmt.Errorf("build %s: %w", build, err)
	}
	if end != nil {
		traceBuild(ctx, row, end.failure)
	}
	return nil
}

func lockImageThenBuild(ctx context.Context, q *Queries, digest []byte, build uuid.UUID) (LockBuildRow, error) {
	if _, err := q.LockImage(ctx, digest); err != nil {
		return LockBuildRow{}, fmt.Errorf("lock image: %w", err)
	}
	row, err := q.LockBuild(ctx, build)
	if err != nil {
		return LockBuildRow{}, fmt.Errorf("lock build: %w", err)
	}
	return row, nil
}

type LogLine struct {
	Data string
	Time time.Time
}

func (i *Images) AppendLogs(ctx context.Context, host compute.HostID, container execution.ContainerID, lines []LogLine) error {
	if len(lines) == 0 {
		return nil
	}
	build, attempt, err := i.execution.LiveBuildContainer(ctx, host, container)
	if err != nil {
		return err
	}
	if err := pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		q := i.queries.WithTx(tx)
		row, err := q.LockBuild(ctx, build)
		if err != nil {
			return fmt.Errorf("lock build: %w", err)
		}
		keep, size := 0, int64(0)
		for _, line := range lines {
			if row.LogBytes+size+int64(len(line.Data)) > maxLogBytes || int(row.LogLines)+keep >= maxLogLines {
				break
			}
			keep++
			size += int64(len(line.Data))
		}
		if int(row.LogLines) > maxLogLines {
			return nil
		}
		kept := lines[:keep]
		count := CountBuildLogsParams{ID: build, Bytes: size, Lines: int32(keep)}
		if keep < len(lines) {
			kept = append(slices.Clone(kept), LogLine{
				Data: fmt.Sprintf("build output truncated: an attempt keeps at most %d lines and %d MiB", maxLogLines, maxLogBytes>>20),
				Time: time.Now(),
			})
			count.Bytes, count.Lines = size, int32(maxLogLines+1)-row.LogLines
		}
		if err := q.CountBuildLogs(ctx, count); err != nil {
			return fmt.Errorf("count build logs: %w", err)
		}
		return insertLogs(ctx, tx, q, build, attempt, kept)
	}); err != nil {
		return fmt.Errorf("append build logs: %w", err)
	}
	return nil
}

func insertLogs(ctx context.Context, tx pgx.Tx, q *Queries, build uuid.UUID, attempt int, lines []LogLine) error {
	data := make([]string, len(lines))
	times := make([]time.Time, len(lines))
	for n, l := range lines {
		data[n], times[n] = l.Data, l.Time
	}
	if err := q.InsertBuildLogs(ctx, InsertBuildLogsParams{
		BuildID: build, Attempt: arith.ClampInt32(attempt), Data: data, LoggedAt: times,
	}); err != nil {
		return fmt.Errorf("insert build logs: %w", err)
	}
	return database.Notify(ctx, tx, database.ChannelImageBuildLog, build.String())
}

// Recover settles builds whose container stopped without an outcome or that
// ran past their deadline. A lost container gets one successor; the second
// loss, or the deadline, fails the build. Each build commits on its own.
func (i *Images) Recover(ctx context.Context, logger *slog.Logger) error {
	params := BuildsToRecoverParams{BatchSize: recoveryBatch}
	for {
		rows, err := i.queries.BuildsToRecover(ctx, params)
		if err != nil {
			return fmt.Errorf("list builds to recover: %w", err)
		}
		for _, row := range rows {
			err := i.recoverBuild(ctx, row.ID, row.ImageDigest)
			switch {
			case err == nil, errors.Is(err, ErrStaleBuild):
			case ctx.Err() != nil:
				return fmt.Errorf("recover build: %w", err)
			default:
				logger.ErrorContext(ctx, "recover build", "build_id", row.ID, "error", err)
			}
		}
		if len(rows) < recoveryBatch {
			return nil
		}
		params.AfterID = rows[len(rows)-1].ID
	}
}

func (i *Images) recoverBuild(ctx context.Context, id uuid.UUID, digest []byte) error {
	return i.endBuild(ctx, id, digest, func(tx pgx.Tx, q *Queries, build LockBuildRow) (*buildEnd, error) {
		containers, err := i.execution.BuildContainers(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		fail := func(reason string, transient bool) (*buildEnd, error) {
			return &buildEnd{failure: reason, transient: transient, stop: true}, nil
		}
		if time.Now().After(build.DeadlineAt) {
			onlyWaitedForCapacity := !slices.ContainsFunc(containers, func(c execution.BuildContainer) bool { return c.Host != nil })
			return fail(fmt.Sprintf("the build did not finish within %s", BuildTimeout), onlyWaitedForCapacity)
		}
		if len(containers) == 0 {
			return fail("the build has no container", true)
		}
		last := containers[len(containers)-1]
		if last.State != execution.ContainerStopped {
			return nil, nil
		}
		reason := fmt.Sprintf("build container stopped (%s)", last.StopReason)
		if last.ExitMessage != "" {
			reason += ": " + last.ExitMessage
		}
		if len(containers) >= maxAttempts {
			return fail(reason, false)
		}
		if err := insertLogs(ctx, tx, q, id, len(containers), []LogLine{{Data: reason + "; retrying", Time: time.Now()}}); err != nil {
			return nil, err
		}
		if err := q.ResetBuildLogCount(ctx, id); err != nil {
			return nil, fmt.Errorf("reset build log count: %w", err)
		}
		ctx := telemetry.WithTraceParent(ctx, pick.Value(build.Traceparent))
		workspace := identity.WorkspaceID(build.WorkspaceID)
		if build.Mirror {
			_, err = i.execution.CreatePlatformBuildContainer(ctx, tx, workspace, id, i.config.BuildCPU, buildMemoryBytes)
		} else {
			gpu, gpuErr := q.ImageBuildGPU(ctx, digest)
			if gpuErr != nil {
				return nil, fmt.Errorf("read build GPU: %w", gpuErr)
			}
			_, err = i.execution.CreateBuildContainer(ctx, tx, workspace, id, i.config.BuildCPU, buildMemoryBytes, gpu)
		}
		code := apitypes.CodeOf(err)
		if code == apitypes.PaymentRequired || code == apitypes.LimitReached || code == apitypes.Unsupported {
			return fail(reason+"; "+err.Error(), false)
		}
		if code == apitypes.Unavailable {
			return fail(reason+"; "+err.Error(), true)
		}
		return nil, err
	})
}
