#!/usr/bin/env bash
# Rents one GPU machine on AWS EC2, runs the validation suite on it, copies the
# evidence back and removes everything it created.
#
#   test/gpu/aws.sh up       checks, then launches the machine
#   test/gpu/aws.sh run      bootstrap.sh, run.sh and collect.sh on it; evidence copied back
#   test/gpu/aws.sh ssh [cmd] a shell on it, or runs cmd there
#   test/gpu/aws.sh down     terminates it, deletes its security group and key pair
#   test/gpu/aws.sh status   what this script created that still exists
#
# Uses the AWS CLI's normal credentials, in AMPHORA_AWS_REGION (default:
# AWS_REGION). Everything it creates is tagged amphora-gpu-test=true and
# `down` finds it by that tag, so it works even without the local state.
# The machine stops itself, and is then deleted with its disk, after
# AMPHORA_AWS_HOURS (default 4) whatever happens to this script.
# With AMPHORA_GPU_MIG=true (a MIG-capable type, e.g. g7e.2xlarge), `up` also
# installs the NVIDIA driver and turns MIG mode on, restarting the machine.
# With AMPHORA_GPU_NODES=2 it rents two machines; the second joins the first's
# cluster as a k3s agent over the private network (not with MIG).
set -euo pipefail

GPU_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$GPU_DIR/../.." && pwd)"
REGION="${AMPHORA_AWS_REGION:-${AWS_REGION:-${AWS_DEFAULT_REGION:-}}}"
INSTANCE_TYPE="${AMPHORA_AWS_INSTANCE_TYPE:-g6.2xlarge}"
NODES="${AMPHORA_GPU_NODES:-1}"
case "$INSTANCE_TYPE" in g6.xlarge) VCPUS_PER=4 ;; *) VCPUS_PER=8 ;; esac
VCPUS_NEEDED="${AMPHORA_AWS_VCPUS:-$((VCPUS_PER * NODES))}"
HOURS="${AMPHORA_AWS_HOURS:-4}"
DISK_GB="${AMPHORA_AWS_DISK_GB:-200}"
MIG="${AMPHORA_GPU_MIG:-false}"
AMI_PARAM="/aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id"
STATE="${AMPHORA_AWS_STATE:-$REPO_ROOT/bin/gpu-aws}"
NAME=amphora-gpu-test
TAG_FILTER="Name=tag:$NAME,Values=true"
QUOTA_CODE=L-DB2E81BA # Running On-Demand G and VT instances (vCPUs)

