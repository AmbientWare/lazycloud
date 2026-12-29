#!/bin/sh
# Lints and renders the Helm chart, validates the manifests and Argo CD
# Applications against their schemas and the collector's configuration with
# the collector, checks that every setting the chart gives a process is one
# its binary reads, checks the Terraform roots, the workflows and every shell
# script, using pinned tool images. Nothing here reaches AWS, GitHub or a
# cluster.
set -eu
cd "$(dirname "$0")/.."

helm=docker.io/alpine/helm:4.3.0@sha256:a6cf54599ccb99d90cf0712b30f03fdb3cab062e6b94e0418cc4db7e8a1464b2
kubeconform=ghcr.io/yannh/kubeconform:v0.8.0@sha256:faffaf43f95aa6425306e1ab8d6fcad72acb9049158f38e574c085ea1ec0f64e
terraform=docker.io/hashicorp/terraform:1.16.4@sha256:985cdc6c1d9b0a65b83377f666efd2f740b47f02ac55be1ced3d18f7d3b0e829
actionlint=docker.io/rhysd/actionlint:1.7.12@sha256:b1934ee5f1c509618f2508e6eb47ee0d3520686341fec936f3b79331f9315667
shellcheck=docker.io/koalaman/shellcheck:v0.11.0@sha256:61862eba1fcf09a484ebcc6feea46f1782532571a34ed51fedf90dd25f925a8d
kubernetes=1.36.0

out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
user="$(id -u):$(id -g)"

run_helm() {
  docker run --rm --user "$user" -e HOME=/tmp -v "$PWD/deploy/helm:/charts:ro" "$helm" "$@"
}

# Production as Argo CD renders it: chart defaults, the environment file and
# a placeholder of the values Deploy writes.
prod="-f /charts/lazycloud/environments/prod.yaml -f /charts/example-deployment.yaml"
# shellcheck disable=SC2086 # the value files are separate words
run_helm lint --strict /charts/lazycloud $prod --kube-version "$kubernetes"
# shellcheck disable=SC2086
run_helm template lazycloud /charts/lazycloud $prod --kube-version "$kubernetes" \
  --namespace lazycloud-prod >"$out/prod.yaml"
# The other branches: telemetry off, no TCP pods, hosts inside the cluster,
# an existing Secret.
# shellcheck disable=SC2086
run_helm template lazycloud /charts/lazycloud $prod --kube-version "$kubernetes" \
  --set telemetry.enabled=false \
  --set server.tcpService.enabled=false --set server.hostService.type=ClusterIP \
  --set externalSecrets.enabled=false --namespace lazycloud-prod >"$out/variant.yaml"

# A release that changes neither leaves the tunnel's and the collector's pods
# alone. What is dropped is the version their objects, not their pods, name.
for version in 0.0.1 0.0.2; do
  # shellcheck disable=SC2086
  run_helm template lazycloud /charts/lazycloud $prod --kube-version "$kubernetes" \
    --set-string release.version="$version" \
    --show-only templates/cloudflared.yaml --show-only templates/telemetry.yaml |
    sed '/^    app.kubernetes.io\/version:/d' >"$out/pods-$version"
done
if ! diff "$out/pods-0.0.1" "$out/pods-0.0.2"; then
  echo "a new version alone replaces the tunnel's or the collector's pods" >&2
  exit 1
fi
rm "$out"/pods-*

# Settings that must refuse to render.
refuse() {
  reason=$1
  shift
  # shellcheck disable=SC2086
  if run_helm template lazycloud /charts/lazycloud $prod --kube-version "$kubernetes" "$@" >/dev/null 2>&1; then
    echo "the chart rendered $reason" >&2
    exit 1
  fi
}
refuse "a host load balancer without a certificate" --set server.hostService.certificateArn=
refuse "a NodePort host service" --set server.hostService.type=NodePort
refuse "fleet networks without node images" --set config.LAZYCLOUD_FLEET_IMAGES=null
refuse "a chart-owned setting in config" --set config.LAZYCLOUD_PUBLIC_URL=https://elsewhere.example.com
refuse "a secret in config" --set server.config.LAZYCLOUD_WORKOS_API_KEY=plain

