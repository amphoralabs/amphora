#!/usr/bin/env bash
# Rents one GPU VM on Azure (or two), runs the validation suite on it, copies the
# evidence back and removes everything it created.
#
#   test/gpu/azure.sh up        checks, then creates the VM; with AMPHORA_GPU_MIG=true also turns MIG on
#   test/gpu/azure.sh run       bootstrap.sh, run.sh and collect.sh on it; evidence copied back
#   test/gpu/azure.sh again [check...]  once more on the same VM, with other AMPHORA_GPU_* settings
#   test/gpu/azure.sh ssh [cmd] a shell on it, or runs cmd there
#   test/gpu/azure.sh down      deletes the resource group, and with it everything created
#   test/gpu/azure.sh status    what still exists
#
# Uses the az CLI's current login, in AMPHORA_AZURE_REGION. Everything lives in
# one resource group (AMPHORA_AZURE_GROUP), so a login limited to that group is
# enough. Azure's auto-shutdown deallocates the VM, which stops compute billing,
# AMPHORA_AZURE_HOURS (default 4) after `up` whatever happens to this script;
# the disk remains until `down`. A shutdown from inside an Azure VM does not
# stop billing, so nothing relies on one.
#
# AMPHORA_AZURE_VM_SIZE=Standard_NC48ads_A100_v4 is one VM with two GPUs.
# With AMPHORA_GPU_NODES=2 it rents two VMs in one network; the second joins the
# first's cluster as a k3s agent.
set -euo pipefail

GPU_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$GPU_DIR/../.." && pwd)"
REGION="${AMPHORA_AZURE_REGION:-}"
SIZE="${AMPHORA_AZURE_VM_SIZE:-Standard_NC24ads_A100_v4}"
GROUP="${AMPHORA_AZURE_GROUP:-amphora-gpu-test}"
ZONE="${AMPHORA_AZURE_ZONE:-}" # availability zone (1, 2 or 3); empty: Azure chooses
HOURS="${AMPHORA_AZURE_HOURS:-4}"
DISK_GB="${AMPHORA_AZURE_DISK_GB:-200}"
# TrustedLaunch with Secure Boot off, so the GPU Operator's or a DKMS-built
# driver can load; set Standard where the size does not support TrustedLaunch.
SECURITY_TYPE="${AMPHORA_AZURE_SECURITY_TYPE:-TrustedLaunch}"
IMAGE="Canonical:ubuntu-24_04-lts:server:latest"
MIG="${AMPHORA_GPU_MIG:-false}"
NODES="${AMPHORA_GPU_NODES:-1}"
STATE="${AMPHORA_AZURE_STATE:-$REPO_ROOT/bin/gpu-azure}"
VM=amphora-gpu-test
VM2=$VM-2
ADMIN=azureuser

