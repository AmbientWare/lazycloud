package images

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

type imageCursor struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
}

// List returns the images workspace built or published, newest first, and
// the cursor of the next page when more follow.
func (i *Images) List(ctx context.Context, workspace identity.WorkspaceID, cursor string, limit int) ([]Image, string, error) {
	size := database.PageSize[int32](limit)
	params := ListWorkspaceImagesParams{WorkspaceID: uuid.UUID(workspace), MaxRows: size + 1}
	if cursor != "" {
		var c imageCursor
		if err := apitypes.DecodeCursor(cursor, &c); err != nil {
			return nil, "", err
		}
		params.CursorAt, params.CursorID = &c.CreatedAt, &c.ID
	}
	rows, err := i.queries.ListWorkspaceImages(ctx, params)
	if err != nil {
		return nil, "", fmt.Errorf("list images: %w", err)
	}
	rows, more := database.Page(rows, size)
	out := make([]Image, len(rows))
	for n, row := range rows {
		out[n] = viewOf(WorkspaceImageRow(row))
	}
	next := ""
	if more {
		last := out[len(out)-1]
		next = apitypes.EncodeCursor(imageCursor{CreatedAt: last.CreatedAt, ID: last.ID})
	}
	return out, next, nil
}

// Delete ends workspace's hold on image id: the workspace no longer lists
// or deploys it, and resolving its definition again holds it anew. It is
// refused while the image is in use there: a build the workspace started
// is running, a release that can still start containers pins it, or a
// memory snapshot of one can still be restored.
//
// What the image stored for the workspace alone, its own builds and a
// published filesystem, goes to the layer sweep to delete from the registry;
// the sweep retires converted layers no other image uses. An image built
// once for every workspace that resolves its definition stays for the
// others, and the sweep takes its shared copy once nobody holds the image.
func (i *Images) Delete(ctx context.Context, workspace identity.WorkspaceID, id string) error {
	err := pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		q := i.queries.WithTx(tx)
		held, err := q.LockWorkspaceImage(ctx, LockWorkspaceImageParams{WorkspaceID: uuid.UUID(workspace), ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock image: %w", err)
		}
		build, err := q.WorkspaceBuilding(ctx, WorkspaceBuildingParams{ImageDigest: held.Digest, WorkspaceID: uuid.UUID(workspace)})
		if err == nil {
			return inUse("image %s is building; wait for build %s to finish before deleting the image", id, build)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read builds: %w", err)
		}
		holder, err := q.ImageHolder(ctx, ImageHolderParams{WorkspaceID: uuid.UUID(workspace), ID: id})
		if err == nil {
			return heldBy(id, holder)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read image holders: %w", err)
		}
		var mirrors [][]byte
		for _, reference := range []*string{held.Reference, held.SharedReference} {
			if reference != nil {
				mirrors = append(mirrors, mirrorOf(*reference, "", held.Architecture).digest)
			}
		}
		published, err := q.DropWorkspaceImages(ctx, DropWorkspaceImagesParams{WorkspaceID: uuid.UUID(workspace), ImageDigest: held.Digest, Mirrors: mirrors})
		if err != nil {
			return fmt.Errorf("drop image: %w", err)
		}
		if Kind(held.Kind) == KindFilesystem {
			source := dockerfileBase(held.Dockerfile)
			published = append(published, &source)
		}
		var stored []string
		for _, reference := range published {
			if reference != nil && i.config.storedFor(workspace, *reference) {
				stored = append(stored, *reference)
			}
		}
		if err := q.QueueReferenceDeletions(ctx, stored); err != nil {
			return fmt.Errorf("queue stored references: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("delete image %s: %w", id, err)
	}
	return nil
}

func inUse(format string, args ...any) error {
	return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf(format, args...)}
}

func heldBy(id string, h ImageHolderRow) error {
	switch {
	case h.ContainerID != "":
		return inUse("image %s is used by container %s; stop it before deleting the image", id, h.ContainerID)
	case h.SnapshotID != "":
		return inUse("image %s is held by memory snapshot %s of %s %s in app %s; delete the %s before deleting the image",
			id, h.SnapshotID, h.Kind, h.Workload, h.App, h.Kind)
	}
	return inUse("image %s is used by %s %s in app %s; deploy it with another image or delete it before deleting the image",
		id, h.Kind, h.Workload, h.App)
}

func (c Config) storedFor(workspace identity.WorkspaceID, reference string) bool {
	repository, ok := c.repositoryOf(reference)
	return ok && (repository == c.filesystemRepository(workspace) ||
		strings.HasPrefix(repository, c.Repository+"/workspace-images/"+uuid.UUID(workspace).String()+"/"))
}

// collectUnheld takes the shared registry copy from each published image
// that stayed unheld through the grace period: no workspace holds the
// image, no build of it runs, no held release pins it, nothing live runs
// the copy, and it was not published or started within the period before.
// The first sweep that sees an image unheld only starts its grace period,
// and logs it. A collected image builds again when a workspace next
// resolves its definition.
func (i *Images) collectUnheld(ctx context.Context, logger *slog.Logger) error {
	grace := layerGrace.Seconds()
	marked, err := i.queries.MarkUnheldImages(ctx, MarkUnheldImagesParams{GraceSeconds: grace})
	if err != nil {
		return fmt.Errorf("mark unheld images: %w", err)
	}
	if len(marked) > 0 {
		logger.InfoContext(ctx, "unheld images start their grace period", "count", len(marked), "images", marked, "grace", layerGrace.String())
	}
	unheld, err := i.queries.UnheldImages(ctx, UnheldImagesParams{GraceSeconds: grace, BatchSize: layerSweepBatch})
	if err != nil {
		return fmt.Errorf("read unheld images: %w", err)
	}
	for _, image := range unheld {
		reference, err := i.takeUnheld(ctx, image.Digest, grace)
		switch {
		case err != nil:
			logger.WarnContext(ctx, "collecting an unheld image failed", "image", image.ID, "error", err)
		case reference != "":
			logger.InfoContext(ctx, "queued an unheld image's shared registry copy for deletion", "image", image.ID, "reference", reference)
		}
	}
	return nil
}

// takeUnheld returns no reference when the image came to be held before it
// was locked.
func (i *Images) takeUnheld(ctx context.Context, digest []byte, grace float64) (string, error) {
	var reference string
	err := pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		q := i.queries.WithTx(tx)
		if _, err := q.LockImage(ctx, digest); err != nil {
			return fmt.Errorf("lock image: %w", err)
		}
		if _, err := q.MarkUnheldImages(ctx, MarkUnheldImagesParams{GraceSeconds: grace, Digest: digest}); err != nil {
			return fmt.Errorf("mark image: %w", err)
		}
		var err error
		reference, err = q.TakeUnheldReference(ctx, TakeUnheldReferenceParams{Digest: digest, GraceSeconds: grace})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("take shared reference: %w", err)
		}
		if err := q.QueueReferenceDeletions(ctx, []string{reference}); err != nil {
			return fmt.Errorf("queue shared reference: %w", err)
		}
		return nil
	})
	return reference, err
}

