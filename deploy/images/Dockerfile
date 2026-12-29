# syntax=docker/dockerfile:1.27.1@sha256:4edf897a3ffa55b89f906fc8cc78afdb3f1834cc9c7083565e611a8a7d5fe99e

# Platform images: server, scheduler, web and agent. Build them with
# `docker buildx bake -f deploy/images/docker-bake.hcl` from the repository
# root. Every base is pinned by digest; VERSION is stamped into the server
# and scheduler and written beside the host binaries, and SOURCE_DATE_EPOCH
# fixes file and image timestamps, so one commit builds the same bytes and
# host binaries stay the same across releases that do not change them.

FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS source
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-trimpath
COPY go.mod go.sum ./
COPY cmd cmd
COPY internal internal
COPY migrations migrations

FROM source AS go
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    for binary in server scheduler; do \
      GOOS=$TARGETOS GOARCH=$TARGETARCH go build -buildvcs=false \
        -ldflags "-s -w -X main.version=${VERSION}" -o /out/$binary ./cmd/$binary || exit 1; \
    done && printf '%s\n' "${VERSION}" >/out/VERSION

FROM source AS host-amd64
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    export GOOS=linux GOARCH=amd64 && \
    go build -buildvcs=false -ldflags "-s -w" -o /out/lazycloud-agent ./cmd/agent && \
    go build -buildvcs=false -ldflags "-s -w" -o /out/supervisor ./cmd/supervisor && \
    go build -buildvcs=false -ldflags "-s -w" -o /out/lazycloud-traffic ./cmd/traffic && \
    go build -buildvcs=false -ldflags "-s -w" -o /out/lazycloud-snapshotter ./cmd/snapshotter

FROM source AS host-arm64
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    export GOOS=linux GOARCH=arm64 && \
    go build -buildvcs=false -ldflags "-s -w" -o /out/lazycloud-agent ./cmd/agent && \
    go build -buildvcs=false -ldflags "-s -w" -o /out/supervisor ./cmd/supervisor && \
    go build -buildvcs=false -ldflags "-s -w" -o /out/lazycloud-traffic ./cmd/traffic && \
    go build -buildvcs=false -ldflags "-s -w" -o /out/lazycloud-snapshotter ./cmd/snapshotter

# The preload library workloads open cached volume objects through, built
# against glibc 2.17 so every image from CentOS 7 on loads it. Each
# architecture's is compiled in its own image, which BuildKit emulates on a
# builder of the other.
FROM --platform=linux/amd64 quay.io/pypa/manylinux2014_x86_64@sha256:f6a6f153c9cf45470507ebbc27013e5db14ce21331b62fd2c540561f25e5f0a5 AS volume-cache-amd64
COPY deploy/agent/volume-cache/volume_cache.c /src/volume_cache.c
RUN gcc -shared -fPIC -O2 -Wall -Wextra -Werror -fvisibility=hidden -o /out-volume-cache.so /src/volume_cache.c -ldl

FROM --platform=linux/arm64 quay.io/pypa/manylinux2014_aarch64@sha256:0cc97fd7dd03b7cc3165d195da5740db842514d4759238b9c33bafefd27529f5 AS volume-cache-arm64
COPY deploy/agent/volume-cache/volume_cache.c /src/volume_cache.c
RUN gcc -shared -fPIC -O2 -Wall -Wextra -Werror -fvisibility=hidden -o /out-volume-cache.so /src/volume_cache.c -ldl

FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS geesefs
WORKDIR /src
COPY deploy/local/fetch-geesefs.sh deploy/local/fetch-geesefs.sh
RUN deploy/local/fetch-geesefs.sh amd64 && deploy/local/fetch-geesefs.sh arm64

FROM --platform=$BUILDPLATFORM docker.io/library/python:3.12-slim-trixie@sha256:f77ac9e44ae96ef2c90b8053ea08c31f8be030f824196b0ae4db6d462c84e51f AS runtimes
COPY --from=ghcr.io/astral-sh/uv:0.11.32@sha256:df4cae8f3a96d175e2e5f992e597550000edbe78fdc2594d5cd8de1a217f504c /uv /usr/local/bin/uv
WORKDIR /src
COPY pyproject.toml uv.lock ./
COPY python python
# The client package links to them.
COPY connector connector
COPY examples examples
COPY deploy/local/build-runtime.sh deploy/local/build-runtime.sh
ARG SOURCE_DATE_EPOCH
ARG PYTHON_VERSIONS
# Each runtime's bytecode is compiled by its own interpreter. The pinned uv
# release pins the managed builds it installs.
RUN /usr/local/bin/uv python install ${PYTHON_VERSIONS:?}
ENV UV=/usr/local/bin/uv UV_PYTHON_DOWNLOADS=never
RUN --mount=type=cache,target=/root/.cache/uv \
    for arch in amd64 arm64; do \
      deploy/local/build-runtime.sh --arch $arch /out/runtimes/$arch ${PYTHON_VERSIONS} || exit 1; \
    done

FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS agent-archive
ARG VERSION=dev
ARG SOURCE_DATE_EPOCH=0
COPY --from=host-amd64 /out /stage/amd64
COPY --from=host-arm64 /out /stage/arm64
COPY --from=geesefs /src/bin/geesefs /stage/amd64/geesefs
COPY --from=geesefs /src/bin/geesefs-arm64 /stage/arm64/geesefs
COPY --from=runtimes /out/runtimes/amd64 /stage/amd64/runtime
COPY --from=runtimes /out/runtimes/arm64 /stage/arm64/runtime
COPY --from=volume-cache-amd64 /out-volume-cache.so /stage/amd64/volume-cache.so
COPY --from=volume-cache-arm64 /out-volume-cache.so /stage/arm64/volume-cache.so
COPY --from=go /out/VERSION /stage/amd64/VERSION
COPY --from=go /out/VERSION /stage/arm64/VERSION
RUN mkdir -p /out/${VERSION} && \
    for arch in amd64 arm64; do \
      tar -C /stage/$arch --sort=name --mtime=@${SOURCE_DATE_EPOCH} --owner=0 --group=0 --numeric-owner \
        --pax-option=exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime \
        -cf - VERSION lazycloud-agent lazycloud-snapshotter lazycloud-traffic supervisor runtime geesefs volume-cache.so | \
        gzip -n -9 >/out/${VERSION}/lazycloud-agent-linux-$arch.tar.gz || exit 1; \
    done

FROM gcr.io/distroless/static-debian13:nonroot@sha256:e2e927ec666bae08560abb3c55d0659eceabb657f56b6782ab500a9fc7f555e3 AS server
ARG VERSION=dev
LABEL org.opencontainers.image.title="lazycloud-server" org.opencontainers.image.version="${VERSION}"
COPY --from=go /out/server /usr/local/bin/server
COPY --from=agent-archive /out /opt/lazycloud/agent-dist
ENV LAZYCLOUD_HTTP_ADDR=0.0.0.0:8080 LAZYCLOUD_GRPC_ADDR=0.0.0.0:8081 LAZYCLOUD_HEALTH_ADDR=0.0.0.0:8090 \
    LAZYCLOUD_AGENT_DIST_DIR=/opt/lazycloud/agent-dist
EXPOSE 8080 8081 8090
ENTRYPOINT ["/usr/local/bin/server"]
CMD ["serve"]

FROM gcr.io/distroless/static-debian13:nonroot@sha256:e2e927ec666bae08560abb3c55d0659eceabb657f56b6782ab500a9fc7f555e3 AS scheduler
ARG VERSION=dev
LABEL org.opencontainers.image.title="lazycloud-scheduler" org.opencontainers.image.version="${VERSION}"
COPY --from=go /out/scheduler /usr/local/bin/scheduler
ENV LAZYCLOUD_HEALTH_ADDR=0.0.0.0:8090
EXPOSE 8090
ENTRYPOINT ["/usr/local/bin/scheduler"]

# The dashboard: the web build's static files, served by unprivileged nginx
# on port 8080. Bun runs the build as in CI.
FROM --platform=$BUILDPLATFORM docker.io/oven/bun:1.4.5-debian@sha256:3dddea58e1f8f2240eca906b023fedb944f9a8352515a35309fd0c879fe00aaa AS web-build
WORKDIR /src/web
COPY web/package.json web/bun.lock ./
RUN --mount=type=cache,target=/root/.bun/install/cache bun install --frozen-lockfile
COPY web ./
RUN bun run build

FROM docker.io/nginxinc/nginx-unprivileged:1.30-alpine@sha256:ed04ec1ff34502c339ee5c3ae3f855442398edc1d05591e2b98981dcbbd20b1e AS web
ARG VERSION=dev
LABEL org.opencontainers.image.title="lazycloud-web" org.opencontainers.image.version="${VERSION}"
COPY deploy/images/web.conf /etc/nginx/conf.d/default.conf
COPY --from=web-build /src/web/dist/client /usr/share/nginx/html
EXPOSE 8080

# The agent's release bundle. Hosts install /opt/lazycloud from it; the agent
# finds the supervisor, the traffic program, the snapshotter and GeeseFS
# beside its executable and the runtimes in /opt/lazycloud/runtimes. It needs root and the host's
# Docker socket, and it passes these paths to Docker, so a containerized
# agent must see them at the same paths as the host.
FROM gcr.io/distroless/static-debian13@sha256:58133991db06659feaabe0f4e97a35cebf15ef4ea08f8a4c6d2ee5f75e4aa6a0 AS agent
ARG VERSION=dev
LABEL org.opencontainers.image.title="lazycloud-agent" org.opencontainers.image.version="${VERSION}"
COPY --from=host-amd64 /out/lazycloud-agent /opt/lazycloud/bin/agent
COPY --from=host-amd64 /out/supervisor /out/lazycloud-traffic /out/lazycloud-snapshotter /opt/lazycloud/bin/
COPY --from=go /out/VERSION /opt/lazycloud/bin/VERSION
COPY --from=geesefs /src/bin/geesefs /opt/lazycloud/bin/geesefs
COPY --from=runtimes /out/runtimes/amd64 /opt/lazycloud/runtimes
ENTRYPOINT ["/opt/lazycloud/bin/agent"]