log() { printf '%s  %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }
die() { log "ERROR: $*"; exit 1; }

[ -n "$REGION" ] || die "set AMPHORA_AWS_REGION (or AWS_REGION)"
command -v aws >/dev/null || die "the AWS CLI is needed"
mkdir -p "$STATE"; chmod 700 "$STATE"
ec2() { aws ec2 --region "$REGION" --output text "$@"; }
tags() { echo "ResourceType=$1,Tags=[{Key=$NAME,Value=true},{Key=Name,Value=$NAME}${2:+,{Key=$NAME-node,Value=$2\}}]"; }
[ "$NODES" = 1 ] || [ "$MIG" != true ] || die "two machines are not supported with MIG"

# --- finding what exists -------------------------------------------------------

live_instances() { # ids of our instances that are not terminated
  ec2 describe-instances --filters "$TAG_FILTER" \
    Name=instance-state-name,Values=pending,running,stopping,stopped,shutting-down \
    --query 'Reservations[].Instances[].InstanceId'
}
security_group() {
  ec2 describe-security-groups --filters "$TAG_FILTER" --query 'SecurityGroups[0].GroupId' | grep -v '^None$' || true
}
# ip <first|second> [public|private]: an address of the first or the second machine.
# Machines launched before the node tag existed count as the first.
ip() {
  local field=PublicIpAddress; [ "${2:-public}" = public ] || field=PrivateIpAddress
  ec2 describe-instances --filters "$TAG_FILTER" Name=instance-state-name,Values=running \
    --query "Reservations[].Instances[].[Tags[?Key=='$NAME-node']|[0].Value,$field]" |
    awk -v role="$1" '($1 == role || ($1 == "None" && role == "first")) && $2 != "None" {print $2; exit}'
}
public_ip() { ip first; }

SSH_OPTS=(-i "$STATE/id_ed25519" -o StrictHostKeyChecking=accept-new -o "UserKnownHostsFile=$STATE/known_hosts"
  -o ServerAliveInterval=30 -o ConnectTimeout=10)
# shellcheck disable=SC2029 # the arguments are a command for the remote shell
remote() { local ip; ip="$(public_ip)" || true; [ -n "$ip" ] || die "no running machine"; ssh "${SSH_OPTS[@]}" "ubuntu@$ip" "$@"; }

wait_ssh() { # wait_ssh [first|second]
  local deadline=$((SECONDS + 300))
  until ssh "${SSH_OPTS[@]}" "ubuntu@$(ip "${1:-first}")" true 2>/dev/null; do
    [ "$SECONDS" -lt "$deadline" ] || die "no SSH after 5 minutes (the machine is still running: aws.sh down)"
    sleep 5
  done
}

# --- up ------------------------------------------------------------------------

preflight() {
  local who quota
  who="$(aws sts get-caller-identity --output text --query Arn)" || die "no working AWS credentials"
  log "AWS identity: $who, region $REGION"
  [ -z "$(live_instances)" ] || die "a machine is already running (test/gpu/aws.sh status)"
  if quota="$(aws service-quotas get-service-quota --region "$REGION" --service-code ec2 \
    --quota-code "$QUOTA_CODE" --output text --query Quota.Value 2>/dev/null)"; then
    [ "${quota%.*}" -ge "$VCPUS_NEEDED" ] ||
      die "the G and VT on-demand quota in $REGION is $quota vCPUs; $INSTANCE_TYPE needs $VCPUS_NEEDED"
    log "G and VT on-demand quota: $quota vCPUs"
  else
    log "could not read the G and VT quota (permission?); continuing"
  fi
}

up() {
  preflight
  local azs vpc ami myip sg subnets subnet id=""
  azs="$(ec2 describe-instance-type-offerings --location-type availability-zone \
    --filters "Name=instance-type,Values=$INSTANCE_TYPE" --query 'InstanceTypeOfferings[].Location')"
  [ -n "$azs" ] || die "$INSTANCE_TYPE is not offered in $REGION"
  vpc="$(ec2 describe-vpcs --filters Name=is-default,Values=true --query 'Vpcs[0].VpcId')"
  [ "$vpc" != None ] || die "no default VPC in $REGION"
  subnets="$(ec2 describe-subnets --filters "Name=vpc-id,Values=$vpc" Name=default-for-az,Values=true \
    "Name=availability-zone,Values=$(echo "$azs" | tr '\t' ',')" --query 'Subnets[].SubnetId')"
  [ -n "$subnets" ] || die "the default VPC has no subnet in a zone offering $INSTANCE_TYPE ($azs)"
  ami="$(aws ssm get-parameter --region "$REGION" --name "$AMI_PARAM" --output text --query Parameter.Value)"
  myip="$(curl -fsS https://checkip.amazonaws.com | tr -d '[:space:]')"
  log "image $ami (Ubuntu 24.04), SSH allowed from $myip only"

  [ -f "$STATE/id_ed25519" ] || ssh-keygen -q -t ed25519 -N '' -C "$NAME" -f "$STATE/id_ed25519"
  rm -f "$STATE/known_hosts"
  [ "$(ec2 describe-key-pairs --filters "$TAG_FILTER" --query 'KeyPairs[0].KeyName')" = "$NAME" ] ||
    ec2 import-key-pair --key-name "$NAME" --public-key-material "fileb://$STATE/id_ed25519.pub" \
      --tag-specifications "$(tags key-pair)" >/dev/null
  sg="$(security_group)"
  if [ -z "$sg" ]; then
    sg="$(ec2 create-security-group --group-name "$NAME" --description "amphora GPU test: SSH from one address" \
      --vpc-id "$vpc" --tag-specifications "$(tags security-group)" --query GroupId)"
  fi
  ec2 authorize-security-group-ingress --group-id "$sg" --protocol tcp --port 22 --cidr "$myip/32" >/dev/null 2>&1 || true
  if [ "$NODES" -ge 2 ]; then # the two machines reach each other on every port (k3s, its network, SSH)
    ec2 authorize-security-group-ingress --group-id "$sg" \
      --ip-permissions "IpProtocol=-1,UserIdGroupPairs=[{GroupId=$sg}]" >/dev/null 2>&1 || true
  fi

  # The machine powers itself off HOURS after its first boot, and powering off
  # deletes it (InstanceInitiatedShutdownBehavior=terminate), disk included. A
  # restart (MIG mode) cancels a pending shutdown, so every boot sets the same
  # deadline again.
  {
    printf '#!/bin/sh\nhours=%s\n' "$HOURS"
    cat <<'EOF'
deadline=$(($(date +%s) + hours * 3600))
mkdir -p /var/lib/cloud/scripts/per-boot
cat >/var/lib/cloud/scripts/per-boot/amphora-deadline <<SCRIPT
#!/bin/sh
left=\$((($deadline - \$(date +%s)) / 60))
shutdown -h +\$((left > 0 ? left : 0))
SCRIPT
chmod 755 /var/lib/cloud/scripts/per-boot/amphora-deadline
/var/lib/cloud/scripts/per-boot/amphora-deadline
EOF
  } >"$STATE/user-data"
  # shellcheck disable=SC2054 # the commas are inside option values
  local args=(--image-id "$ami" --instance-type "$INSTANCE_TYPE" --key-name "$NAME"
    --security-group-ids "$sg" --instance-initiated-shutdown-behavior terminate
    --metadata-options HttpTokens=required,HttpEndpoint=enabled
    --block-device-mappings "DeviceName=/dev/sda1,Ebs={VolumeSize=$DISK_GB,VolumeType=gp3,Encrypted=true,DeleteOnTermination=true}"
    --user-data "file://$STATE/user-data" --count 1)
  # shellcheck disable=SC2086 # one subnet per word
  launch first $subnets
  if [ "$NODES" -ge 2 ]; then
    # The second machine in the first one's zone if it can, so they talk within one zone.
    local used; used="$(ec2 describe-instances --instance-ids "$id" --query 'Reservations[0].Instances[0].SubnetId')"
    # shellcheck disable=SC2086
    launch second "$used" $subnets
  fi
  wait_ssh first
  if [ "$NODES" -ge 2 ]; then wait_ssh second; fi
  if [ "$MIG" = true ]; then mig_host; fi
  log "ready: ubuntu@$(public_ip). Next: test/gpu/aws.sh run; afterwards: test/gpu/aws.sh down"
}

# launch <first|second> <subnet...>: launches one machine in the first subnet with capacity, sets id.
launch() {
  local role="$1" subnet out; shift; id=""
  for subnet in "$@"; do
    # A dry run first: it checks permissions and the request without starting anything.
    out="$(ec2 run-instances "${args[@]}" --tag-specifications "$(tags instance "$role")" "$(tags volume)" \
      --subnet-id "$subnet" --dry-run 2>&1 || true)"
    grep -q DryRunOperation <<<"$out" || die "the launch request was refused: $out"
    if id="$(ec2 run-instances "${args[@]}" --tag-specifications "$(tags instance "$role")" "$(tags volume)" \
      --subnet-id "$subnet" --query 'Instances[0].InstanceId' 2>"$STATE/launch.err")"; then
      break
    fi
    grep -q InsufficientInstanceCapacity "$STATE/launch.err" || die "launch failed: $(cat "$STATE/launch.err")"
    log "no $INSTANCE_TYPE capacity in subnet $subnet; trying the next zone"; id=""
  done
  [ -n "$id" ] || die "no zone in $REGION had $INSTANCE_TYPE capacity for the $role machine; try later (aws.sh down)"
  log "launched $id ($INSTANCE_TYPE, $role); it deletes itself at $(date -u -d "+$HOURS hours" +%H:%M) UTC at the latest"
  ec2 wait instance-running --instance-ids "$id"
}

# Restarts the machine from inside (no extra AWS permission) and waits until it
# is back, which a new boot id shows.
restart() {
  local before now deadline=$((SECONDS + 600))
  before="$(remote cat /proc/sys/kernel/random/boot_id)"
  remote sudo systemctl reboot || true
  until now="$(remote cat /proc/sys/kernel/random/boot_id 2>/dev/null)" && [ -n "$now" ] && [ "$now" != "$before" ]; do
    [ "$SECONDS" -lt "$deadline" ] || die "the machine did not come back within 10 minutes (aws.sh down)"
    sleep 10
  done
}

# Installs the driver and turns MIG mode on, restarting the machine when needed.
mig_host() {
  scp -q "${SSH_OPTS[@]}" "$GPU_DIR/mig-host.sh" "ubuntu@$(public_ip):"
  local i step
  for i in 1 2 3; do
    step="$(remote "AMPHORA_NVIDIA_DRIVER=${AMPHORA_NVIDIA_DRIVER:-} bash mig-host.sh" | tail -1)" ||
      die "MIG cannot be enabled on this machine (see above); remove it: test/gpu/aws.sh down"
    case "$step" in
      ready) log "MIG mode is on"; remote nvidia-smi mig -lgip >&2 || true; return ;;
      reboot) log "restarting the machine ($i)"; restart ;;
      *) die "unexpected answer from mig-host.sh: $step" ;;
    esac
  done
  die "MIG mode is still not on after 3 restarts (test/gpu/aws.sh down)"
}

