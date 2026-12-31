#!/usr/bin/env bash
# Rents a small Azure Kubernetes Service (AKS) cluster with one GPU node, runs the validation
# suite on it from this machine and removes everything it created.
#
#   test/gpu/aks.sh up            checks, arms the timer that deletes everything, then creates the cluster
#   test/gpu/aks.sh run [check..] bootstrap.sh, run.sh and collect.sh against it
#   test/gpu/aks.sh again [check..] only run.sh and collect.sh
#   test/gpu/aks.sh grow          adds two GPU nodes; then: AMPHORA_GPU_NODES=3 test/gpu/aks.sh run c26_three_nodes_spread ...
#   test/gpu/aks.sh env           prints the settings for kubectl and the other scripts here (eval it)
#   test/gpu/aks.sh down          deletes the resource group, and with it everything created
#   test/gpu/aks.sh status        what still exists
#
# Uses the az CLI's current login, in AMPHORA_AZURE_REGION. Everything lives in one resource
# group (AMPHORA_AKS_GROUP) plus the one AKS makes for its nodes, which goes with the cluster.
# AKS has no auto-shutdown. Instead a small container in the same group deletes the group
# AMPHORA_AZURE_HOURS (default 4) after `up`, whatever happens to this machine; `up` rents no
# node until that container has shown that it is signed in and can see the group.
set -euo pipefail

GPU_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$GPU_DIR/../.." && pwd)"
REGION="${AMPHORA_AZURE_REGION:-}"
GROUP="${AMPHORA_AKS_GROUP:-amphora-gpu-aks}"
SIZE="${AMPHORA_AZURE_VM_SIZE:-Standard_NC24ads_A100_v4}"
SYSTEM_SIZE="${AMPHORA_AKS_SYSTEM_SIZE:-Standard_D4s_v7}" # the node for everything but the models
ZONES="${AMPHORA_AKS_GPU_ZONES:-any 1 2 3}" # tried in turn for the GPU node; any: Azure chooses
K8S_VERSION="${AMPHORA_AKS_VERSION:-}" # empty: AKS's default
HOURS="${AMPHORA_AZURE_HOURS:-4}"
STATE="${AMPHORA_AKS_STATE:-$REPO_ROOT/bin/gpu-aks}"
CLUSTER=amphora-gpu-aks # lib.sh expects this context name
TIMER=delete-timer
CLI_IMAGE=mcr.microsoft.com/azure-cli:2.94.1

