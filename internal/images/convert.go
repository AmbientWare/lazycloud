package images

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

const conversionRetry = time.Minute

// BuildWaitError means a start or deploy needs an image whose mirror build
// is under way. The build announces each change on database.ChannelImageBuild
// with its id. It is also ErrNotReady. Traceparent is the build's trace.
type BuildWaitError struct {
	Build       uuid.UUID
	Traceparent string
}

func (e *BuildWaitError) Error() string {
	return "the image is converting in build " + e.Build.String()
}

func (e *BuildWaitError) Unwrap() error { return ErrNotReady }

// ConversionError means the image cannot be converted: its content cannot,
// such as a layer of a media type conversion cannot read.
type ConversionError struct{ Reason string }

func (e *ConversionError) Error() string { return "the image cannot be converted: " + e.Reason }

// Prepare makes image id of workspace ready to deploy. An image ready
// returns no build. A stored reference without layer rows starts or joins
// its mirror build, and an image building returns that build; the build
// is the workspace's to follow. A mirror that cannot be built is a
// ConversionError; an image with neither is ErrNotReady.
func (i *Images) Prepare(ctx context.Context, workspace identity.WorkspaceID, id string) (Resolution, error) {
	image, err := i.Get(ctx, workspace, id)
	if err != nil || image.Reference != nil {
		return Resolution{Image: image}, err
	}
	if image.unconverted == nil {
		alone, err := i.buildsAlone(ctx, i.queries, workspace, image, false, builtAs(image.Kind))
		if err != nil {
			return Resolution{}, err
		}
		build, err := i.activeBuild(ctx, i.queries, image, workspace, alone)
		if err != nil {
			return Resolution{}, err
		}
		if build == nil {
			return Resolution{}, ErrNotReady
		}
		return Resolution{Image: image, Build: build}, nil
	}
	err = i.convertReference(ctx, workspace, image.PythonVersion, image.Architecture, *image.unconverted)
	var waiting *BuildWaitError
	if errors.As(err, &waiting) {
		build, err := i.GetBuild(ctx, nil, workspace, waiting.Build, 0)
		if err != nil {
			return Resolution{}, err
		}
		return Resolution{Image: image, Build: &build}, nil
	}
	if err != nil {
		return Resolution{}, err
	}
	image, err = i.Get(ctx, workspace, id)
	return Resolution{Image: image}, err
}

// ArchitectureError means an image is built for another architecture than
// the host that was to run it.
type ArchitectureError struct{ Image, Host string }

func (e *ArchitectureError) Error() string {
	return fmt.Sprintf("the image is built for %s and its machine is %s; deploy again with an image built for %s", e.Image, e.Host, e.Host)
}

// CheckRuns refuses image id on a host of another architecture, which would
// pull the image and fail to start it. Deploying refuses an image on a
// machine of another architecture; this catches the machine that joined, or
// joined again, after the deploy.
func (i *Images) CheckRuns(ctx context.Context, host compute.HostID, id string) error {
	row, err := i.queries.ImageAndHostArchitecture(ctx, ImageAndHostArchitectureParams{ID: id, Host: uuid.UUID(host)})
	if err != nil {
		return fmt.Errorf("read image %s and its host: %w", id, err)
	}
	if row.Image != row.Host {
		return &ArchitectureError{Image: row.Image, Host: row.Host}
	}
	return nil
}

// ConvertedPull is how a container of workspace pulls reference, the image
// a release pinned when it deployed image id, once it is converted. A
// reference without layer rows gets them from a mirror build, a build with
// no steps that copies exactly that image into the platform registry and
// converts it: on a platform host for every workspace, or for a
// workspace's own image where its builds run, for it alone. Every start
// waits on the one build with a BuildWaitError until it publishes.
func (i *Images) ConvertedPull(ctx context.Context, workspace identity.WorkspaceID, id, reference string) (Pull, error) {
	image, err := i.queries.ImageOf(ctx, ImageOfParams{ID: id, Reference: reference, WorkspaceID: uuid.UUID(workspace)})
	if err != nil {
		return Pull{}, fmt.Errorf("read image %s: %w", id, err)
	}
	if !image.Converted {
		if err := i.convertReference(ctx, workspace, image.PythonVersion, image.Architecture, reference); err != nil {
			return Pull{}, err
		}
	}
	pull, err := i.pull(ctx, reference, image.Architecture, pullWindow)
	pull.Filesystem = image.Filesystem
	return pull, err
}