# --- run -----------------------------------------------------------------------

run() {
  local ip; ip="$(public_ip)" || true
  [ -n "$ip" ] || die "no running machine (test/gpu/aws.sh up)"
  if ! remote test -f suite.log; then
    local ref; ref="$(git -C "$REPO_ROOT" rev-parse HEAD)"
    git -C "$REPO_ROOT" diff --quiet HEAD || log "uncommitted changes are NOT shipped; testing $ref"
    git -C "$REPO_ROOT" bundle create "$STATE/src.bundle" HEAD 2>/dev/null
    scp -q "${SSH_OPTS[@]}" "$STATE/src.bundle" "$GPU_DIR/remote.sh" "$REPO_ROOT/go.mod" "ubuntu@$ip:"
    if [ "$NODES" -ge 2 ]; then node_key; fi
    log "starting the suite on $ip at $ref"
    # Detached, so a dropped SSH connection does not stop it; `run` again
    # only reattaches. With MIG, mig-host.sh installed the driver on the host.
    local multi=""
    if [ "$NODES" -ge 2 ]; then multi="AMPHORA_GPU_NODES=$NODES AMPHORA_GPU_AGENT=$(ip second private)"; fi
    remote "nohup env AMPHORA_DRIVER_PREINSTALLED=$MIG AMPHORA_GPU_MIG=$MIG AMPHORA_GPU_REGION=$REGION $multi \
      ${AMPHORA_GPU_MIG_PROFILE:+AMPHORA_GPU_MIG_PROFILE=$AMPHORA_GPU_MIG_PROFILE} \
      ${AMPHORA_GPU_SHARES:+AMPHORA_GPU_SHARES=$AMPHORA_GPU_SHARES} \
      ${AMPHORA_TAG:+AMPHORA_TAG=$AMPHORA_TAG} bash remote.sh >suite.log 2>&1 </dev/null &"
  else
    log "the suite was already started; following it"
  fi
  remote 'tail -n +1 -f suite.log & while [ ! -f suite.done ]; do sleep 10; done; sleep 1; kill $!'
  mkdir -p "$STATE/evidence"
  scp -q "${SSH_OPTS[@]}" "ubuntu@$ip:amphora-gpu/amphora-gpu-evidence-*.tar.gz" "$STATE/evidence/" ||
    log "no evidence tarball to copy"
  scp -q "${SSH_OPTS[@]}" "ubuntu@$ip:suite.log" "$STATE/evidence/suite-$(date -u +%Y%m%dT%H%M%SZ).log"
  log "evidence in $STATE/evidence; the machine is still running: test/gpu/aws.sh down"
  local rc; rc="$(remote cat suite.done)"
  [ "$rc" = 0 ] || die "the suite failed (exit $rc)"
}

