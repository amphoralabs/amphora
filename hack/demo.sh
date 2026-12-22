#!/usr/bin/env bash
# A local Amphora to try out, no GPU needed: a throwaway kind cluster with
# cert-manager, Amphora installed from a published release exactly as
# docs/install.md describes, and a stand-in model server. See
# docs/try-it-locally.md for the walk-through.
#
#   hack/demo.sh up     creates the cluster and installs everything (a few minutes)
#   hack/demo.sh down   deletes the cluster
#
# Needs Docker, kubectl, git and curl. kind is downloaded into bin/ (checksum
# verified) unless KIND names one. Uses its own cluster (amphora-demo) and
# kubeconfig (bin/demo-kubeconfig), and refuses any other context, so it cannot
# touch another cluster.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CLUSTER="${DEMO_CLUSTER:-amphora-demo}"
export KUBECONFIG="${DEMO_KUBECONFIG:-$ROOT/bin/demo-kubeconfig}"
TAG="${DEMO_TAG:-v0.1.0-beta.1}"
REGISTRY="${DEMO_REGISTRY:-ghcr.io/amphoralabs}"
CERT_MANAGER="${DEMO_CERT_MANAGER:-v1.21.2}"
KIND="${KIND:-}"
KIND_VERSION=v0.33.0   # keep in step with KIND_VERSION in the Makefile
TENANT=team-a
STUB=amphora-stubmodel:demo

log() { printf '\n== %s\n' "$*" >&2; }
die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

# fetch_kind downloads the pinned kind release into bin/ and checks it against
# the checksum published with that release, written down here.
fetch_kind() {
  local os arch sum url
  os="$(uname -s | tr '[:upper:]' '[:lower:]')"
  arch="$(uname -m)"
  case "$arch" in x86_64) arch=amd64 ;; aarch64 | arm64) arch=arm64 ;; esac
  case "$os-$arch" in
    linux-amd64) sum=aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d ;;
    linux-arm64) sum=20022bee6cfcd5086cb7234d218e3454e6090022f2a8f55d1fa7fcf42c3867a2 ;;
    darwin-amd64) sum=5a99f26f57246dc9319dd294803313197a0f34d33c525b3ea8b655db5916ece0 ;;
    darwin-arm64) sum=0c8c7dbe5e23594a198b786c4bc13dacc101fa6196b0cb0b23a1ca44e61f4b4f ;;
    *) die "no kind download for $os-$arch: install kind and set KIND" ;;
  esac
  KIND="$ROOT/bin/kind-$KIND_VERSION"
  [ -x "$KIND" ] && return
  url="https://github.com/kubernetes-sigs/kind/releases/download/$KIND_VERSION/kind-$os-$arch"
  log "downloading kind $KIND_VERSION"
  mkdir -p "$ROOT/bin"
  curl -fsSL -o "$KIND.tmp" "$url"
  if command -v sha256sum >/dev/null; then
    echo "$sum  $KIND.tmp" | sha256sum -c - >/dev/null
  else
    echo "$sum  $KIND.tmp" | shasum -a 256 -c - >/dev/null
  fi || { rm -f "$KIND.tmp"; die "kind download does not match its checksum"; }
  chmod +x "$KIND.tmp" && mv "$KIND.tmp" "$KIND"
}

own_context() {
  [ "$(kubectl config current-context 2>/dev/null)" = "kind-$CLUSTER" ] ||
    die "refusing to run: the current context is not kind-$CLUSTER"
}

up() {
  local t
  for t in docker kubectl git curl; do
    command -v "$t" >/dev/null || die "$t is needed"
  done
  docker info >/dev/null 2>&1 || die "Docker is not running"
  [ -n "$KIND" ] || fetch_kind
  mkdir -p "$(dirname "$KUBECONFIG")"
  if grep -qx "$CLUSTER" < <("$KIND" get clusters 2>/dev/null); then
    log "cluster $CLUSTER exists; reusing it"
  else
    log "creating the kind cluster $CLUSTER"
    "$KIND" create cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" --wait 120s
  fi
  own_context

  log "cert-manager $CERT_MANAGER"
  kubectl apply -f "https://github.com/cert-manager/cert-manager/releases/download/$CERT_MANAGER/cert-manager.yaml" >/dev/null
  kubectl wait --for=condition=Available deployment --all -n cert-manager --timeout=300s

  log "Amphora $TAG from $REGISTRY (config/samples/podtls, as in docs/install.md)"
  local dir; dir="$(mktemp -d)"
  cat >"$dir/kustomization.yaml" <<EOF
resources:
- https://github.com/amphoralabs/amphora//config/samples/podtls?ref=$TAG
images:
- {name: controller, newName: $REGISTRY/amphora-manager, newTag: $TAG}
- {name: proxy, newName: $REGISTRY/amphora-proxy, newTag: $TAG}
patches:
- target: {kind: Deployment, labelSelector: control-plane=controller-manager}
  patch: |-
    - op: add
      path: /spec/template/spec/containers/0/args/-
      value: --pod-tls-sidecar-image=$REGISTRY/amphora-podtls:$TAG
EOF
  kubectl kustomize "$dir" | kubectl apply --server-side -f - >/dev/null
  rm -rf "$dir"
  kubectl wait --for=condition=Available deployment/amphora-controller-manager deployment/amphora-proxy \
    -n amphora-system --timeout=300s
  kubectl wait --for=condition=Ready certificate --all -A --timeout=180s

  log "a stand-in model server image (answers 2+2= with 4; with STUB_WRONG_ANSWERS set, with 5)"
  docker build -q -t "$STUB" -f "$ROOT/test/e2e/stubmodel/Dockerfile" "$ROOT" >/dev/null
  "$KIND" load docker-image "$STUB" --name "$CLUSTER" >/dev/null

  log "the node: a pretend 80 GB GPU in region eu-west-1; kind has no NVIDIA runtime, so 'nvidia' maps to runc"
  kubectl label node --all --overwrite amphora.amphora.sh/gpu-vram-mb=80000 topology.kubernetes.io/region=eu-west-1 >/dev/null
  printf 'apiVersion: node.k8s.io/v1\nkind: RuntimeClass\nmetadata: {name: nvidia}\nhandler: runc\n' | kubectl apply -f - >/dev/null

  log "tenant namespace $TENANT, prepared as the shipped manifests describe"
  kubectl create namespace "$TENANT" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  local f
  for f in serving-certificate.yaml model-pod-ingress-tls.yaml; do
    curl -fsSL "https://raw.githubusercontent.com/amphoralabs/amphora/$TAG/config/podtls/tenant/$f" |
      sed "s/NAMESPACE/$TENANT/g" | kubectl apply -n "$TENANT" -f - >/dev/null
  done
  kubectl wait --for=condition=Ready certificate/amphora-model-tls -n "$TENANT" --timeout=120s

  log "ready. Next: export KUBECONFIG=$KUBECONFIG and follow docs/try-it-locally.md"
}

down() {
  [ -n "$KIND" ] || fetch_kind
  "$KIND" delete cluster --name "$CLUSTER"
  rm -f "$KUBECONFIG"
}

case "${1:-}" in
  up) up ;;
  down) down ;;
  *) sed -n '2,13p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
