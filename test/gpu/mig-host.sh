#!/usr/bin/env bash
# Runs on a fresh Ubuntu VM with one MIG-capable GPU (A100, H100, RTX PRO 6000) before
# bootstrap.sh: installs the NVIDIA server driver from Ubuntu's archive if there
# is none, then turns MIG mode on. Its last line is "reboot" when the VM must
# restart before running this again, or "ready" when MIG mode is on. Exits
# non-zero when MIG cannot be enabled on this machine.
#
# Enabling MIG mode resets the GPU, which a cloud VM can only do by restarting,
# so this happens here, before the cluster exists, and not in the GPU Operator.
set -euo pipefail

DRIVER="${AMPHORA_NVIDIA_DRIVER:-}" # e.g. nvidia:580-server; empty: ubuntu-drivers' choice
MIN_DRIVER=580                      # vLLM v0.34.0 is built on CUDA 13.0

if ! command -v nvidia-smi >/dev/null; then
  echo "installing the NVIDIA server driver" >&2
  sudo DEBIAN_FRONTEND=noninteractive apt-get update -qq
  sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq ubuntu-drivers-common >/dev/null
  # shellcheck disable=SC2086 # empty means "let ubuntu-drivers choose"
  sudo DEBIAN_FRONTEND=noninteractive ubuntu-drivers install --gpgpu $DRIVER
  if ! command -v nvidia-smi >/dev/null; then
    # --gpgpu installs the headless driver (an -open one for GPUs that need it, e.g.
    # Blackwell); nvidia-smi comes with the matching utils.
    v="$(dpkg-query -W -f='${Package}\n' 'nvidia-headless-no-dkms-*-server*' 2>/dev/null |
      grep -o '[0-9]\+' | head -1 || true)"
    [ -n "$v" ] || { echo "no NVIDIA driver was installed" >&2; exit 1; }
    sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "nvidia-utils-$v-server" >/dev/null
  fi
  echo reboot
  exit 0
fi
if ! nvidia-smi -L >/dev/null 2>&1; then echo reboot; exit 0; fi # driver installed, not loaded yet

version="$(nvidia-smi --query-gpu=driver_version --format=csv,noheader | head -1)"
[ "${version%%.*}" -ge "$MIN_DRIVER" ] || { echo "driver $version is older than $MIN_DRIVER" >&2; exit 1; }
nvidia-smi -L >&2

mig() { nvidia-smi --query-gpu="mig.mode.$1" --format=csv,noheader | head -1 | tr -d ' '; }
if [ "$(mig current)" = Enabled ]; then echo ready; exit 0; fi
sudo nvidia-smi -i 0 -mig 1 >&2 || { echo "nvidia-smi -mig 1 failed: MIG cannot be enabled here" >&2; exit 1; }
if [ "$(mig current)" = Enabled ]; then echo ready; elif [ "$(mig pending)" = Enabled ]; then echo reboot; else
  echo "MIG mode is neither on nor pending after nvidia-smi -mig 1" >&2; exit 1
fi