log() { printf '%s  %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }
die() { log "ERROR: $*"; exit 1; }

[ -n "$REGION" ] || die "set AMPHORA_AZURE_REGION (for example swedencentral)"
command -v az >/dev/null || die "the Azure CLI is needed"
mkdir -p "$STATE"; chmod 700 "$STATE"

SSH_OPTS=(-i "$STATE/id_ed25519" -o StrictHostKeyChecking=accept-new -o "UserKnownHostsFile=$STATE/known_hosts"
  -o ServerAliveInterval=30 -o ConnectTimeout=10)

group_exists() { [ "$(az group exists -n "$GROUP" -o tsv)" = true ]; }
# These take a VM name; without one they mean the first VM.
vm_exists() { group_exists && az vm show -g "$GROUP" -n "${1:-$VM}" -o none 2>/dev/null; }
public_ip() { vm_exists "${1:-$VM}" && az vm show -d -g "$GROUP" -n "${1:-$VM}" --query publicIps -o tsv; }
private_ip() { az vm show -d -g "$GROUP" -n "$1" --query privateIps -o tsv; }
# shellcheck disable=SC2029 # the arguments are a command for the remote shell
remote() { local ip; ip="$(public_ip)" || true; [ -n "$ip" ] || die "no VM"; ssh "${SSH_OPTS[@]}" "$ADMIN@$ip" "$@"; }

wait_ssh() { # wait_ssh <vm>
  local ip; ip="$(public_ip "$1")"
  local deadline=$((SECONDS + 600))
  until ssh "${SSH_OPTS[@]}" "$ADMIN@$ip" true 2>/dev/null; do
    [ "$SECONDS" -lt "$deadline" ] || die "no SSH to $ip after 10 minutes (the VM still exists: azure.sh down)"
    sleep 5
  done
}

# --- up ------------------------------------------------------------------------

preflight() {
  local who sku family vcpus restricted usage used limit
  who="$(az account show --query '[user.name, name]' -o tsv | paste -sd ' ')" || die "not signed in (az login)"
  log "Azure identity: $who; region $REGION; resource group $GROUP"
  ! vm_exists || die "a VM already exists (test/gpu/azure.sh status)"
  # Subscription-wide reads: a login limited to the resource group may not have them.
  # (-o tsv prints each element of a list on its own line, so they are joined for read.)
  if sku="$(az vm list-skus -l "$REGION" --size "$SIZE" --resource-type virtualMachines \
    --query "[?name=='$SIZE'] | [0].[family, capabilities[?name=='vCPUs'].value | [0], length(restrictions)]" -o tsv |
    paste -sd ' ')"; then
    [ -n "$sku" ] || die "$SIZE is not offered in $REGION"
    read -r family vcpus restricted <<<"$sku"
    [ "$restricted" = 0 ] || die "$SIZE is restricted in $REGION for this subscription"
    # The size's family and all VMs in the region each have their own vCPU limit.
    local q
    vcpus=$((vcpus * NODES))
    for q in "$family" cores; do
      usage="$(az vm list-usage -l "$REGION" --query "[?name.value=='$q'] | [0].[currentValue, limit]" -o tsv |
        paste -sd ' ')" || continue
      [ -n "$usage" ] || continue
      read -r used limit <<<"$usage"
      [ $((limit - used)) -ge "$vcpus" ] ||
        die "the $q quota in $REGION has $((limit - used)) of $limit vCPUs free; $NODES x $SIZE needs $vcpus"
      log "$q quota: $used of $limit vCPUs in use; $NODES x $SIZE needs $vcpus"
    done
  else
    log "could not read the VM sizes or quota (permission?); continuing"
  fi
}

# Installs the driver and, with MIG, turns MIG mode on, restarting the VM when needed.
mig_host() { # mig_host <vm>
  local vm="$1" ip i step
  ip="$(public_ip "$vm")"
  scp -q "${SSH_OPTS[@]}" "$GPU_DIR/mig-host.sh" "$ADMIN@$ip:"
  for i in 1 2 3; do
    # shellcheck disable=SC2029 # the driver name is meant to expand here
    step="$(ssh "${SSH_OPTS[@]}" "$ADMIN@$ip" "AMPHORA_GPU_MIG=$MIG AMPHORA_NVIDIA_DRIVER=${AMPHORA_NVIDIA_DRIVER:-} bash mig-host.sh" | tail -1)" ||
      die "$vm could not be prepared (see above); remove it: test/gpu/azure.sh down"
    case "$step" in
      ready) log "driver ready, MIG: $MIG ($vm)"; return ;;
      reboot) log "restarting $vm ($i)"; az vm restart -g "$GROUP" -n "$vm" -o none; wait_ssh "$vm" ;;
      *) die "unexpected answer from mig-host.sh: $step" ;;
    esac
  done
  die "$vm is still not ready after 3 restarts (test/gpu/azure.sh down)"
}

