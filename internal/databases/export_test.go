package databases

import "github.com/AmbientWare/lazycloud/internal/apitypes"

const (
	UnconvertedExit = unconvertedExit

	// postgresBefore is the major version before the one new databases run.
	postgresBefore = "docker.io/library/postgres:18.7-trixie@sha256:6ffe8a1f493d046f17c6ba72238347d9b9c63bf90d1dd385ecee394942eaf8bc"
	valkeyBefore   = "ghcr.io/valkey-io/valkey:8.1@sha256:0000000000000000000000000000000000000000000000000000000000000000"
)

// WithOlderImages offers the version before each engine's too: the platform
// runs one until the next is out, and an upgrade needs two.
func WithOlderImages() EngineImages {
	images := pinnedImages()
	images[apitypes.Postgres] = append(images[apitypes.Postgres], postgresBefore)
	images[apitypes.Valkey] = append(images[apitypes.Valkey], valkeyBefore)
	return images
}
