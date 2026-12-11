package compute

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// AgentRelease is a published agent version with its archive digest per
// architecture.
type AgentRelease struct {
	Version string
	// SHA256 maps amd64 and arm64 to the archive's hex digest.
	SHA256 map[string]string
	// RolloutPercent is the share of updatable hosts, by host id, that move
	// to the release while it is the target; zero publishes it to none.
	RolloutPercent int
	// Build digests the archives' contents but their VERSION file: hosts and
	// reserves on a release of the target's build need no update.
	Build string
}

const (
	updateWindow = 5 * time.Minute
	updateRetry  = 10 * time.Minute
)

func releaseOf(version string, amd64, arm64 *string, rollout int32, build *string) AgentRelease {
	r := AgentRelease{Version: version, SHA256: map[string]string{}, RolloutPercent: int(rollout), Build: pick.Value(build)}
	if amd64 != nil {
		r.SHA256["amd64"] = *amd64
	}
	if arm64 != nil {
		r.SHA256["arm64"] = *arm64
	}
	return r
}

// ReleaseBuild digests the release archives of each architecture, gzipped
// tars, over every member's name, mode and contents but hostproto.ReleaseVersionFile.
func ReleaseBuild(archives map[string]io.Reader) (string, error) {
	h := sha256.New()
	for _, arch := range slices.Sorted(maps.Keys(archives)) {
		gz, err := gzip.NewReader(archives[arch])
		if err != nil {
			return "", fmt.Errorf("read the %s archive: %w", arch, err)
		}
		r := tar.NewReader(gz)
		for {
			header, err := r.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return "", fmt.Errorf("read the %s archive: %w", arch, err)
			}
			if header.Name == hostproto.ReleaseVersionFile {
				continue
			}
			_, _ = fmt.Fprintf(h, "%s %s %o %d\n", arch, header.Name, header.Mode, header.Size) // A hash never fails a write.
			if _, err := io.CopyN(h, r, header.Size); err != nil {
				return "", fmt.Errorf("read %s from the %s archive: %w", header.Name, arch, err)
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// PublishAgentRelease records a release and makes it the target every
// updatable agent moves to. A version is immutable: republishing it with
// other digests is a conflict. Joining hosts the new target finds on the
// release they should run enter service.
func (c *Compute) PublishAgentRelease(ctx context.Context, release AgentRelease) error {
	digest := func(arch string) *string {
		if d, ok := release.SHA256[arch]; ok {
			return &d
		}
		return nil
	}
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		n, err := q.UpsertAgentRelease(ctx, UpsertAgentReleaseParams{
			Version: release.Version, Sha256Amd64: digest("amd64"), Sha256Arm64: digest("arm64"),
			RolloutPercent: arith.ClampInt32(release.RolloutPercent),
			Build:          pick.NilIfZero(release.Build),
		})
		if err != nil {
			return fmt.Errorf("insert release: %w", err)
		}
		if n == 0 {
			return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf("agent release %s was published with other digests", release.Version)}
		}
		if err := q.ClearTargetRelease(ctx, release.Version); err != nil {
			return fmt.Errorf("clear target release: %w", err)
		}
		if _, err := q.SetTargetRelease(ctx, release.Version); err != nil {
			return fmt.Errorf("set target release: %w", err)
		}
		return c.enterAndNotify(ctx, tx, nil)
	})
	if err != nil {
		return fmt.Errorf("publish agent release: %w", err)
	}
	return nil
}

func (c *Compute) enterAndNotify(ctx context.Context, tx pgx.Tx, host *uuid.UUID) error {
	entered, err := c.enterService(ctx, c.queries.WithTx(tx), host)
	if err != nil {
		return err
	}
	for _, id := range entered {
		if err := notifyMachines(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// TargetRelease returns the release agents move to, or ErrNotFound.
func (c *Compute) TargetRelease(ctx context.Context) (AgentRelease, error) {
	row, err := c.queries.TargetRelease(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentRelease{}, ErrNotFound
	}
	if err != nil {
		return AgentRelease{}, fmt.Errorf("read target release: %w", err)
	}
	return releaseOf(row.Version, row.Sha256Amd64, row.Sha256Arm64, row.RolloutPercent, row.Build), nil
}

// Release returns a published release, or ErrNotFound.
func (c *Compute) Release(ctx context.Context, version string) (AgentRelease, error) {
	row, err := c.queries.AgentRelease(ctx, version)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentRelease{}, ErrNotFound
	}
	if err != nil {
		return AgentRelease{}, fmt.Errorf("read release: %w", err)
	}
	return releaseOf(row.Version, row.Sha256Amd64, row.Sha256Arm64, row.RolloutPercent, row.Build), nil
}

// AgentUpdate is the release a host should install.
type AgentUpdate struct {
	Version string
	URL     string
	SHA256  string
}

// OfferUpdate returns the update to send host now, or nil, and opens its
// update window. The update is the target release when, by the agent's
// last Hello, it can update itself, runs another release, did not roll back
// from the target, the rollout reaches it and an archive exists for its
// architecture. Until the window passes the host is not lost while it
// restarts into the release. An agent that has not moved by then failed to
// install it. A ready host takes work throughout, has updateWindow, and is
// offered the update once more after updateRetry or as soon as it opens a
// new session. A joining host first enters service if enterService says so;
// otherwise it has joinUpdateWindow and is offered again when that passes.
func (c *Compute) OfferUpdate(ctx context.Context, host HostID) (*AgentUpdate, error) {
	var update *AgentUpdate
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		if err := c.enterAndNotify(ctx, tx, new(uuid.UUID(host))); err != nil {
			return err
		}
		row, err := c.queries.WithTx(tx).OfferAgentUpdate(ctx, OfferAgentUpdateParams{
			ID: uuid.UUID(host), WindowSeconds: updateWindow.Seconds(), RetrySeconds: updateRetry.Seconds(),
			JoinWindowSeconds: c.joinUpdateWindow().Seconds(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		update = &AgentUpdate{
			Version: row.Version,
			URL:     fmt.Sprintf("%s/install/agent/%s/linux/%s", c.config.InstallURL, row.Version, row.Architecture),
			SHA256:  row.Sha256,
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("offer agent update: %w", err)
	}
	return update, nil
}