# A key of the test's own, made here, with which the first machine reaches the
# second over SSH (to join it to the cluster, copy images and model files, and
# stop it in the node-loss check). It opens nothing but the second machine.
node_key() {
  [ -f "$STATE/node_key" ] || ssh-keygen -q -t ed25519 -N '' -C "$NAME-node" -f "$STATE/node_key"
  local second; second="$(ip second)"; [ -n "$second" ] || die "the second machine is not running"
  # shellcheck disable=SC2029 # the key is meant to expand here
  ssh "${SSH_OPTS[@]}" "ubuntu@$second" "grep -qxF '$(cat "$STATE/node_key.pub")' .ssh/authorized_keys ||
    echo '$(cat "$STATE/node_key.pub")' >>.ssh/authorized_keys"
  remote 'mkdir -p .ssh && cat >.ssh/amphora-node && chmod 600 .ssh/amphora-node' <"$STATE/node_key"
}

# --- down and status ---------------------------------------------------------

down() {
  local ids sg vols
  ids="$(live_instances)"
  if [ -n "$ids" ]; then
    log "terminating $ids"
    # shellcheck disable=SC2086 # one id per word
    ec2 terminate-instances --instance-ids $ids >/dev/null
    # shellcheck disable=SC2086
    ec2 wait instance-terminated --instance-ids $ids
  fi
  sg="$(security_group)"
  if [ -n "$sg" ]; then log "deleting security group $sg"; ec2 delete-security-group --group-id "$sg"; fi
  if [ "$(ec2 describe-key-pairs --filters "$TAG_FILTER" --query 'KeyPairs[0].KeyName')" = "$NAME" ]; then
    log "deleting key pair $NAME"; ec2 delete-key-pair --key-name "$NAME"
  fi
  vols="$(ec2 describe-volumes --filters "$TAG_FILTER" Name=status,Values=available --query 'Volumes[].VolumeId')"
  for v in $vols; do log "deleting volume $v"; ec2 delete-volume --volume-id "$v"; done
  status
}

status() {
  local found=0 out
  out="$(ec2 describe-instances --filters "$TAG_FILTER" \
    --query 'Reservations[].Instances[].[InstanceId,State.Name,InstanceType,LaunchTime,PublicIpAddress]')"
  out="$(grep -v terminated <<<"$out" || true)"
  if [ -n "$out" ]; then echo "instances:"; echo "$out"; found=1; fi
  out="$(security_group)"; if [ -n "$out" ]; then echo "security group: $out"; found=1; fi
  out="$(ec2 describe-key-pairs --filters "$TAG_FILTER" --query 'KeyPairs[].KeyName')"
  if [ -n "$out" ]; then echo "key pair: $out"; found=1; fi
  out="$(ec2 describe-volumes --filters "$TAG_FILTER" --query 'Volumes[].[VolumeId,State]')"
  if [ -n "$out" ]; then echo "volumes:"; echo "$out"; found=1; fi
  [ "$found" = 1 ] || log "nothing of ours exists in $REGION"
}

case "${1:-}" in
  up) up ;;
  run) run ;;
  ssh) remote "${@:2}" ;;
  down) down ;;
  status) status ;;
  *) sed -n '2,19p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