docker run --rm --network none -v "$out:/manifests:ro" -v "$PWD/deploy/argocd:/argocd:ro" \
  -v "$PWD/deploy/schemas:/schemas:ro" "$kubeconform" -strict -summary \
  -kubernetes-version "$kubernetes" -schema-location '/schemas/{{.ResourceKind}}{{.KindSuffix}}.json' \
  -schema-location '/schemas/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json' \
  /manifests/prod.yaml /manifests/variant.yaml /argocd/apps

# The collector image the chart pins accepts the configuration the chart
# renders for it.
# shellcheck disable=SC2086
run_helm template lazycloud /charts/lazycloud $prod --kube-version "$kubernetes" \
  --show-only templates/telemetry.yaml >"$out/telemetry.yaml"
awk '/^  config.yaml: \|$/ { on = 1; next } /^---$/ { on = 0 } on { sub(/^    /, ""); print }' \
  "$out/telemetry.yaml" >"$out/otelcol.yaml"
collector=$(sed -n 's/^ *image: //p' "$out/telemetry.yaml")
docker run --rm -v "$out/otelcol.yaml:/etc/otelcol/config.yaml:ro" "$collector" validate --config=/etc/otelcol/config.yaml

reads() {
  grep -rqsF "\"$2\"" "cmd/$1" internal/compute/fleet_config.go internal/storage/credentials.go \
    internal/images/platform_login.go internal/billing/billing.go internal/telemetry/env.go
}
for binary in server scheduler; do
  case $binary in
    server) templates="templates/server.yaml templates/migrations.yaml templates/agent-release.yaml" ;;
    scheduler) templates="templates/scheduler.yaml" ;;
  esac
  for template in $templates; do
    # shellcheck disable=SC2086
    run_helm template lazycloud /charts/lazycloud $prod --kube-version "$kubernetes" \
      --show-only "$template" >"$out/env.yaml"
    grep -oE '^ *- name: LAZYCLOUD_[A-Z0-9_]+' "$out/env.yaml" | awk '{print $3}' | sort -u >"$out/names"
    while read -r name; do
      if ! reads "$binary" "$name"; then
        echo "$template sets $name, which $binary does not read" >&2
        exit 1
      fi
    done <"$out/names"
  done
done

# The providers every root's lock file pins, downloaded once per version of
# the lock files, so a check asks the registry for nothing.
providers=$HOME/.cache/lazycloud/terraform/$(cat deploy/terraform/*/.terraform.lock.hcl | sha256sum | cut -c1-16)

# platform-deployment reads the chart's values, so roots see the repository.
# Their state here is this run's own, not the one an apply uses.
run_terraform() {
  root=$1
  shift
  docker run --rm --user "$user" -e HOME=/tmp -e TF_IN_AUTOMATION=1 -e TF_PLUGIN_CACHE_DIR="${cache:-}" \
    -e TF_DATA_DIR="/out/$(basename "$root")" -v "$out:/out" -v "$(dirname "$providers"):/providers" \
    -v "$PWD:/repo:ro" -w "/repo/$root" "$terraform" "$@"
}
terraform_init() {
  run_terraform "$1" init -backend=false -input=false -lockfile=readonly "$2" >/dev/null
}
if [ ! -d "$providers" ]; then
  # A mirror and the plugin cache Terraform fills share one layout.
  mkdir -p "$(dirname "$providers")" "$out/providers"
  for root in deploy/terraform/*/; do
    cache=/out/providers terraform_init "$root" -reconfigure
  done
  mv "$out/providers" "$providers"
fi
for root in deploy/terraform/*/; do
  run_terraform "$root" fmt -check -recursive -diff
  terraform_init "$root" "-plugin-dir=/providers/$(basename "$providers")"
  run_terraform "$root" validate
done

docker run --rm -v "$PWD:/repo:ro" -w /repo "$actionlint" -no-color
# shellcheck disable=SC2046 # one word per script
docker run --rm -v "$PWD:/repo:ro" -w /repo "$shellcheck" -x $(git ls-files '*.sh')
echo "deploy checks passed"
