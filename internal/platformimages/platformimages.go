// Package platformimages names the images the platform runs by its own
// choice. Agents run the image builder and the volume mount image outside
// any workload and name them at session open; the server converts them, as
// it does the managed Python images, but no other image an agent names.
// Database engines run as workloads on the hosts that get a database.
package platformimages

import (
	"slices"
	"strconv"
	"strings"
)

const (
	// Builder runs image builds.
	Builder = "docker.io/moby/buildkit:v0.33.1-rootless@sha256:f8a833b2de9d68e27f0815e4a737abdfaf8a2e4c615650557df11025101557b4"
	// Mount runs volume mount containers, network holders and network
	// policy helpers; GeeseFS needs only sh, cat, mkdir and umount beside
	// it.
	Mount = "docker.io/library/busybox:1.37.0@sha256:bdf57e528e45e4433820e045b29b4597825a1c9e38353532d90a01445013f82e"

	UV         = "ghcr.io/astral-sh/uv:0.11.32@sha256:df4cae8f3a96d175e2e5f992e597550000edbe78fdc2594d5cd8de1a217f504c"
	Micromamba = "docker.io/mambaorg/micromamba:2.9.0@sha256:e0a99b0f17a759e14c2f967dc0ca2d3a3c1ca3c62955f4d20bba770eaaf0184d"
	BuildBase  = "docker.io/library/buildpack-deps:trixie-curl@sha256:0ef1f7985094f84de459839374fcab108f9d03dd4b324b68bdc6daf7a7905f4c"

	Postgres = "public.ecr.aws/docker/library/postgres:19.0@sha256:4ea94de574c17f0372722806c949757050fbb1cd7648410fe45d6bba275cc00e"
	Valkey   = "ghcr.io/valkey-io/valkey:9.2.1@sha256:1b0f8bddc9e92cfb06880738844dcfab84133c7b6a4825f5379cfcd7b8d53c70"
)

// All is every platform image an agent runs on its own.
func All() []string { return []string{Builder, Mount} }

func Builds() []string { return []string{UV, Micromamba, BuildBase} }

func Agent(databaseHost bool) []string {
	if databaseHost {
		return []string{Mount}
	}
	return All()
}

// PostgresImages and ValkeyImages are each engine's pinned images, the one
// new databases run first. A database runs the major version it was made
// with, so the pin of an older major stays here while one may exist.
func PostgresImages() []string { return []string{Postgres} }

func ValkeyImages() []string { return []string{Valkey} }

// Engines is every database engine image. No agent names them.
func Engines() []string { return slices.Concat(PostgresImages(), ValkeyImages()) }

func DatabaseHost() []string { return slices.Concat(Agent(true), Engines()) }

// Major is the major version in the tag of a pinned reference such as
// registry/name:19.0@sha256:..., so the pin is its only copy. It is 0 for a
// tag that names none.
func Major(reference string) int32 {
	tagged, _, _ := strings.Cut(reference, "@")
	tag := tagged[strings.LastIndex(tagged, ":")+1:]
	major, _, _ := strings.Cut(tag, ".")
	n, err := strconv.ParseInt(major, 10, 32)
	if err != nil {
		return 0
	}
	return int32(n)
}

// Known reports whether reference is a platform image an agent may name.
func Known(reference string) bool { return slices.Contains(All(), reference) }
