# Shared settings and helpers for bootstrap.sh, run.sh and collect.sh.
# shellcheck shell=bash
# Settings here are used by the scripts that source this file, which shellcheck cannot see from it.
# shellcheck disable=SC2034

set -euo pipefail

GPU_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$GPU_DIR/../.." && pwd)"

# gpu: a real NVIDIA machine running k3s. aks: an Azure Kubernetes Service cluster with one or
# three GPU nodes, made by aks.sh, with these scripts running elsewhere. kind: a local dry run with the
# stub model server and no GPU, to check the scripts themselves.
MODE="${AMPHORA_GPU_MODE:-gpu}"
STATE="${AMPHORA_GPU_STATE:-$HOME/amphora-gpu}"
OUT="${AMPHORA_GPU_OUT:-$STATE/results}"
KIND_CLUSTER="${AMPHORA_GPU_KIND_CLUSTER:-amphora-gpu-dryrun}"
AKS_CLUSTER=amphora-gpu-aks # also the name of its kubeconfig context
NS="${AMPHORA_GPU_NAMESPACE:-team-a}"
REGION="${AMPHORA_GPU_REGION:-gpu-test-1}"
# true: the GPU is split into MIG slices of MIG_PROFILE (an A100, H100 or RTX PRO 6000), and
# checks c11-c14 run, with a second tenant in NS_B. In kind mode each node is labelled
# MIG-capable and advertises KIND_MIG_SLICES of the slice resource, which the kubelet
# counts like real ones, so placement, admission and a full node can be checked.
MIG="${AMPHORA_GPU_MIG:-false}"
MIG_PROFILE="${AMPHORA_GPU_MIG_PROFILE:-1g.10gb}"
NS_B="${AMPHORA_GPU_NAMESPACE_B:-team-b}"
KIND_MIG_SLICES=7 # per GPU: what an 80 GB A100 or H100 offers with 1g.10gb
# How many times each GPU is offered as nvidia.com/gpu (time-slicing). 1: each model gets a
# GPU of its own, which needs a machine with several GPUs. Not used in MIG mode.
GPU_SHARES="${AMPHORA_GPU_SHARES:-4}"
# kind mode only: the GPUs each node stands in for. From 2 on, the nodes also advertise
# nvidia.com/gpu, which the kubelet counts, and checks c21-c25 run. In gpu mode the
# machine's own GPUs are counted.
KIND_GPUS="${AMPHORA_GPU_KIND_GPUS:-1}"
# 2: a second GPU node joins (gpu mode: the k3s agent at AMPHORA_GPU_AGENT, a private
# address the first machine reaches over SSH with ~/.ssh/amphora-node; kind mode: a
# worker node), and checks c16-c18 run; with MIG, c19 and c20 too.
# 3 (aks and kind mode, without MIG): three GPU nodes, and checks c26-c28 run instead.
NODES="${AMPHORA_GPU_NODES:-1}"
AGENT="${AMPHORA_GPU_AGENT:-}"
REGION_B="$REGION-b" # the second node's region in c18

# Images. With AMPHORA_TAG set (gpu mode; required in aks mode) the Amphora images are
# pulled from REGISTRY at TAG; otherwise they are built from this checkout.
REGISTRY="${AMPHORA_REGISTRY:-ghcr.io/amphoralabs}"
TAG="${AMPHORA_TAG:-}"
VLLM_IMAGE="${AMPHORA_VLLM_IMAGE:-vllm/vllm-openai:v0.34.0}"
HF_MODEL="${AMPHORA_HF_MODEL:-Qwen/Qwen2.5-0.5B-Instruct}"

export KUBECONFIG="$STATE/kubeconfig"

mkdir -p "$STATE" "$OUT"

