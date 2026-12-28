#!/bin/sh
# Writes deploy/schemas, the schemas check.sh validates the chart's and Argo
# CD's manifests against, without their descriptions. They are kept here so
# the check downloads nothing. Run it after a manifest uses a new kind, added
# below, or check.sh moves to another Kubernetes version.
set -eu
cd "$(dirname "$0")"
kubernetes=$(sed -n 's/^kubernetes=//p' check.sh)
k8s=https://raw.githubusercontent.com/yannh/kubernetes-json-schema/8df8a883b68a24a104b4a9e43c1288090ae60b3b/v$kubernetes-standalone-strict
crds=https://raw.githubusercontent.com/datreeio/CRDs-catalog/d373c2da9702bc9509a004db83e57263fe3bdfc1
download=$(mktemp)
trap 'rm -f "$download"' EXIT

fetch() {
  mkdir -p "schemas/$(dirname "$2")"
  curl -fsSL -o "$download" "$1/$2"
  jq -c 'walk(if type == "object" and (.description | type) == "string" then del(.description) else . end)' "$download" >"schemas/$2"
}

rm -rf schemas
for kind in deployment-apps-v1 job-batch-v1 networkpolicy-networking-v1 \
  poddisruptionbudget-policy-v1 configmap-v1 service-v1 serviceaccount-v1; do
  fetch "$k8s" "$kind.json"
done
for kind in argoproj.io/application_v1alpha1 cert-manager.io/certificate_v1 cert-manager.io/issuer_v1 \
  external-secrets.io/externalsecret_v1 external-secrets.io/secretstore_v1; do
  fetch "$crds" "$kind.json"
done