up() {
  preflight
  local myip vm
  myip="$(curl -fsS https://checkip.amazonaws.com | tr -d '[:space:]')"
  [ -f "$STATE/id_ed25519" ] || ssh-keygen -q -t ed25519 -N '' -C "$VM" -f "$STATE/id_ed25519"
  rm -f "$STATE/known_hosts"

  # A new subscription has none of these registered; registering is free and idempotent.
  local p
  for p in Microsoft.Compute Microsoft.Network Microsoft.DevTestLab; do
    [ "$(az provider show -n "$p" --query registrationState -o tsv)" = Registered ] ||
      az provider register -n "$p" --wait || die "could not register $p (needs rights on the subscription)"
  done
  az group create -n "$GROUP" -l "$REGION" --tags amphora-gpu-test=true -o none
  az network nsg create -g "$GROUP" -n "$VM-nsg" --tags amphora-gpu-test=true -o none
  az network nsg rule create -g "$GROUP" --nsg-name "$VM-nsg" -n ssh-from-one-address --priority 100 \
    --access Allow --protocol Tcp --direction Inbound --source-address-prefixes "$myip/32" \
    --destination-port-ranges 22 -o none
  log "SSH allowed from $myip only"
  create_vm "$VM"
  if [ "$NODES" -ge 2 ]; then create_vm "$VM2"; fi
  local vms=("$VM"); if [ "$NODES" -ge 2 ]; then vms+=("$VM2"); fi
  for vm in "${vms[@]}"; do
    wait_ssh "$vm"
    mig_host "$vm"
  done
  log "ready: $ADMIN@$(public_ip). Next: test/gpu/azure.sh run; afterwards: test/gpu/azure.sh down"
}

# create_vm <name>: one VM, with its auto-shutdown set at once. Both VMs are in one
# virtual network, inside which Azure's default rules allow every port.
create_vm() {
  local vm="$1" off
  log "creating $vm: $SIZE in $REGION (Ubuntu 24.04)"
  local security=(--security-type "$SECURITY_TYPE")
  [ "$SECURITY_TYPE" != TrustedLaunch ] || security+=(--enable-secure-boot false --enable-vtpm true)
  az vm create -g "$GROUP" -n "$vm" --size "$SIZE" --image "$IMAGE" "${security[@]}" ${ZONE:+--zone "$ZONE"} \
    --admin-username "$ADMIN" --ssh-key-values "$STATE/id_ed25519.pub" --nsg "$VM-nsg" \
    --vnet-name "${VM}VNET" --subnet "${VM}Subnet" \
    --public-ip-sku Standard --os-disk-size-gb "$DISK_GB" --storage-sku Premium_LRS \
    --os-disk-delete-option Delete --nic-delete-option Delete --tags amphora-gpu-test=true \
    -o none 2>"$STATE/launch.err" ||
    die "$vm was not created: $(tail -5 "$STATE/launch.err") (remove the rest: test/gpu/azure.sh down)"
  off="$(date -u -d "+$HOURS hours" +%H%M)"
  az vm auto-shutdown -g "$GROUP" -n "$vm" --time "$off" -o none
  log "created; Azure deallocates it at ${off:0:2}:${off:2} UTC at the latest"
}

# --- run -----------------------------------------------------------------------