log() { printf '%s  %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }
die() { log "ERROR: $*"; exit 1; }

gpu_mode() { [ "$MODE" != kind ]; } # a real GPU, on k3s or AKS
aks_mode() { [ "$MODE" = aks ]; }
# The cloud sets the nodes' region label and refuses to change it, as AKS does: the checks that
# would move a node to another region test something else. Settable, for a dry run on kind.
fixed_region() { aks_mode || [ "${AMPHORA_GPU_FIXED_REGION:-false}" = true ]; }
mig_mode() { [ "$MIG" = true ]; }

# The extended resource a model pod asks for: a whole (time-sliced) GPU, or one MIG slice.
gpu_resource() { if mig_mode; then echo "nvidia.com/mig-$MIG_PROFILE"; else echo nvidia.com/gpu; fi; }
# gpu_allocatable [node]: how many of them the node (default: the first) offers.
gpu_allocatable() {
  local r; r="$(gpu_resource)"
  kubectl get node "${1:-$(node_name)}" -o jsonpath="{.status.allocatable.${r//./\\.}}"
}

# gpu_count [node]: its GPUs, from the label NVIDIA's feature discovery sets (Amphora reads the same one).
gpu_count() {
  local n; n="$(kubectl get node "${1:-$(node_name)}" -o jsonpath='{.metadata.labels.nvidia\.com/gpu\.count}')"
  echo "${n:-1}"
}
# whole_gpus: each nvidia.com/gpu is a GPU of its own, not a time-sliced share.
whole_gpus() { ! mig_mode && [ "$(gpu_allocatable)" = "$(gpu_count)" ]; }

# kind_gpus <node>: labels a kind node as NVIDIA's discovery would and, without MIG, has it
# advertise its GPUs or their shares.
kind_gpus() {
  [ "$KIND_GPUS" -ge 2 ] || return 0
  kubectl label node "$1" --overwrite "nvidia.com/gpu.count=$KIND_GPUS" >/dev/null
  if mig_mode; then return; fi
  kubectl patch node "$1" --subresource=status --type=merge -p \
    "{\"status\": {\"capacity\": {\"nvidia.com/gpu\": \"$((KIND_GPUS * GPU_SHARES))\"}}}" >/dev/null
  wait_for 60 gpu_shares_offered "$1"
}

# gpu_shares_offered <node>: every GPU is offered GPU_SHARES times.
gpu_shares_offered() { [ "$(gpu_allocatable "$1")" = $(($(gpu_count "$1") * GPU_SHARES)) ]; }

image() { # image <component>: the Amphora image reference for this mode
  if gpu_mode && [ -n "$TAG" ]; then
    echo "$REGISTRY/amphora-$1:$TAG"
  elif gpu_mode; then
    echo "amphora-$1:gpu-local"
  else
    echo "amphora-$1:gpu-dryrun"
  fi
}

model_image() { if gpu_mode; then echo "$VLLM_IMAGE"; else echo "amphora-stubmodel:gpu-dryrun"; fi; }

# The driver's nvidia-smi: on the host, or in the driver root when the GPU
# Operator installed the driver. On AKS there is no shell on the node: in the driver's pod.
host_nvidia_smi() {
  if aks_mode; then
    kubectl exec -n gpu-operator daemonset/nvidia-driver-daemonset -c nvidia-driver-ctr -- nvidia-smi "$@"
  elif command -v nvidia-smi >/dev/null; then nvidia-smi "$@"; else sudo chroot /run/nvidia/driver nvidia-smi "$@"; fi
}

multinode() { [ "$NODES" -ge 2 ]; }
three_nodes() { [ "$NODES" = 3 ]; }
case "$NODES" in
  1 | 2) ;;
  3) if [ "$MODE" = gpu ] || mig_mode; then die "AMPHORA_GPU_NODES=3 is for the aks and kind modes, without MIG"; fi ;;
  *) die "AMPHORA_GPU_NODES is 1, 2 or 3, not $NODES" ;;
esac