func (i *Images) convertReference(ctx context.Context, workspace identity.WorkspaceID, python *string, architecture, reference string) error {
	if imagefs.Digest(digestOf(reference)).Check() != nil {
		return &ConversionError{Reason: reference + " is not pinned by digest"}
	}
	p := mirrorOf(reference, python, architecture)
	kind := buildSharedMirror
	if repository, platform := i.config.repositoryOf(reference); platform && !strings.HasPrefix(repository, i.config.Repository+"/images/") {
		kind = buildOwnMirror
	}
	mirror, err := i.buildOrWait(ctx, workspace, p, kind)
	if err != nil {
		return err
	}
	return i.adoptLayers(ctx, workspace, kind, reference, architecture, *mirror.Reference)
}

func imageID(digest []byte) string { return "img_" + hex.EncodeToString(digest)[:24] }

func mirrorOf(reference string, python *string, architecture string) prepared {
	dockerfile := "FROM " + reference + "\n"
	return stepless(apitypes.Mirror, imageDigest(dockerfile, architecture, nil, buildInputs{}), dockerfile, python, architecture)
}

func stepless(kind apitypes.ImageKind, digest []byte, dockerfile string, python *string, architecture string) prepared {
	return prepared{
		kind: kind, spec: spec{python: python, architecture: architecture}, dockerfile: dockerfile, digest: digest,
		id: imageID(digest), secretVersions: map[string]string{},
	}
}

func digestOf(reference string) string {
	_, digest, _ := strings.Cut(reference, "@")
	return digest
}

func (i *Images) adoptLayers(ctx context.Context, workspace identity.WorkspaceID, kind buildKind, reference, architecture, mirror string) error {
	layers, err := i.layersOf(ctx, reference, architecture)
	var rejected *apitypes.Error
	if errors.As(err, &rejected) && rejected.Code == apitypes.InvalidRequest {
		return &ConversionError{Reason: rejected.Message}
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", reference, err)
	}
	err = pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		q := i.queries.WithTx(tx)
		converted, err := q.ReferenceLayers(ctx, mirror)
		if err != nil {
			return fmt.Errorf("read image layers: %w", err)
		}
		if len(converted) == 0 {
			return fmt.Errorf("%s: %w", mirror, ErrNotConverted)
		}
		if len(layers) != len(converted) {
			return &ConversionError{Reason: fmt.Sprintf("%s has %d layers, its mirror %d", reference, len(layers), len(converted))}
		}
		ids := make([]uuid.UUID, len(layers))
		for n, l := range converted {
			if l.WorkspaceID != nil && (kind != buildOwnMirror || *l.WorkspaceID != uuid.UUID(workspace)) {
				return &ConversionError{Reason: "the mirror of " + reference + " holds layers of one workspace alone"}
			}
			if layers[n].blob != l.BlobDigest || layers[n].diffID != l.DiffID {
				return &ConversionError{Reason: fmt.Sprintf("layer %d of %s differs from its mirror", n, reference)}
			}
			ids[n] = l.ID
		}
		return q.RecordReference(ctx, RecordReferenceParams{Reference: reference, LayerIds: ids})
	})
	if err != nil {
		return fmt.Errorf("adopt the layers of %s: %w", mirror, err)
	}
	return nil
}

// PlatformWaitError means a start needs a platform image, such as the
// managed Python image, that the server has not converted for the host's
// architecture yet. ConvertPlatformImage converts it, and its outcome is
// announced under PlatformConverted. It is also ErrNotReady. Traceparent is
// the trace of the conversion last claimed, if any.
type PlatformWaitError struct{ Reference, Architecture, Traceparent string }