// deleteReferences deletes the queued references nothing live uses from the
// registry. Each is deleted with its queue row held, so a build that pushed
// the reference again either keeps it first or finds it gone when it reads
// the registry afterwards.
func (i *Images) deleteReferences(ctx context.Context, logger *slog.Logger) error {
	references, err := i.queries.ReferencesToDelete(ctx, layerSweepBatch)
	if err != nil {
		return fmt.Errorf("read references to delete: %w", err)
	}
	if len(references) > 0 {
		logger.InfoContext(ctx, "deleting queued image references from the registry", "count", len(references))
	}
	for _, reference := range references {
		err := pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
			claimed, err := i.queries.WithTx(tx).ClaimReferenceDeletion(ctx, reference)
			if err != nil {
				return fmt.Errorf("claim reference: %w", err)
			}
			if claimed == 0 {
				return nil
			}
			return i.deleteStored(ctx, reference)
		})
		if err != nil {
			logger.WarnContext(ctx, "deleting a queued image reference from the registry failed", "reference", reference, "error", err)
		}
	}
	return nil
}

// deleteStored deletes stored, a reference by digest or a whole repository,
// from the platform registry. What the registry no longer holds is deleted.
func (i *Images) deleteStored(ctx context.Context, stored string) error {
	ctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	path, _, digest := splitReference(strings.TrimPrefix(stored, i.config.Registry+"/"))
	switch {
	case i.login.ecr != nil && digest == "":
		return i.login.deleteRepository(ctx, path)
	case i.login.ecr != nil:
		return i.login.deleteImage(ctx, path, digest)
	}
	options := []name.Option{name.WeakValidation}
	if i.config.Insecure {
		options = append(options, name.Insecure)
	}
	access := []remote.Option{remote.WithContext(ctx), remote.WithAuth(i.config.Auth.authenticator()), remote.WithTransport(i.resolver.transport)}
	if digest != "" {
		parsed, err := name.NewDigest(stored, options...)
		if err != nil {
			return fmt.Errorf("image reference %q is invalid: %w", stored, err)
		}
		return deleteManifest(parsed, access)
	}
	repository, err := name.NewRepository(stored, options...)
	if err != nil {
		return fmt.Errorf("image repository %q is invalid: %w", stored, err)
	}
	// A registry lists a repository's manifests only by tag. The build cache
	// is tagged; images pushed by digest alone are queued by reference.
	tags, err := remote.List(repository, access...)
	if notInRegistry(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list the tags of %s: %w", stored, err)
	}
	for _, tag := range tags {
		head, err := remote.Head(repository.Tag(tag), access...)
		if notInRegistry(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read %s:%s: %w", stored, tag, err)
		}
		if err := deleteManifest(repository.Digest(head.Digest.String()), access); err != nil {
			return err
		}
	}
	return nil
}

func deleteManifest(reference name.Digest, access []remote.Option) error {
	if err := remote.Delete(reference, access...); err != nil && !notInRegistry(err) {
		return fmt.Errorf("delete %s from the registry: %w", reference, err)
	}
	return nil
}

func notInRegistry(err error) bool {
	var refused *transport.Error
	return errors.As(err, &refused) && refused.StatusCode == http.StatusNotFound
}
