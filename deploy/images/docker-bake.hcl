# Run from the repository root:
#   docker buildx bake -f deploy/images/docker-bake.hcl
# Ship sets REGISTRY, VERSION and SOURCE_DATE_EPOCH (the commit time) and
# pushes the server, scheduler, web and Python base images; locally the
# images load into Docker as lazycloud/<name>:dev. The agent image is the
# release bundle for hosts that run the agent in a container; the server
# image carries the same bundle as an archive for each host architecture.
# The arm64 archive's volume-cache.so compiles under emulation, so an amd64
# builder needs the QEMU binfmt handler for linux/arm64.

variable "REGISTRY" {
  default = "lazycloud"
}

variable "VERSION" {
  default = "dev"
}

# Clamps file and image timestamps so a commit builds the same image digest.
variable "SOURCE_DATE_EPOCH" {
  default = "0"
}

# The Python releases of the base images, one per minor the platform
# serves. The Dockerfile's runtimes take the minors as PYTHON_VERSIONS;
# deploy/images/python-versions.sh prints them for the workflows and
# build-runtime.sh.
variable "PYTHON_RELEASES" {
  default = ["3.11.15", "3.12.13", "3.13.14", "3.14.6"]
}

function "minor" {
  params = [release]
  result = regex_replace(release, "[.][0-9]+$", "")
}

group "default" {
  targets = ["server", "scheduler", "web", "agent", "python"]
}

# What Ship pushes.
group "release" {
  targets = ["server", "scheduler", "web", "python"]
}

target "_labels" {
  labels = {
    "org.opencontainers.image.source" = "https://github.com/AmbientWare/lazycloud"
  }
}

target "_python" {
  args = {
    PYTHON_VERSIONS = join(" ", [for release in PYTHON_RELEASES : minor(release)])
  }
}

target "_common" {
  inherits   = ["_labels", "_python"]
  context    = "."
  dockerfile = "deploy/images/Dockerfile"
  platforms  = ["linux/amd64"]
  args = {
    VERSION           = VERSION
    SOURCE_DATE_EPOCH = SOURCE_DATE_EPOCH
  }
  output = ["type=image,rewrite-timestamp=true"]
}

target "server" {
  inherits = ["_common"]
  target   = "server"
  tags     = ["${REGISTRY}/server:${VERSION}"]
}

target "scheduler" {
  inherits = ["_common"]
  target   = "scheduler"
  tags     = ["${REGISTRY}/scheduler:${VERSION}"]
}

target "web" {
  inherits = ["_common"]
  target   = "web"
  tags     = ["${REGISTRY}/web:${VERSION}"]
}

target "agent" {
  inherits = ["_common"]
  target   = "agent"
  tags     = ["${REGISTRY}/agent:${VERSION}"]
}

# The Python base of each version the platform serves, tagged
# <minor>-<VERSION>; the server's image template names them. Their
# timestamps are fixed rather than the commit's and they carry no
# provenance, whose build times would change the pushed digest, so a
# release that leaves them alone builds the same digests and image
# identities stay. A Docker Engine with the containerd image store would
# otherwise unpack the image, which rewritten timestamps rule out.
target "python" {
  name      = "python-${replace(minor(release), ".", "")}"
  matrix    = { release = PYTHON_RELEASES }
  inherits  = ["_labels"]
  context   = "deploy/images/python"
  platforms = ["linux/amd64"]
  args = {
    PYTHON_VERSION    = release
    SOURCE_DATE_EPOCH = "0"
  }
  attest = ["type=provenance,disabled=true"]
  output = ["type=image,rewrite-timestamp=true,unpack=false"]
  tags   = ["${REGISTRY}/python:${minor(release)}-${VERSION}"]
}