run() { # run [check...]
  local ip; ip="$(public_ip)" || true
  [ -n "$ip" ] || die "no VM (test/gpu/azure.sh up)"
  if ! remote test -f suite.log; then
    local ref; ref="$(git -C "$REPO_ROOT" rev-parse HEAD)"
    git -C "$REPO_ROOT" diff --quiet HEAD || log "uncommitted changes are NOT shipped; testing $ref"
    git -C "$REPO_ROOT" bundle create "$STATE/src.bundle" HEAD 2>/dev/null
    scp -q "${SSH_OPTS[@]}" "$STATE/src.bundle" "$GPU_DIR/remote.sh" "$REPO_ROOT/go.mod" "$ADMIN@$ip:"
    local multi=""
    if [ "$NODES" -ge 2 ]; then
      node_key
      multi="AMPHORA_GPU_NODES=$NODES AMPHORA_GPU_AGENT=$(private_ip "$VM2")"
    fi
    log "starting the suite on $ip at $ref"
    # Detached, so a dropped SSH connection does not stop it; `run` again only
    # reattaches. mig-host.sh installed the driver on the host.
    remote "nohup env AMPHORA_DRIVER_PREINSTALLED=true AMPHORA_GPU_MIG=$MIG AMPHORA_GPU_REGION=$REGION $multi \
      AMPHORA_GPU_FAST_DISK=${AMPHORA_GPU_FAST_DISK:-/dev/nvme0n1} \
      ${AMPHORA_GPU_MIG_PROFILE:+AMPHORA_GPU_MIG_PROFILE=$AMPHORA_GPU_MIG_PROFILE} \
      ${AMPHORA_GPU_SHARES:+AMPHORA_GPU_SHARES=$AMPHORA_GPU_SHARES} \
      ${AMPHORA_TAG:+AMPHORA_TAG=$AMPHORA_TAG} bash remote.sh $* >suite.log 2>&1 </dev/null &"
  else
    log "the suite was already started; following it"
  fi
  remote 'tail -n +1 -f suite.log & while [ ! -f suite.done ]; do sleep 10; done; sleep 1; kill $!'
  mkdir -p "$STATE/evidence"
  scp -q "${SSH_OPTS[@]}" "$ADMIN@$ip:amphora-gpu/amphora-gpu-evidence-*.tar.gz" "$STATE/evidence/" ||
    log "no evidence tarball to copy"
  scp -q "${SSH_OPTS[@]}" "$ADMIN@$ip:suite.log" "$STATE/evidence/suite-$(date -u +%Y%m%dT%H%M%SZ).log"
  log "evidence in $STATE/evidence; the VM is still running: test/gpu/azure.sh down"
  local rc; rc="$(remote cat suite.done)"
  [ "$rc" = 0 ] || die "the suite failed (exit $rc)"
}

# The finished suite's log is kept under another name; MIG can be turned on, not off.
again() { # again [check...]
  remote test -f suite.done || die "no finished suite on the VM (test/gpu/azure.sh run)"
  if [ "$MIG" = true ]; then
    mig_host "$VM"
    if [ "$NODES" -ge 2 ]; then mig_host "$VM2"; fi
  fi
  remote "mv suite.log suite-$(date -u +%Y%m%dT%H%M%SZ).log && rm suite.done"
  run "$@"
}

# A key of the test's own, made here, with which the first VM reaches the second
# over SSH (to join it to the cluster, copy images and model files, and stop it in
# the node-loss checks). It opens nothing but the second VM.
node_key() {
  [ -f "$STATE/node_key" ] || ssh-keygen -q -t ed25519 -N '' -C "$VM-node" -f "$STATE/node_key"
  local second; second="$(public_ip "$VM2")" || true; [ -n "$second" ] || die "the second VM is not running"
  # shellcheck disable=SC2029 # the key is meant to expand here
  ssh "${SSH_OPTS[@]}" "$ADMIN@$second" "grep -qxF '$(cat "$STATE/node_key.pub")' .ssh/authorized_keys ||
    echo '$(cat "$STATE/node_key.pub")' >>.ssh/authorized_keys"
  remote 'mkdir -p .ssh && cat >.ssh/amphora-node && chmod 600 .ssh/amphora-node' <"$STATE/node_key"
}

# --- down and status -----------------------------------------------------------

down() {
  if group_exists; then
    log "deleting resource group $GROUP and everything in it"
    az group delete -n "$GROUP" --yes -o none
  fi
  status
}

status() {
  if ! group_exists; then log "resource group $GROUP does not exist: nothing of ours is left"; return; fi
  echo "resource group $GROUP:"
  az resource list -g "$GROUP" --query '[].[type, name]' -o tsv
  local vm
  for vm in "$VM" "$VM2"; do
    if vm_exists "$vm"; then echo "$vm: $(az vm show -d -g "$GROUP" -n "$vm" --query powerState -o tsv)"; fi
  done
}

case "${1:-}" in
  up) up ;;
  run) run "${@:2}" ;;
  again) again "${@:2}" ;;
  ssh) remote "${@:2}" ;;
  down) down ;;
  status) status ;;
  *) sed -n '2,21p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