log() { printf '%s  %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }
die() { log "ERROR: $*"; exit 1; }

[ -n "$REGION" ] || die "set AMPHORA_AZURE_REGION (for example swedencentral)"
[[ "$HOURS" =~ ^[1-9][0-9]*$ ]] || die "AMPHORA_AZURE_HOURS is a whole number of hours, not '$HOURS'"
mkdir -p "$STATE"; chmod 700 "$STATE"

export AMPHORA_GPU_MODE=aks AMPHORA_GPU_STATE="$STATE" AMPHORA_GPU_REGION="$REGION" KUBECONFIG="$STATE/kubeconfig"

group_exists() { [ "$(az group exists -n "$GROUP" -o tsv)" = true ]; }

# --- up ------------------------------------------------------------------------

# size_fits <size> [count]: offered to this subscription in the region, with enough quota for them.
size_fits() {
  local sku family vcpus restricted q usage used limit
  sku="$(az vm list-skus -l "$REGION" --size "$1" --resource-type virtualMachines \
    --query "[?name=='$1'] | [0].[family, capabilities[?name=='vCPUs'].value | [0], length(restrictions[?type=='Location'])]" \
    -o tsv | paste -sd ' ')"
  [ -n "$sku" ] || die "$1 is not offered in $REGION"
  read -r family vcpus restricted <<<"$sku"
  [ "$restricted" = 0 ] || die "$1 is restricted in $REGION for this subscription"
  vcpus=$((vcpus * ${2:-1}))
  for q in "$family" cores; do
    usage="$(az vm list-usage -l "$REGION" --query "[?name.value=='$q'] | [0].[currentValue, limit]" -o tsv | paste -sd ' ')"
    read -r used limit <<<"$usage"
    [ $((limit - used)) -ge "$vcpus" ] || die "the $q quota in $REGION has $((limit - used)) of $limit vCPUs free; ${2:-1} x $1 needs $vcpus"
    log "$q quota: $used of $limit vCPUs in use; ${2:-1} x $1 needs $vcpus"
  done
}

preflight() {
  command -v az >/dev/null || die "the Azure CLI is needed"
  az account show -o none || die "not signed in (az login)"
  ! group_exists || die "resource group $GROUP already exists (test/gpu/aks.sh status)"
  size_fits "$SIZE"
  size_fits "$SYSTEM_SIZE"
}

# What the timer runs: signs in as the container's own identity, says so once it can see the
# group, and from the deadline on asks for the group's deletion until that ends the container
# too. The deadline is absolute, so a restart does not extend it.
# shellcheck disable=SC2016 # expanded in the container
TIMER_SCRIPT='
until az login --identity -o none 2>/dev/null && az group show -n "$GROUP" -o none 2>/dev/null; do sleep 10; done
echo "armed: deletes $GROUP at $(date -u -d "@$DEADLINE")"
while [ "$(date +%s)" -lt "$DEADLINE" ]; do sleep 20; done
while true; do
  az login --identity -o none && az group delete -n "$GROUP" --yes --no-wait && echo "deletion requested"
  sleep 120
done'

arm_timer() {
  local deadline scope
  deadline=$(($(date +%s) + HOURS * 3600))
  scope="$(az group show -n "$GROUP" --query id -o tsv)"
  az container create -g "$GROUP" -n "$TIMER" -l "$REGION" --image "$CLI_IMAGE" --os-type Linux --cpu 1 --memory 1.5 \
    --restart-policy Always --assign-identity '[system]' --role Contributor --scope "$scope" \
    --environment-variables GROUP="$GROUP" DEADLINE="$deadline" \
    --command-line "bash -c '$TIMER_SCRIPT'" -o none 2>"$STATE/timer.err" ||
    die "the timer was not created: $(tail -3 "$STATE/timer.err") (remove the rest: test/gpu/aks.sh down)"
  local until=$((SECONDS + 900))
  until az container logs -g "$GROUP" -n "$TIMER" 2>/dev/null | grep '^armed: ' >&2; do
    [ "$SECONDS" -lt "$until" ] || die "the timer did not report itself armed; no node was rented (test/gpu/aks.sh down)"
    sleep 10
  done
}

# gpu_pool <name> <count>: a node pool of GPU nodes. The size may have no capacity right now, in
# the region or in one zone.
gpu_pool() {
  local zone where
  for zone in $ZONES; do
    where=(); [ "$zone" = any ] || where=(--zones "$zone")
    log "creating $2 GPU node(s): $SIZE, zone $zone"
    if az aks nodepool add -g "$GROUP" --cluster-name "$CLUSTER" -n "$1" --mode User --node-count "$2" \
      --node-vm-size "$SIZE" --labels amphora-gpu-test/gpu=true --gpu-driver None --node-osdisk-size 200 "${where[@]}" -o none 2>"$STATE/gpu-pool.err"; then
      return
    fi
    log "not created: $(grep -oE '\(?[A-Za-z]*(Allocation|Capacity|Quota|NotAvailable)[A-Za-z]*\)?' "$STATE/gpu-pool.err" | head -1 || true) (see $STATE/gpu-pool.err)"
    az aks nodepool delete -g "$GROUP" --cluster-name "$CLUSTER" -n "$1" -o none 2>/dev/null || true
  done
  return 1
}

# Two more GPU nodes: together, or one by one where Azure finds them.
grow() {
  size_fits "$SIZE" 2
  gpu_pool gpu2 2 || { gpu_pool gpu2 1 && gpu_pool gpu3 1; } ||
    die "Azure has no two more $SIZE now; the cluster still costs money (test/gpu/aks.sh down)"
  kubectl get nodes -o wide
}

up() {
  preflight
  log "preparing tools, model files and keys on this machine, before anything is rented"
  "$GPU_DIR/bootstrap.sh" prepare
  # Registering is free and idempotent.
  local p
  for p in Microsoft.ContainerService Microsoft.ContainerInstance; do
    [ "$(az provider show -n "$p" --query registrationState -o tsv)" = Registered ] ||
      az provider register -n "$p" --wait || die "could not register $p (needs rights on the subscription)"
  done
  az group create -n "$GROUP" -l "$REGION" --tags amphora-gpu-test=true -o none
  log "arming the timer: everything is deleted $HOURS hours from now"
  arm_timer
  log "creating the AKS cluster with one $SYSTEM_SIZE"
  # Cilium enforces NetworkPolicies. No node image upgrades: one would restart the nodes mid-test.
  az aks create -g "$GROUP" -n "$CLUSTER" -l "$REGION" --node-resource-group "$GROUP-nodes" --tier free \
    ${K8S_VERSION:+--kubernetes-version "$K8S_VERSION"} --nodepool-name system --node-count 1 --node-vm-size "$SYSTEM_SIZE" \
    --network-plugin azure --network-plugin-mode overlay --network-dataplane cilium --node-os-upgrade-channel None \
    --no-ssh-key --tags amphora-gpu-test=true -o none 2>"$STATE/create.err" ||
    die "the cluster was not created: $(tail -5 "$STATE/create.err") (remove the rest: test/gpu/aks.sh down)"
  gpu_pool gpu 1 || die "no GPU node in any of: $ZONES; the cluster still costs money (test/gpu/aks.sh down)"
  rm -f "$KUBECONFIG"
  az aks get-credentials -g "$GROUP" -n "$CLUSTER" --file "$KUBECONFIG" -o none 2>/dev/null
  chmod 600 "$KUBECONFIG"
  kubectl get nodes -o wide
  log "ready. Next: test/gpu/aks.sh run; afterwards: test/gpu/aks.sh down"
}

# --- run -----------------------------------------------------------------------

# helm at the version the Makefile pins, from this checkout's bin/.
use_helm() {
  local v; v="$(sed -n 's/^HELM_VERSION ?= //p' "$REPO_ROOT/Makefile")"
  make -s -C "$REPO_ROOT" helm >/dev/null
  mkdir -p "$STATE/path"; ln -sf "$REPO_ROOT/bin/helm-$v" "$STATE/path/helm"
  export PATH="$STATE/path:$PATH"
}

run() { # run [check...]
  use_helm
  local rc=0
  "$GPU_DIR/bootstrap.sh" && "$GPU_DIR/run.sh" "$@" || rc=$?
  finish "$rc"
}

again() { # again [check...]
  use_helm
  local rc=0
  "$GPU_DIR/run.sh" "$@" || rc=$?
  finish "$rc"
}

finish() { # finish <exit code>
  "$GPU_DIR/collect.sh" || log "collect.sh failed"
  log "evidence in $STATE; the cluster is still running: test/gpu/aks.sh down"
  [ "$1" = 0 ] || die "the suite failed (exit $1)"
}

# --- down and status -----------------------------------------------------------

down() {
  if group_exists; then
    log "deleting resource group $GROUP and everything in it"
    az group delete -n "$GROUP" --yes -o none
  fi
  rm -f "$KUBECONFIG"
  status
}

status() {
  local g left=false
  for g in "$GROUP" "$GROUP-nodes"; do
    [ "$(az group exists -n "$g" -o tsv)" = true ] || continue
    left=true
    echo "resource group $g:"
    az resource list -g "$g" --query '[].[type, name]' -o tsv
  done
  $left || log "resource groups $GROUP and $GROUP-nodes do not exist: nothing of ours is left"
}

case "${1:-}" in
  up) up ;;
  run) run "${@:2}" ;;
  again) again "${@:2}" ;;
  env) for v in AMPHORA_GPU_MODE AMPHORA_GPU_STATE AMPHORA_GPU_REGION KUBECONFIG; do printf 'export %s=%q\n' "$v" "${!v}"; done ;;
  grow) grow ;;
  down) down ;;
  status) status ;;
  *) sed -n '2,21p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