func (e *PlatformWaitError) Error() string {
	return "the image " + e.Reference + " is converting for " + e.Architecture
}

func (e *PlatformWaitError) Unwrap() error { return ErrNotReady }

// ManagedPull is how a container on host with no image of its own pulls
// the platform's image for python: the template Config.ManagedBase names,
// pinned once and converted by the server like the agent's platform
// images. Hosts pull the copy in the platform registry, never the
// template's registry.
func (i *Images) ManagedPull(ctx context.Context, host compute.HostID, python string) (Pull, error) {
	source, err := i.ManagedSource(ctx, python)
	if err != nil {
		return Pull{}, err
	}
	return i.PlatformImagePull(ctx, host, source)
}

// ManagedSource is the template's image for python by digest: pinned the
// first time any server asks, and the same image from then on until the
// template changes. It names no tag, so a release whose base is unchanged
// converts nothing again.
func (i *Images) ManagedSource(ctx context.Context, python string) (string, error) {
	if !apitypes.ImageSpecPythonVersion(python).Valid() {
		return "", &ConversionError{Reason: fmt.Sprintf("Python %q has no managed image", python)}
	}
	i.managedMu.Lock()
	source, ok := i.managed[python]
	i.managedMu.Unlock()
	if ok {
		return source, nil
	}
	source, err := i.recordManagedSource(ctx, python)
	if err != nil {
		return "", err
	}
	i.managedMu.Lock()
	i.managed[python] = source
	i.managedMu.Unlock()
	return source, nil
}

func (i *Images) recordManagedSource(ctx context.Context, python string) (string, error) {
	key := ManagedSourceParams{PythonVersion: python, Template: i.config.ManagedBase}
	source, err := i.queries.ManagedSource(ctx, key)
	if err == nil {
		return source, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("read managed image: %w", err)
	}
	ref := strings.ReplaceAll(i.config.ManagedBase, "{version}", python)
	host, err := registryHost(ref)
	if err != nil {
		return "", err
	}
	pinned, err := i.pin(ctx, ref, host, nil)
	if err != nil {
		return "", err
	}
	source, err = i.queries.RecordManagedSource(ctx, RecordManagedSourceParams{PythonVersion: python, Template: i.config.ManagedBase, Source: untagged(pinned)})
	if errors.Is(err, pgx.ErrNoRows) {
		source, err = i.queries.ManagedSource(ctx, key)
	}
	if err != nil {
		return "", fmt.Errorf("record managed image: %w", err)
	}
	return source, nil
}

func (i *Images) buildOrWait(ctx context.Context, workspace identity.WorkspaceID, p prepared, kind buildKind) (Image, error) {
	latest, err := i.queries.LatestBuild(ctx, p.digest)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return Image{}, fmt.Errorf("read latest build: %w", err)
	case BuildStatus(latest.State) == BuildBuilding:
		return Image{}, &BuildWaitError{Build: latest.ID, Traceparent: pick.Value(latest.Traceparent)}
	case BuildStatus(latest.State) == BuildFailed && !latest.FailureTransient &&
		latest.FinishedAt != nil && time.Since(*latest.FinishedAt) < conversionRetry:
		reason := "its build failed"
		if latest.Failure != nil {
			reason = *latest.Failure
		}
		return Image{}, &ConversionError{Reason: reason}
	}
	r, err := i.build(ctx, workspace, p, false, kind)
	if code := apitypes.CodeOf(err); code == apitypes.PaymentRequired || code == apitypes.LimitReached {
		return Image{}, &ConversionError{Reason: err.Error()}
	} else if code == apitypes.Unavailable {
		return Image{}, fmt.Errorf("%w: %w", ErrNotReady, err)
	}
	if err != nil {
		return Image{}, err
	}
	if r.Image.Reference != nil {
		return r.Image, nil
	}
	if r.Build == nil {
		return Image{}, fmt.Errorf("image %s is neither published nor building", r.Image.ID)
	}
	return Image{}, &BuildWaitError{Build: r.Build.ID, Traceparent: r.Build.traceparent}
}
