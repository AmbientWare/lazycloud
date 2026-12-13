package images

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	"github.com/AmbientWare/lazycloud/internal/apitypes"

	"github.com/AmbientWare/lazycloud/internal/identity"
)

// RegisterFilesystem makes an image a host pushed from a container's
// filesystem at reference (repository@digest) an image of workspace, and
// starts the build with no steps that converts it; the image is ready once
// that build publishes. Its identity is the pushed digest, so registering it
// again returns the same id. python is the Python minor version of the
// container's release.
func (i *Images) RegisterFilesystem(ctx context.Context, workspace identity.WorkspaceID, reference, architecture, python string) (string, error) {
	sum := sha256.Sum256([]byte("filesystem\x00" + reference))
	if err := i.queries.DequeueReference(ctx, reference); err != nil {
		return "", fmt.Errorf("keep %s: %w", reference, err)
	}
	p := stepless(apitypes.Filesystem, sum[:], "# The filesystem of a sandbox container, published as one layer.\nFROM "+reference+"\n", python, architecture)
	r, err := i.build(ctx, workspace, p, false, builtAs(apitypes.Filesystem))
	if err != nil {
		return "", fmt.Errorf("register filesystem image: %w", err)
	}
	return r.Image.ID, nil
}

func builtAs(kind apitypes.ImageKind) buildKind {
	if kind == apitypes.Filesystem {
		return buildOwnMirror
	}
	return buildDefinition
}

// FilesystemRepository is where a host pushes a workspace's filesystem
// images.
func (i *Images) FilesystemRepository(workspace identity.WorkspaceID) string {
	return i.config.Registry + "/" + i.config.filesystemRepository(workspace)
}

// FilesystemTarget is FilesystemRepository, whether the registry speaks
// plain HTTP, and a login that may push there and nowhere else until
// deadline.
func (i *Images) FilesystemTarget(ctx context.Context, workspace identity.WorkspaceID, deadline time.Time) (repository string, insecure bool, auth *Auth, err error) {
	access := hostAccess{push: []string{i.config.filesystemRepository(workspace)}}
	if auth, err = i.login.host(ctx, access, deadline.Add(time.Minute)); err != nil {
		return "", false, nil, err
	}
	return i.FilesystemRepository(workspace), i.config.Insecure, auth, nil
}
