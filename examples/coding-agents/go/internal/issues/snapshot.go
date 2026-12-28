package issues

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"coding-agents/internal/agent"
	"coding-agents/internal/github"
	"coding-agents/internal/settings"
)

// Snapshot is a filesystem image of the cloned repository with its dependencies
// installed.
type Snapshot struct {
	ImageID string `json:"image_id"`
	Commit  string `json:"commit"`
	Branch  string `json:"branch"`
}

// BuildSnapshot clones and sets up the repository in a sandbox, then saves its
// filesystem as an image.
//
// The token reaches git only through the clone's environment, so it is in no
// file of the image. /workspace is a mount and stays out of the image, so the
// clone lives in the agent's home.
func BuildSnapshot(ctx context.Context, instance *lazycloud.SandboxInstance, repository github.Repository) (Snapshot, error) {
	var snapshot Snapshot
	clone := agent.Command(agent.Home, "git", "clone", "--quiet", "--depth", "1", repository.URL(), agent.RepositoryDir)
	maps.Copy(clone.Env, repository.GitEnv())
	if _, err := agent.Run(ctx, instance, 15*time.Minute, clone); err != nil {
		return snapshot, err
	}
	setup := agent.Command(agent.RepositoryDir, "sh", "-c", settings.SetupCommand)
	if _, err := agent.Run(ctx, instance, 30*time.Minute, setup); err != nil {
		return snapshot, err
	}
	revision, err := agent.Run(ctx, instance, 30*time.Second,
		agent.Command(agent.RepositoryDir, "git", "rev-parse", "HEAD", "--abbrev-ref", "HEAD"))
	if err != nil {
		return snapshot, err
	}
	if _, err := fmt.Sscan(strings.TrimSpace(revision), &snapshot.Commit, &snapshot.Branch); err != nil {
		return snapshot, fmt.Errorf("read the revision from %q: %w", revision, err)
	}
	snapshot.ImageID, err = instance.CreateImage(ctx)
	return snapshot, err
}
