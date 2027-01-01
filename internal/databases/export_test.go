package databases

import "github.com/AmbientWare/lazycloud/internal/apitypes"

const (
	UnconvertedExit = unconvertedExit

	postgresBefore = "docker.io/library/postgres:18.7-trixie@sha256:6ffe8a1f493d046f17c6ba72238347d9b9c63bf90d1dd385ecee394942eaf8bc"
	valkeyBefore   = "ghcr.io/valkey-io/valkey:8.1@sha256:0000000000000000000000000000000000000000000000000000000000000000"
)

func WithOlderImages() EngineImages {
	images := pinnedImages()
	images[apitypes.Postgres] = append(images[apitypes.Postgres], postgresBefore)
	images[apitypes.Valkey] = append(images[apitypes.Valkey], valkeyBefore)
	return images
}

func WithoutNewestImages() EngineImages {
	return EngineImages{apitypes.Postgres: {postgresBefore}, apitypes.Valkey: {valkeyBefore}}
}
