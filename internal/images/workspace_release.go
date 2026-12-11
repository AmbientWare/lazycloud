package images

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// ReleaseWorkspace prepares the builds of a workspace that identity marked
// deleting: running builds fail and their containers stop, and finished
// builds pass to another workspace that resolved the same image. Repeating
// it is harmless.
func (i *Images) ReleaseWorkspace(ctx context.Context, workspace identity.WorkspaceID) error {
	running, err := i.queries.BuildingWorkspaceBuilds(ctx, uuid.UUID(workspace))
	if err != nil {
		return fmt.Errorf("list running builds: %w", err)
	}
	for _, build := range running {
		end := buildEnd{failure: "the workspace that started the build was deleted", stop: true}
		if err := i.failBuild(ctx, build.ID, build.ImageDigest, end); err != nil && !errors.Is(err, ErrStaleBuild) {
			return err
		}
	}
	if err := i.queries.HandOffWorkspaceBuilds(ctx, uuid.UUID(workspace)); err != nil {
		return fmt.Errorf("hand off builds: %w", err)
	}
	return nil
}

// DeleteWorkspaceImages hands the layer sweep everything the registry
// stores for workspace alone: its build cache, its own builds, the
// filesystems it published and the mirrors made there, each by reference
// and as the repository that holds it. The caller has stopped the
// workspace's containers, so nothing pushes there again, and calls it
// before the workspace's rows go. Repeating it is harmless.
func (i *Images) DeleteWorkspaceImages(ctx context.Context, workspace identity.WorkspaceID) error {
	copies, err := i.queries.WorkspaceCopies(ctx, uuid.UUID(workspace))
	if err != nil {
		return fmt.Errorf("list workspace images: %w", err)
	}
	stored := []string{
		i.config.Registry + "/" + i.config.cacheRepository(uuid.UUID(workspace)),
		i.config.Registry + "/" + i.config.filesystemRepository(workspace),
	}
	for _, held := range copies {
		references := []string{pick.Value(held.Reference)}
		if Kind(held.Kind) == KindFilesystem {
			references = append(references, dockerfileBase(held.Dockerfile))
		}
		for _, reference := range references {
			if i.config.storedFor(workspace, reference) {
				repository, _, _ := strings.Cut(reference, "@")
				stored = append(stored, reference, repository)
			}
		}
	}
	slices.Sort(stored)
	if err := i.queries.QueueReferenceDeletions(ctx, slices.Compact(stored)); err != nil {
		return fmt.Errorf("queue workspace images: %w", err)
	}
	return nil
}