# The first GPU node (the k3s server, or kind's control plane) and, with two
# nodes, the second one, by the role label bootstrap.sh gives them.
ROLE_LABEL=amphora-gpu-test/node
node_name() {
  local n; n="$(kubectl get nodes -l "$ROLE_LABEL=first" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
  [ -n "$n" ] || n="$(kubectl get nodes -o jsonpath='{.items[0].metadata.name}')"
  echo "$n"
}
second_node() { kubectl get nodes -l "$ROLE_LABEL=second" -o jsonpath='{.items[0].metadata.name}'; }
third_node() { kubectl get nodes -l "$ROLE_LABEL=third" -o jsonpath='{.items[0].metadata.name}'; }
gpu_nodes() {
  if three_nodes; then echo "$(node_name) $(second_node) $(third_node)"
  elif multinode; then echo "$(node_name) $(second_node)"
  else node_name; fi
}

# node_power <node> off|on: takes a machine away without telling Kubernetes, and gives it back.
# On AKS its VM is powered off at once, still allocated, so that it can be started again.
node_power() {
  if ! aks_mode; then
    docker "$([ "$2" = off ] && echo pause || echo unpause)" "$1" >/dev/null; return
  fi
  # azure:///subscriptions/<id>/resourceGroups/<group>/providers/Microsoft.Compute/virtualMachineScaleSets/<set>/virtualMachines/<n>
  local id group set
  id="$(kubectl get node "$1" -o jsonpath='{.spec.providerID}')"
  [[ "$id" =~ /resourceGroups/([^/]+)/.*/virtualMachineScaleSets/([^/]+)/virtualMachines/([0-9]+)$ ]] || return 1
  group="${BASH_REMATCH[1]}"; set="${BASH_REMATCH[2]}"; id="${BASH_REMATCH[3]}"
  if [ "$2" = off ]; then
    az vmss stop -g "$group" -n "$set" --instance-ids "$id" --skip-shutdown -o none
  else
    az vmss start -g "$group" -n "$set" --instance-ids "$id" -o none
  fi
}

# agent_ssh <command>: runs a command on the second machine (gpu mode), as the same user.
agent_ssh() {
  [ -n "$AGENT" ] || die "AMPHORA_GPU_AGENT is not set"
  # shellcheck disable=SC2029 # the arguments are a command for the remote shell
  ssh -i "$HOME/.ssh/amphora-node" -o StrictHostKeyChecking=accept-new -o ConnectTimeout=10 "$(id -un)@$AGENT" "$@"
}

mig_slices_ready() { local n; n="$(gpu_allocatable "$1")"; [ "${n:-0}" -ge 2 ]; } # mig_slices_ready <node>

# mig_node <node>: marks the node MIG-capable and gives it its slices: from the GPU
# Operator's MIG manager, or in kind mode as a resource the node only advertises.
mig_node() {
  kubectl label node "$1" --overwrite amphora.amphora.sh/gpu-mig-capable=true >/dev/null
  if gpu_mode; then
    kubectl label node "$1" --overwrite "nvidia.com/mig.config=all-$MIG_PROFILE" >/dev/null
  else
    kubectl patch node "$1" --subresource=status --type=merge -p \
      "{\"status\": {\"capacity\": {\"$(gpu_resource)\": \"$((KIND_MIG_SLICES * KIND_GPUS))\"}}}" >/dev/null
  fi
  wait_for 300 mig_slices_ready "$1" && return
  gpu_mode || return 1
  # A layout change that was interrupted stays "pending" and is not tried
  # again: ask for it anew.
  log "$1 has no $(gpu_resource) slices yet: asking for them again"
  kubectl label node "$1" nvidia.com/mig.config- >/dev/null
  sleep 5
  kubectl label node "$1" --overwrite "nvidia.com/mig.config=all-$MIG_PROFILE" >/dev/null
  wait_for 600 mig_slices_ready "$1"
}

# The context must be the one this suite created, never an ambient cluster.
check_context() {
  local ctx
  ctx="$(kubectl config current-context 2>/dev/null || true)"
  case "$MODE:$ctx" in
    gpu:default | "kind:kind-$KIND_CLUSTER" | "aks:$AKS_CLUSTER") ;;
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
