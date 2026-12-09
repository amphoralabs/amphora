#!/usr/bin/env bash
# Gathers everything needed to review a run into one tarball, so the evidence
# outlives the machine: results and timings, the state of every Amphora
# resource, events, logs, GPU details and the audit report.
source "$(dirname "$0")/lib.sh"
check_context

dir="$OUT/evidence"
rm -rf "$dir"; mkdir -p "$dir"

run() { # run <file> <command...>: output (and errors) of the command into the file
  local f="$dir/$1"; shift
  "$@" >"$f" 2>&1 || echo "(exit $?)" >>"$f"
}

run versions.txt sh -c 'kubectl version; uname -a; cat /etc/os-release'
run nodes.yaml kubectl get nodes -o yaml
run amphora.yaml kubectl get modeldeployments,pausepools -A -o yaml
run pods.txt kubectl get pods -A -o wide
run pods.yaml kubectl get pods -n "$NS" -o yaml
run events.txt kubectl get events -A --sort-by=.lastTimestamp
run manager.log kubectl logs -n amphora-system deployment/amphora-controller-manager --tail=-1
run proxy.log kubectl logs -n amphora-system deployment/amphora-proxy --tail=-1
for ns in "$NS" "$NS_B"; do
  for pod in $(kubectl get pods -n "$ns" -o name 2>/dev/null); do
    run "logs-$ns-${pod#pod/}.txt" kubectl logs -n "$ns" "$pod" --all-containers --tail=500
  done
done
if gpu_mode; then
  run nvidia-smi.txt host_nvidia_smi -q
  if mig_mode; then
    run mig-devices.txt host_nvidia_smi -L
    run mig-instances.txt sh -c 'if command -v nvidia-smi >/dev/null; then sudo nvidia-smi mig -lgi
      else sudo chroot /run/nvidia/driver nvidia-smi mig -lgi; fi'
  fi
  run gpu-operator.txt sh -c 'helm list -n gpu-operator; kubectl get pods -n gpu-operator -o wide'
  # k3s crashes and restarts (each one also drops every port-forward).
  run k3s-restarts.txt sh -c "sudo journalctl -u k3s --no-pager | grep -E 'level=fatal|Main process exited|Started k3s' || true"
fi
cp -R "$OUT"/*.tsv "$OUT"/*.txt "$OUT"/*.md "$OUT"/*.log "$dir"/ 2>/dev/null || true
(cd "$REPO_ROOT" && git rev-parse HEAD) >"$dir/commit.txt"

tarball="$STATE/amphora-gpu-evidence-$(date -u +%Y%m%dT%H%M%SZ).tar.gz"
tar -czf "$tarball" -C "$OUT" evidence
log "evidence: $tarball (copy it off the machine before it stops)"
