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
// others.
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

func (i *Images) deleteReferences(ctx context.Context, logger *slog.Logger) error {
	references, err := i.queries.ReferencesToDelete(ctx, layerSweepBatch)
	if err != nil {
		return fmt.Errorf("read references to delete: %w", err)
	}
	gone := make([]string, 0, len(references))
	for _, reference := range references {
		if err := i.deleteStored(ctx, reference); err != nil {
			logger.WarnContext(ctx, "deleting a deleted image from the registry failed", "reference", reference, "error", err)
			continue
		}
		gone = append(gone, reference)
	}
	if err := i.queries.ForgetReferenceDeletions(ctx, gone); err != nil {
		return fmt.Errorf("forget deleted references: %w", err)
	}
	return nil
}

func (i *Images) deleteStored(ctx context.Context, reference string) error {
	ctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	if i.login.ecr != nil {
		repository, _, digest := splitReference(strings.TrimPrefix(reference, i.config.Registry+"/"))
		return i.login.deleteImage(ctx, repository, digest)
	}
	options := []name.Option{name.WeakValidation}
	if i.config.Insecure {
		options = append(options, name.Insecure)
	}
	parsed, err := name.NewDigest(reference, options...)
	if err != nil {
		return fmt.Errorf("image reference %q is invalid: %w", reference, err)
	}
	err = remote.Delete(parsed, remote.WithContext(ctx), remote.WithAuth(i.config.Auth.authenticator()), remote.WithTransport(i.resolver.transport))
	var refused *transport.Error
	if err == nil || errors.As(err, &refused) && refused.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("delete %s from the registry: %w", reference, err)
}
