# Shared settings and helpers for bootstrap.sh, run.sh and collect.sh.
# shellcheck shell=bash
# Settings here are used by the scripts that source this file, which shellcheck cannot see from it.
# shellcheck disable=SC2034

set -euo pipefail

GPU_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$GPU_DIR/../.." && pwd)"

# gpu: a real NVIDIA machine running k3s. kind: a local dry run with the stub
# model server and no GPU, to check the scripts themselves.
MODE="${AMPHORA_GPU_MODE:-gpu}"
STATE="${AMPHORA_GPU_STATE:-$HOME/amphora-gpu}"
OUT="${AMPHORA_GPU_OUT:-$STATE/results}"
KIND_CLUSTER="${AMPHORA_GPU_KIND_CLUSTER:-amphora-gpu-dryrun}"
NS="${AMPHORA_GPU_NAMESPACE:-team-a}"
REGION="${AMPHORA_GPU_REGION:-gpu-test-1}"
# true: the GPU is split into MIG slices of MIG_PROFILE (an A100, H100 or RTX PRO 6000), and
# checks c11-c14 run, with a second tenant in NS_B. In kind mode the node is
# only labelled MIG-capable, so the placement and admission rules still run.
MIG="${AMPHORA_GPU_MIG:-false}"
MIG_PROFILE="${AMPHORA_GPU_MIG_PROFILE:-1g.10gb}"
NS_B="${AMPHORA_GPU_NAMESPACE_B:-team-b}"
# 2: a second GPU node joins (gpu mode: the k3s agent at AMPHORA_GPU_AGENT, a private
# address the first machine reaches over SSH with ~/.ssh/amphora-node; kind mode: a
# worker node), and checks c16-c18 run. Not with MIG.
NODES="${AMPHORA_GPU_NODES:-1}"
AGENT="${AMPHORA_GPU_AGENT:-}"
REGION_B="$REGION-b" # the second node's region in c18

# Images. With AMPHORA_TAG set (gpu mode only) the Amphora images are pulled
# from REGISTRY at TAG; otherwise they are built from this checkout.
REGISTRY="${AMPHORA_REGISTRY:-ghcr.io/amphoralabs}"
TAG="${AMPHORA_TAG:-}"
VLLM_IMAGE="${AMPHORA_VLLM_IMAGE:-vllm/vllm-openai:v0.34.0}"
HF_MODEL="${AMPHORA_HF_MODEL:-Qwen/Qwen2.5-0.5B-Instruct}"

export KUBECONFIG="$STATE/kubeconfig"

mkdir -p "$STATE" "$OUT"

log() { printf '%s  %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }
die() { log "ERROR: $*"; exit 1; }

gpu_mode() { [ "$MODE" = gpu ]; }
mig_mode() { [ "$MIG" = true ]; }

# The extended resource a model pod asks for: a whole (time-sliced) GPU, or one MIG slice.
gpu_resource() { if mig_mode; then echo "nvidia.com/mig-$MIG_PROFILE"; else echo nvidia.com/gpu; fi; }
# How many of them the node offers.
gpu_allocatable() {
  local r; r="$(gpu_resource)"
  kubectl get node "$(node_name)" -o jsonpath="{.status.allocatable.${r//./\\.}}"
}

image() { # image <component>: the Amphora image reference for this mode
  local suffix="" name="$1"
  [ "$name" = manager ] || suffix="-$name"
  if gpu_mode && [ -n "$TAG" ]; then
    echo "$REGISTRY/amphora$suffix:$TAG"
  elif gpu_mode; then
    echo "amphora$suffix:gpu-local"
  else
    echo "amphora$suffix:gpu-dryrun"
  fi
}

model_image() { if gpu_mode; then echo "$VLLM_IMAGE"; else echo "amphora-stubmodel:gpu-dryrun"; fi; }

# The driver's nvidia-smi: on the host, or in the driver root when the GPU
# Operator installed the driver.
host_nvidia_smi() {
  if command -v nvidia-smi >/dev/null; then nvidia-smi "$@"; else sudo chroot /run/nvidia/driver nvidia-smi "$@"; fi
}

multinode() { [ "$NODES" -ge 2 ]; }

# The first GPU node (the k3s server, or kind's control plane) and, with two
# nodes, the second one, by the role label bootstrap.sh gives them.
ROLE_LABEL=amphora-gpu-test/node
node_name() {
  local n; n="$(kubectl get nodes -l "$ROLE_LABEL=first" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
  [ -n "$n" ] || n="$(kubectl get nodes -o jsonpath='{.items[0].metadata.name}')"
  echo "$n"
}
second_node() { kubectl get nodes -l "$ROLE_LABEL=second" -o jsonpath='{.items[0].metadata.name}'; }
gpu_nodes() { if multinode; then echo "$(node_name) $(second_node)"; else node_name; fi; }

# agent_ssh <command>: runs a command on the second machine (gpu mode).
agent_ssh() {
  [ -n "$AGENT" ] || die "AMPHORA_GPU_AGENT is not set"
  # shellcheck disable=SC2029 # the arguments are a command for the remote shell
  ssh -i "$HOME/.ssh/amphora-node" -o StrictHostKeyChecking=accept-new -o ConnectTimeout=10 "ubuntu@$AGENT" "$@"
}

# The context must be the one this suite created, never an ambient cluster.
check_context() {
  local ctx
  ctx="$(kubectl config current-context 2>/dev/null || true)"
  case "$MODE:$ctx" in
    gpu:default | "kind:kind-$KIND_CLUSTER") ;;
    *) die "refusing to run against context '$ctx' (KUBECONFIG=$KUBECONFIG)" ;;
  esac
}

# --- results ---------------------------------------------------------------

# Common name of the certificate bootstrap.sh signs the model files with.
MODEL_SIGNER_CN=amphora-gpu-test-model-signer
NGC_SIGNER_CN="NVIDIA Model Signing Issuer NGC 001"

RESULTS="$OUT/results.tsv"
TIMINGS="$OUT/timings.tsv"

result() { # result <check> PASS|FAIL|SKIP <detail>
  printf '%s\t%s\t%s\n' "$1" "$2" "$3" >>"$RESULTS"
  log "[$2] $1: $3"
}

timing() { printf '%s\t%s\n' "$1" "$2" >>"$TIMINGS"; log "time $1 = ${2}s"; }

# --- waiting -----------------------------------------------------------------

md_field() { kubectl get modeldeployment "$1" -n "$NS" -o jsonpath="{$2}" 2>/dev/null || true; }

wait_for() { # wait_for <seconds> <command...>: until the command succeeds
  local deadline=$((SECONDS + $1)); shift
  until "$@" >/dev/null 2>&1; do
    [ "$SECONDS" -lt "$deadline" ] || return 1
    sleep 3
  done
}

phase_is() { [ "$(md_field "$1" .status.phase)" = "$2" ]; }
serving_pod_is_not() { phase_is "$1" Serving && [ "$(md_field "$1" .status.activePod)" != "$2" ]; }

# How long a model server may take to load; vLLM downloads nothing here (the
# weights are local) but compiles kernels on first start.
START_TIMEOUT="${AMPHORA_GPU_START_TIMEOUT:-900}"
if ! gpu_mode; then START_TIMEOUT=180; fi
