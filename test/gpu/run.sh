#!/usr/bin/env bash
# Runs the validation checks against the cluster bootstrap.sh prepared. Each
# check prints PASS, FAIL or SKIP and is written to $OUT/results.tsv; timings
# go to $OUT/timings.tsv. Run one check with: run.sh c04_release
source "$(dirname "$0")/lib.sh"
check_context

PKI="$STATE/pki"
PROXY_PORT=18443
METRICS_PORT=19090

# --- access through the proxy ----------------------------------------------

# The suite reaches the proxy through port-forwards, which end when the k3s
# API server restarts. forwards checks them through the proxy itself and starts
# again any that does not answer: before each check and before each request.
# Call it from the main shell only (not inside $(...)), so their PIDs are kept.
declare -A FORWARD_PID=()
proxy_answers() { curl -fsS -o /dev/null --max-time 5 --cacert "$PKI/ca.crt" "https://localhost:$PROXY_PORT/healthz"; }
metrics_answer() { curl -fsS -o /dev/null --max-time 5 "http://127.0.0.1:$METRICS_PORT/metrics"; }
# forward <local port> <target> <remote port> <probe>
forward() {
  "$4" 2>/dev/null && return
  if [ -n "${FORWARD_PID[$1]:-}" ]; then
    log "port-forward to $2 stopped answering; starting it again"
    kill "${FORWARD_PID[$1]}" 2>/dev/null || true
  fi
  kubectl port-forward -n amphora-system "$2" "$1:$3" >/dev/null 2>&1 &
  FORWARD_PID[$1]=$!
  FORWARDS="${FORWARDS:-} $!"
  wait_for 60 "$4"
}
forwards() {
  forward "$PROXY_PORT" svc/amphora-proxy 8080 proxy_answers &&
    forward "$METRICS_PORT" deployment/amphora-proxy 9090 metrics_answer
}
cleanup() {
  local p kids
  for p in ${FORWARDS:-}; do
    kids="$(pgrep -P "$p" || true)"
    # shellcheck disable=SC2086 # $kids is a list of process IDs
    kill "$p" $kids 2>/dev/null || true
  done
}
trap cleanup EXIT

# ask <model> <prompt> [curl args...]: prints the HTTP status, the body goes to $OUT/last-response
ask() {
  local model="$1" prompt="$2"; shift 2
  curl -sS -o "$OUT/last-response" -w '%{http_code}' --max-time 120 \
    --cacert "$PKI/ca.crt" --cert "$PKI/team-a.crt" --key "$PKI/team-a.key" \
    -H "X-Amphora-Model: $NS/$model" -H 'Content-Type: application/json' \
    -d "{\"model\": \"$model\", \"prompt\": \"$prompt\", \"max_tokens\": 8, \"temperature\": 0}" \
    "$@" "https://localhost:$PROXY_PORT/v1/completions" || echo 000
}

# --- deployments -------------------------------------------------------------

# gpu_resources [count]: the GPUs (or shares, or slices) a pod asks for, where the node offers any
gpu_resources() { if gpu_mode || mig_mode || [ "$KIND_GPUS" -ge 2 ]; then echo "resources: {limits: {$(gpu_resource): \"${1:-1}\"}}"; fi; }

# server_args <name> [gpu memory share] [extra args...]: vLLM's arguments, as a YAML list
server_args() {
  local name="$1" mem="${2:-0.35}"; shift 2 || shift $#
  local args=(--model /weights/models/qwen --served-model-name "$name" --gpu-memory-utilization "$mem"
    --max-model-len 2048 --enforce-eager "$@")
  printf '[%s]' "$(printf '"%s",' "${args[@]}" | sed 's/,$//')"
}

# deploy <name> <extra spec YAML lines...>: a deployment of the model server with the gate on.
# TENANCY sets its tenancyClass, SPEC_EXTRA adds one more spec line (both optional).
deploy() {
  local name="$1"; shift
  {
    cat <<EOF
apiVersion: amphora.amphora.sh/v1beta1
kind: ModelDeployment
metadata: {name: $name, namespace: $NS}
spec:
  image: $(model_image)
  tenancyClass: ${TENANCY:-SingleTenant}
  allowedRegions: [${ALLOWED:-$REGION}]
  evalGate: {enabled: true, canaryConfigMapRef: canaries, canaryTimeoutMillis: 60000${GATE_EXTRA:-}}
EOF
    for line in "$@" ${SPEC_EXTRA:+"$SPEC_EXTRA"}; do echo "  $line"; done
  } | kubectl apply -f - >/dev/null
}

# A deployment configured entirely through its spec: a stock image, the weights
# from the model store, args, env and a memory-backed /dev/shm. GPUS_EACH: how many GPUs (default 1).
deploy_server() { # deploy_server <name> [gpu memory share] [extra args...]
  local name="$1"; shift
  deploy "$name" "args: $(server_args "$name" "$@")" \
    "env: [{name: HF_HUB_OFFLINE, value: \"1\"}]" \
    "volumes: [{name: weights, mountPath: /weights, persistentVolumeClaim: model-store, readOnly: true}, {name: shm, mountPath: /dev/shm, emptyDir: {medium: Memory, sizeLimit: 2Gi}}]" \
    "$(gpu_resources "${GPUS_EACH:-1}")"
}

undeploy() { kubectl delete modeldeployment "$@" -n "$NS" --ignore-not-found --wait=true >/dev/null 2>&1 || true; }

serve_within() { # serve_within <name> <timing label>: waits for Serving and records how long it took
  local start=$SECONDS
  wait_for "$START_TIMEOUT" phase_is "$1" Serving || return 1
  timing "$2" $((SECONDS - start))
}

canaries() {
  local wanted="${1:-4}" name="${2:-canaries}" extra=""
  # The stub model answers only "2+2="; a real model also gets a factual question.
  if gpu_mode; then extra=', {"prompt": "The capital of France is", "max_tokens": 4, "match": "contains", "expected": "Paris"}'; fi
  kubectl create configmap "$name" -n "$NS" --dry-run=client -o yaml \
    --from-literal=canaries.json="[{\"prompt\": \"2+2=\", \"max_tokens\": 1, \"match\": \"number\", \"expected\": \"$wanted\"}$extra]" |
    kubectl apply -f - >/dev/null
}

# --- checks ------------------------------------------------------------------

c01_gpu() {
  gpu_mode || { result c01_gpu SKIP "no GPU in kind mode"; return; }
  local shares; shares="$(gpu_allocatable)"
  if kubectl get runtimeclass nvidia >/dev/null 2>&1 && [ "${shares:-0}" -ge 2 ]; then
    result c01_gpu PASS "RuntimeClass nvidia, $shares $(gpu_resource) on $(gpu_count) GPU(s)"
  else
    result c01_gpu FAIL "RuntimeClass or $(gpu_resource) missing (${shares:-none})"
  fi
}

c02_cold_create() {
  undeploy llm
  deploy_server llm
  if ! serve_within llm cold_create_to_serving; then
    result c02_cold_create FAIL "not Serving within ${START_TIMEOUT}s (phase $(md_field llm .status.phase))"; return
  fi
  local pod code
  pod="$(md_field llm .status.activePod)"
  forwards || log "the proxy port-forwards are not answering"
  code="$(ask llm '2+2=')"
  if [ "$code" != 200 ]; then result c02_cold_create FAIL "request through the proxy: HTTP $code"; return; fi
  if gpu_mode && ! kubectl exec -n "$NS" "$pod" -c model -- nvidia-smi -L >"$OUT/c02-nvidia-smi.txt" 2>&1; then
    result c02_cold_create FAIL "nvidia-smi in the model container failed"; return
  fi
  result c02_cold_create PASS "$pod serving; quality $(md_field llm '.status.conditions[?(@.type=="QualityVerified")].reason')"
}

c03_hijack() {
  undeploy llm hijack
  # undeploy does not wait for the pods. Until the old one has gone, its node takes no other
  # model, so with two nodes the model would go to the other node instead of to the pool pod.
  kubectl wait --for=delete pod -l 'amphora.amphora.sh/hijacked-by in (llm, hijack)' -n "$NS" --timeout=300s >/dev/null ||
    { result c03_hijack FAIL "the previous model's pod did not stop"; return; }
  kubectl apply -f - >/dev/null <<EOF
apiVersion: amphora.amphora.sh/v1beta1
kind: PausePool
metadata: {name: gpu-pool, namespace: $NS}
spec:
  nodeName: $(node_name)
  tenancyClass: SingleTenant
  gpuSlice: full
  targetSize: 1
  $(gpu_resources)
EOF
  wait_for 300 sh -c "kubectl get pausepool gpu-pool -n $NS -o jsonpath='{.status.currentSize}' | grep -qx 1" ||
    { result c03_hijack FAIL "the pool never had an idle pod"; return; }
  local idle; idle="$(kubectl get pausepool gpu-pool -n "$NS" -o jsonpath='{.status.pausePodNames[0]}')"
  # No args, env or volumes: a running pool pod cannot gain them. In gpu mode
  # the server runs with its image's defaults and serves the model it loads
  # when started without arguments (Qwen/Qwen3-0.6B for vLLM v0.34.0).
  local served="${AMPHORA_HIJACK_SERVED_NAME:-}"
  if gpu_mode; then served="${served:-Qwen/Qwen3-0.6B}"; fi
  GATE_EXTRA="${served:+, servedModelName: \"$served\"}" deploy hijack "$(gpu_resources)"
  if ! serve_within hijack hijack_to_serving; then
    result c03_hijack FAIL "not Serving within ${START_TIMEOUT}s (phase $(md_field hijack .status.phase))"
  elif [ "$(md_field hijack .status.activePod)" != "$idle" ]; then
    result c03_hijack FAIL "served from $(md_field hijack .status.activePod), not the pool pod $idle"
  elif gpu_mode && ! kubectl exec -n "$NS" "$idle" -c pause -- nvidia-smi -L >"$OUT/c03-nvidia-smi.txt" 2>&1; then
    result c03_hijack FAIL "no GPU visible after the image swap"
  else
    result c03_hijack PASS "pool pod $idle took the model"
  fi
  undeploy hijack
  kubectl delete pausepool gpu-pool -n "$NS" --ignore-not-found >/dev/null
}

c04_release() {
  ensure_llm || true
  local old; old="$(md_field llm .status.activePod)"
  # A version that answers wrongly: the gate refuses it and the old one keeps serving.
  canaries 5 canaries-wrong
  kubectl patch modeldeployment llm -n "$NS" --type merge -p '{"spec": {"evalGate": {"canaryConfigMapRef": "canaries-wrong"}}}' >/dev/null
  if ! wait_for "$START_TIMEOUT" sh -c "kubectl get modeldeployment llm -n $NS -o jsonpath='{.status.conditions[?(@.type==\"Released\")].reason}' | grep -Eq 'ReleaseFailed|ReleasePaused'"; then
    result c04_release FAIL "the wrong version was not refused"; return
  fi
  forwards || log "the proxy port-forwards are not answering"
  if [ "$(md_field llm .status.activePod)" != "$old" ] || [ "$(ask llm '2+2=')" != 200 ]; then
    result c04_release FAIL "the old version stopped serving during a failed release"; return
  fi
  # A good new version (new server arguments) replaces it.
  local start=$SECONDS
  kubectl patch modeldeployment llm -n "$NS" --type merge -p \
    "{\"spec\": {\"evalGate\": {\"canaryConfigMapRef\": \"canaries\"}, \"args\": $(server_args llm 0.35 --max-num-seqs 64)}}" >/dev/null
  if wait_for "$START_TIMEOUT" serving_pod_is_not llm "$old"; then
    timing release_to_switch $((SECONDS - start))
    result c04_release PASS "wrong version refused while $old served; new version $(md_field llm .status.activePod) took over"
  else
    result c04_release FAIL "the good version did not take over (phase $(md_field llm .status.phase))"
  fi
}

c05_rollout() {
  ensure_llm || true
  local old; old="$(md_field llm .status.activePod)"
  kubectl patch modeldeployment llm -n "$NS" --type merge -p \
    "{\"spec\": {\"rollout\": {\"steps\": [10, 50], \"stepSeconds\": 30}, \"args\": $(server_args llm 0.35 --max-num-seqs 32)}}" >/dev/null
  # Steady load for the whole rollout.
  ( while true; do ask llm '2+2=' >/dev/null; done ) &
  local load=$! saw_share=""
  local deadline=$((SECONDS + START_TIMEOUT + 180))
  while [ $SECONDS -lt $deadline ]; do
    [ -n "$(md_field llm .status.rollout.weight)" ] && saw_share="${saw_share} $(md_field llm .status.rollout.weight)"
    serving_pod_is_not llm "$old" && [ -z "$(md_field llm .status.rollout.weight)" ] && break
    sleep 5
  done
  kill "$load" 2>/dev/null || true
  forwards || log "the proxy port-forwards are not answering"
  local counts
  counts="$(curl -s "http://127.0.0.1:$METRICS_PORT/metrics" | grep '^amphora_proxy_upstream_responses_total' || true)"
  echo "$counts" >"$OUT/c05-proxy-counts.txt"
  if serving_pod_is_not llm "$old" && [ -n "$saw_share" ] && grep -q 'version="next"' <<<"$counts"; then
    result c05_rollout PASS "shares seen:$(tr ' ' '\n' <<<"$saw_share" | sort -un | tr '\n' ' ')then all traffic"
  else
    result c05_rollout FAIL "shares seen:${saw_share:- none}; phase $(md_field llm .status.phase)"
  fi
  kubectl patch modeldeployment llm -n "$NS" --type json -p '[{"op": "remove", "path": "/spec/rollout"}]' >/dev/null || true
}

c06_identity_and_streaming() {
  ensure_llm || { result c06_identity_and_streaming FAIL "llm is not Serving"; return; }
  local pod no_cert other stream
  pod="$(md_field llm .status.activePod)"
  forwards || log "the proxy port-forwards are not answering"
  no_cert="$(curl -sS -o /dev/null -w '%{http_code}' --cacert "$PKI/ca.crt" -H "X-Amphora-Model: $NS/llm" \
    -d '{}' "https://localhost:$PROXY_PORT/v1/completions" || echo 000)"
  other="$(curl -sS -o /dev/null -w '%{http_code}' --cacert "$PKI/ca.crt" --cert "$PKI/team-a.crt" \
    --key "$PKI/team-a.key" -H "X-Amphora-Model: team-b/llm" -d '{}' "https://localhost:$PROXY_PORT/v1/completions" || echo 000)"
  local problems=""
  [ "$no_cert" = 401 ] || problems="$problems no certificate got $no_cert;"
  [ "$other" = 403 ] || problems="$problems another tenant's model got $other;"
  grep -qw amphora-tls <<<"$(kubectl get pod "$pod" -n "$NS" -o jsonpath='{.spec.containers[*].name}')" ||
    problems="$problems no TLS sidecar on $pod;"
  if gpu_mode; then
    curl -sS -N --max-time 60 --cacert "$PKI/ca.crt" --cert "$PKI/team-a.crt" --key "$PKI/team-a.key" \
      -H "X-Amphora-Model: $NS/llm" -H 'Content-Type: application/json' \
      -d '{"model": "llm", "prompt": "Count from one to ten:", "max_tokens": 32, "temperature": 0, "stream": true}' \
      "https://localhost:$PROXY_PORT/v1/completions" >"$OUT/c06-stream.txt" || true
    stream="$(grep -c '^data:' "$OUT/c06-stream.txt" || true)"
    { [ "${stream:-0}" -ge 3 ] && grep -q '\[DONE\]' "$OUT/c06-stream.txt"; } ||
      problems="$problems streamed answer had ${stream:-0} chunks;"
  fi
  if [ -z "$problems" ]; then
    result c06_identity_and_streaming PASS "401 without certificate, 403 for another tenant, sidecar on, streaming ok"
  else
    result c06_identity_and_streaming FAIL "$problems"
  fi
}

model_files_spec() { # model_files_spec <dir name> [signature name]
  echo "modelFiles: {persistentVolumeClaim: model-store, path: models/$1, signaturePath: models/${2:-$1}.sig, mountPath: /models}"
}

# verified_by <name> <signer>: the files of <name> passed verification, signed by <signer>
verified_by() {
  local c='.status.conditions[?(@.type=="ModelFilesVerified")]'
  [ "$(md_field "$1" "$c.status")" = True ] && [[ "$(md_field "$1" "$c.message")" == *"signed by $2"* ]]
}
files_message() { md_field "$1" '.status.conditions[?(@.type=="ModelFilesVerified")].message'; }

# SingleTenant gives a model group the whole node, so checks that start other
# models first remove llm; the checks after them start it again.
ensure_llm() {
  phase_is llm Serving && return
  deploy_server llm
  serve_within llm cold_create_to_serving
}

# Model files signed with a key and with a certificate under the test CA are
# verified and served; NVIDIA's signature over a public NGC model verifies
# against NVIDIA's root (vLLM cannot serve that ONNX model, so it is not
# served); a copy of either with one changed byte is rejected.
c07_model_files() {
  undeploy llm signed certsigned tampered ngc ngc-tampered
  local server='["--model", "/models", "--served-model-name", "NAME", "--gpu-memory-utilization", "0.35", "--max-model-len", "2048", "--enforce-eager"]'
  local env='env: [{name: HF_HUB_OFFLINE, value: "1"}]'
  deploy signed "$(model_files_spec qwen)" "args: ${server/NAME/signed}" "$env" "$(gpu_resources)"
  if ! serve_within signed model_files_to_serving; then
    result c07_model_files FAIL "key-signed files: not Serving (phase $(md_field signed .status.phase))"; return
  fi
  undeploy signed

  deploy certsigned "$(model_files_spec qwen qwen-cert)" "args: ${server/NAME/certsigned}" "$env" "$(gpu_resources)"
  if ! serve_within certsigned certificate_model_files_to_serving ||
    ! verified_by certsigned "certificate CN=$MODEL_SIGNER_CN"; then
    result c07_model_files FAIL "certificate-signed files: phase $(md_field certsigned .status.phase), $(files_message certsigned)"
    undeploy certsigned; return
  fi
  undeploy certsigned

  deploy tampered "$(model_files_spec tampered)" "args: ${server/NAME/tampered}" "$(gpu_resources)"
  if ! wait_for 300 phase_is tampered Rejected; then
    result c07_model_files FAIL "tampered files not rejected (phase $(md_field tampered .status.phase))"
    undeploy tampered; return
  fi
  local refused; refused="$(md_field tampered '.status.conditions[?(@.type=="ModelFilesVerified")].reason')"
  undeploy tampered

  deploy ngc "$(model_files_spec ngc)" "args: ${server/NAME/ngc}" "$env" "$(gpu_resources)"
  if ! wait_for 300 verified_by ngc "certificate CN=$NGC_SIGNER_CN,O=NVIDIA"; then
    result c07_model_files FAIL "NGC model not verified: $(files_message ngc)"; undeploy ngc; return
  fi
  local ngc_message; ngc_message="$(files_message ngc)"
  log "NGC model: $ngc_message"
  undeploy ngc

  deploy ngc-tampered "$(model_files_spec ngc-tampered)" "args: ${server/NAME/ngc-tampered}" "$(gpu_resources)"
  if wait_for 300 phase_is ngc-tampered Rejected; then
    result c07_model_files PASS "key- and certificate-signed files served; NVIDIA's NGC signature verified; one changed byte rejected in both ($refused)"
  else
    result c07_model_files FAIL "tampered NGC files not rejected (phase $(md_field ngc-tampered .status.phase))"
  fi
  undeploy ngc-tampered
}

c08_residency() {
  if fixed_region; then c08_fixed_region; return; fi
  ensure_llm || { result c08_residency FAIL "llm is not Serving"; return; }
  local node; node="$(gpu_nodes)" # every GPU node leaves the region; word-split below
  # shellcheck disable=SC2086
  kubectl label node $node --overwrite topology.kubernetes.io/region=elsewhere >/dev/null
  if wait_for 120 sh -c "! kubectl get modeldeployment llm -n $NS -o jsonpath='{.status.phase}' | grep -qx Serving"; then
    local after; after="$(md_field llm .status.phase)"
    # shellcheck disable=SC2086
    kubectl label node $node --overwrite "topology.kubernetes.io/region=$REGION" >/dev/null
    if serve_within llm residency_back_to_serving; then
      result c08_residency PASS "moved out of region: stopped ($after); back in region: Serving again"
    else
      result c08_residency FAIL "did not come back after the region was restored"
    fi
  else
    # shellcheck disable=SC2086
    kubectl label node $node --overwrite "topology.kubernetes.io/region=$REGION" >/dev/null
    result c08_residency FAIL "still Serving on a node outside its regions"
  fi
}

# Where the region label cannot be changed: a model allowed only in another region gets no pod and
# its status says why; once this region is allowed too, it serves.
c08_fixed_region() {
  undeploy --all
  ALLOWED="$REGION_B" deploy_server abroad 0.3
  if ! wait_for 60 waiting_because abroad "outside the allowed regions"; then
    result c08_residency FAIL "allowed only in $REGION_B, it is $(md_field abroad .status.phase): $(ready_message abroad)"
  elif sleep 60; ! waiting_because abroad "outside the allowed regions" ||
    [ -n "$(kubectl get pods -n "$NS" -l amphora.amphora.sh/hijacked-by=abroad -o name)" ]; then
    result c08_residency FAIL "allowed only in $REGION_B, it did not stay without a pod ($(md_field abroad .status.phase))"
  else
    ALLOWED="$REGION_B, $REGION" deploy_server abroad 0.3
    if serve_within abroad region_allowed_to_serving && answers abroad; then
      result c08_residency PASS "allowed only in another region: no pod; this region allowed too: Serving. Not tested: a node leaving its region (the cloud fixes the label)"
    else
      result c08_residency FAIL "not Serving once its region was allowed ($(ready_message abroad))"
    fi
  fi
  undeploy abroad
}

c09_failures() {
  gpu_mode || { result c09_failures SKIP "GPU resources and memory are not modelled in kind mode"; return; }
  undeploy llm toobig nofit
  local problems=""
  # More GPU shares than the node has: placed, but the kubelet cannot admit it.
  deploy toobig "$(gpu_resources 64)"
  sleep 60
  phase_is toobig Serving && problems="$problems a deployment asking for 64 GPUs is Serving;"
  local toobig_state; toobig_state="$(md_field toobig .status.phase)"
  undeploy toobig
  # A server that cannot fit its cache in the GPU memory it was given fails to start.
  deploy_server nofit 0.02
  sleep 240
  phase_is nofit Serving && problems="$problems a server without enough GPU memory is Serving;"
  kubectl logs -n "$NS" -l amphora.amphora.sh/hijacked-by=nofit -c model --tail=40 --previous \
    >"$OUT/c09-nofit.log" 2>&1 || true
  local nofit_state; nofit_state="$(md_field nofit .status.phase), $(md_field nofit .status.evalFailures) gate failures"
  undeploy nofit
  if [ -z "$problems" ]; then
    result c09_failures PASS "64 GPUs: $toobig_state; too little memory: $nofit_state"
  else
    result c09_failures FAIL "$problems"
  fi
}

c10_audit() {
  sleep 15   # let the last entries be written
  local pass; pass="$(cat "$STATE/minio.pass")"
  kubectl port-forward -n amphora-audit svc/minio 19000:9000 >/dev/null 2>&1 &
  FORWARDS="$FORWARDS $!"
  wait_for 30 curl -fsS http://127.0.0.1:19000/minio/health/ready || { result c10_audit FAIL "MinIO unreachable"; return; }
  local s3=(-s3-endpoint 127.0.0.1:19000 -s3-bucket amphora-audit -s3-region us-east-1 -s3-insecure
    -public-key "$STATE/audit.pub")
  if AWS_ACCESS_KEY_ID=amphora AWS_SECRET_ACCESS_KEY="$pass" "$STATE/amphora-audit" verify "${s3[@]}" \
    >"$OUT/audit-verify.txt" 2>&1 &&
    AWS_ACCESS_KEY_ID=amphora AWS_SECRET_ACCESS_KEY="$pass" "$STATE/amphora-audit" report "${s3[@]}" \
      -namespace "$NS" -o "$OUT/audit-report.md" >>"$OUT/audit-verify.txt" 2>&1; then
    result c10_audit PASS "record verified; report in audit-report.md"
  else
    result c10_audit FAIL "see audit-verify.txt"
  fi
}

# --- MIG (AMPHORA_GPU_MIG=true) ----------------------------------------------

# mig_uuids <namespace> <pod>: the MIG devices the model container can see, one per line
mig_uuids() { kubectl exec -n "$1" "$2" -c model -- nvidia-smi -L 2>/dev/null | grep -o 'MIG-[0-9a-f-]*' || true; }

regulated() { # regulated <namespace> <name>: a RegulatedMultiTenant deployment on one MIG slice
  NS="$1" TENANCY=RegulatedMultiTenant SPEC_EXTRA="gpuFraction: $MIG_PROFILE" deploy_server "$2"
}

c11_mig_slices() {
  mig_mode || { result c11_mig_slices SKIP "not a MIG run (AMPHORA_GPU_MIG)"; return; }
  gpu_mode || { result c11_mig_slices SKIP "no GPU in kind mode"; return; }
  local mode slices=""
  mode="$(host_nvidia_smi --query-gpu=mig.mode.current --format=csv,noheader | head -1 | tr -d ' ')"
  host_nvidia_smi -L >"$OUT/c11-nvidia-smi.txt" 2>&1 || true
  local node ok=true
  for node in $(gpu_nodes); do
    slices+="$node: $(gpu_allocatable "$node") "
    mig_slices_ready "$node" || ok=false
  done
  if [ "$mode" = Enabled ] && $ok; then
    result c11_mig_slices PASS "MIG mode $mode; $(gpu_resource) offered: $slices"
  else
    result c11_mig_slices FAIL "MIG mode ${mode:-unknown}; $(gpu_resource) offered: $slices"
  fi
}

# Two tenants, each with a RegulatedMultiTenant model on its own slice.
c12_mig_tenants() {
  mig_mode || { result c12_mig_tenants SKIP "not a MIG run (AMPHORA_GPU_MIG)"; return; }
  # A SingleTenant model owns the whole node; the regulated ones need it free.
  kubectl delete modeldeployment,pausepool --all -n "$NS" --wait=true >/dev/null 2>&1 || true
  NS="$NS_B" canaries
  regulated "$NS" reg-a
  regulated "$NS_B" reg-b
  if ! serve_within reg-a regulated_to_serving || ! NS="$NS_B" serve_within reg-b regulated_to_serving; then
    result c12_mig_tenants FAIL "not both Serving within ${START_TIMEOUT}s ($NS: $(md_field reg-a .status.phase), \
$NS_B: $(NS="$NS_B" md_field reg-b .status.phase))"; return
  fi
  if ! gpu_mode; then result c12_mig_tenants PASS "both Serving (slices not checked in kind mode)"; return; fi
  local a b
  a="$(mig_uuids "$NS" "$(md_field reg-a .status.activePod)")"
  b="$(mig_uuids "$NS_B" "$(NS="$NS_B" md_field reg-b .status.activePod)")"
  printf '%s:\n%s\n%s:\n%s\n' "$NS" "$a" "$NS_B" "$b" >"$OUT/c12-mig-devices.txt"
  if [ "$(wc -l <<<"$a")" = 1 ] && [ "$(wc -l <<<"$b")" = 1 ] && [ -n "$a" ] && [ -n "$b" ] && [ "$a" != "$b" ]; then
    result c12_mig_tenants PASS "$NS and $NS_B each see only their own slice ($a, $b)"
  else
    result c12_mig_tenants FAIL "each pod must see exactly one MIG device, not the same one (see c12-mig-devices.txt)"
  fi
}

c13_mig_tenancy_rules() {
  mig_mode || { result c13_mig_tenancy_rules SKIP "not a MIG run (AMPHORA_GPU_MIG)"; return; }
  phase_is reg-a Serving || { result c13_mig_tenancy_rules FAIL "reg-a is not Serving (c12)"; return; }
  local problems=""
  # A TrustedMultiTenant model never shares a node with RegulatedMultiTenant ones.
  TENANCY=TrustedMultiTenant SPEC_EXTRA="gpuFraction: $MIG_PROFILE" deploy_server trusted
  sleep 90
  # With a second node it may serve there, if no regulated model does.
  local trusted_state trusted_node; trusted_state="$(md_field trusted .status.phase)"
  trusted_node="$(node_of trusted)"
  if [ -n "$trusted_node" ]; then
    trusted_state+=" on $trusted_node"
    if [ "$trusted_node" = "$(node_of reg-a)" ] || [ "$trusted_node" = "$(NS="$NS_B" node_of reg-b)" ]; then
      problems="$problems a TrustedMultiTenant model was placed beside regulated ones;"
    fi
  fi
  undeploy trusted
  # A RegulatedMultiTenant model without a MIG slice is refused at admission.
  local out
  if out="$(TENANCY=RegulatedMultiTenant deploy_server noslice 2>&1)"; then
    problems="$problems a RegulatedMultiTenant model without gpuFraction was admitted;"
    undeploy noslice
  fi
  echo "$out" >"$OUT/c13-admission.txt"
  phase_is reg-a Serving || problems="$problems reg-a stopped serving;"
  if [ -z "$problems" ]; then
    result c13_mig_tenancy_rules PASS "trusted beside regulated: $trusted_state; regulated without a slice: refused"
  else
    result c13_mig_tenancy_rules FAIL "$problems"
  fi
}

# A new version of a regulated model, released through a gradual rollout.
c14_mig_release() {
  mig_mode || { result c14_mig_release SKIP "not a MIG run (AMPHORA_GPU_MIG)"; return; }
  phase_is reg-a Serving || { result c14_mig_release FAIL "reg-a is not Serving (c12)"; return; }
  local old start=$SECONDS
  old="$(md_field reg-a .status.activePod)"
  kubectl patch modeldeployment reg-a -n "$NS" --type merge -p \
    "{\"spec\": {\"rollout\": {\"steps\": [50], \"stepSeconds\": 30}, \"args\": $(server_args reg-a 0.35 --max-num-seqs 32)}}" >/dev/null
  if ! wait_for $((START_TIMEOUT + 180)) serving_pod_is_not reg-a "$old"; then
    result c14_mig_release FAIL "the new version did not take over (phase $(md_field reg-a .status.phase))"; return
  fi
  timing regulated_release_to_switch $((SECONDS - start))
  local pod code; pod="$(md_field reg-a .status.activePod)"
  forwards || log "the proxy port-forwards are not answering"
  code="$(ask reg-a '2+2=')"
  if [ "$code" != 200 ]; then result c14_mig_release FAIL "request through the proxy: HTTP $code"; return; fi
  if gpu_mode && [ "$(mig_uuids "$NS" "$pod" | wc -l)" != 1 ]; then
    result c14_mig_release FAIL "the new version does not see exactly one MIG device"; return
  fi
  local where=""; if gpu_mode; then where=" on its own slice"; fi
  result c14_mig_release PASS "rolled out to $pod$where; old version $old removed"
  undeploy reg-a
  NS="$NS_B" undeploy reg-b
}

# --- an existing model server behind the pod gate ----------------------------

# gated_pod <name> <model dir> <indent>: the pod template of a vLLM server that declares its model
# files and loads them with vLLM's streaming loader. MODEL_ARG overrides where it loads from; with
# POD set, it is a pod of that name.
gated_pod() {
  local name="$1" dir="$2" pad="$3"
  local args; args="$(server_args "$name" 0.35 --load-format runai_streamer)"
  args="${args/\/weights\/models\/qwen/${MODEL_ARG:-/models}}"
  local meta="labels: {app: $name}"
  [ -z "${POD:-}" ] || meta="name: $POD"$'\n'"  namespace: $NS"$'\n'"  $meta"
  sed "s/^/$pad/" <<EOF
metadata:
  $meta
  annotations:
    amphora.amphora.sh/model-volume: weights
    amphora.amphora.sh/model-path: models/$dir
    amphora.amphora.sh/model-signature: models/$dir.sig
spec:
  runtimeClassName: nvidia
  containers:
  - name: model
    image: $(model_image)
    args: $args
    env: [{name: HF_HUB_OFFLINE, value: "1"}]
    ports: [{containerPort: 8000}]
    readinessProbe: {httpGet: {path: /health, port: 8000}, periodSeconds: 5}
    $(gpu_resources)
    volumeMounts:
    - {name: weights, mountPath: /models, subPath: models/$dir, readOnly: true}
    - {name: shm, mountPath: /dev/shm}
  volumes:
  - {name: weights, persistentVolumeClaim: {claimName: model-store, readOnly: true}}
  - {name: shm, emptyDir: {medium: Memory, sizeLimit: 2Gi}}
EOF
}

# gated_server <name> <model dir>: a plain Deployment of that server, not a ModelDeployment.
gated_server() {
  { cat <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: $1, namespace: $NS}
spec:
  replicas: 1
  selector: {matchLabels: {app: $1}}
  template:
EOF
    gated_pod "$1" "$2" "    "; } | kubectl apply -f - >/dev/null
}

gated_pod_field() { # gated_pod_field <name> <jsonpath>
  kubectl get pod -n "$NS" -l "app=$1" -o jsonpath="{.items[0]$2}" 2>/dev/null || true
}

verify_exit() { # verify_exit <name>: the verification step's exit code, from its current or last run
  local f='.status.initContainerStatuses[?(@.name=="amphora-modelverify")]'
  echo "$(gated_pod_field "$1" "$f.state.terminated.exitCode")$(gated_pod_field "$1" "$f.lastState.terminated.exitCode")"
}

ungate() {
  kubectl delete deployment gated gated-tampered -n "$NS" --ignore-not-found --wait=true >/dev/null 2>&1 || true
  kubectl label namespace "$NS" amphora.amphora.sh/gate- >/dev/null 2>&1 || true
  kubectl annotate namespace "$NS" amphora.amphora.sh/allowed-regions- >/dev/null 2>&1 || true
}

# A model server Amphora does not run, in a namespace labelled for the pod gate.
c15_pod_gate() {
  undeploy llm
  ungate
  kubectl label namespace "$NS" --overwrite amphora.amphora.sh/gate=enforce >/dev/null
  kubectl annotate namespace "$NS" --overwrite "amphora.amphora.sh/allowed-regions=$REGION" >/dev/null
  local start=$SECONDS
  gated_server gated qwen
  if ! kubectl wait -n "$NS" --for=condition=Available deployment/gated --timeout="${START_TIMEOUT}s" >/dev/null; then
    kubectl logs -n "$NS" -l app=gated -c model --tail=80 >"$OUT/c15-gated.log" 2>&1 || true
    result c15_pod_gate FAIL "the gated server did not become ready (see c15-gated.log)"; ungate; return
  fi
  timing gated_server_to_ready $((SECONDS - start))
  local problems="" inits affinity code=000
  inits="$(gated_pod_field gated '.spec.initContainers[*].name')"
  [[ " $inits " == *" amphora-modelverify "* ]] || problems="$problems no verification step ($inits);"
  [ "$(verify_exit gated)" = 0 ] || problems="$problems verification step exit '$(verify_exit gated)';"
  affinity="$(gated_pod_field gated '.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution')"
  [[ "$affinity" == *topology.kubernetes.io/region*"$REGION"* ]] || problems="$problems no region affinity;"
  kubectl port-forward -n "$NS" deployment/gated 18000:8000 >/dev/null 2>&1 &
  FORWARDS="$FORWARDS $!"
  if wait_for 30 bash -c "exec 3<>/dev/tcp/127.0.0.1/18000"; then
    code="$(curl -sS -o "$OUT/c15-response" -w '%{http_code}' --max-time 120 -H 'Content-Type: application/json' \
      -d '{"model": "gated", "prompt": "2+2=", "max_tokens": 4, "temperature": 0}' \
      http://127.0.0.1:18000/v1/completions || echo 000)"
  fi
  [ "$code" = 200 ] || problems="$problems request to the gated server: HTTP $code;"

  # One changed byte: the verification step refuses and the server never starts.
  gated_server gated-tampered tampered
  local tampered_exit=""
  for _ in $(seq 60); do
    tampered_exit="$(verify_exit gated-tampered)"
    [ -z "$tampered_exit" ] || break
    sleep 5
  done
  [[ "$tampered_exit" == 1* ]] || problems="$problems tampered files: verification exit '$tampered_exit';"
  [ -z "$(gated_pod_field gated-tampered '.status.containerStatuses[0].state.running')" ] ||
    problems="$problems the server with tampered files is running;"

  # An object storage address would load weights past the verified files: refused at admission.
  local refusal
  # The gate admits pods, not Deployments, so this is a pod.
  refusal="$({ printf 'apiVersion: v1\nkind: Pod\n'; MODEL_ARG=s3://bucket/qwen POD=gated-remote gated_pod gated-remote qwen ""; } |
    kubectl create --dry-run=server -f - 2>&1 || true)"
  [[ "$refusal" == *"object storage (s3://)"* ]] || problems="$problems s3:// model address not refused ($refusal);"
  ungate
  if [ -z "$problems" ]; then
    result c15_pod_gate PASS "gated server (streaming loader) verified, region-pinned, answering; tampered files: never started; s3:// refused; image signing is off in this suite"
  else
    result c15_pod_gate FAIL "$problems"
  fi
}

# --- two GPU nodes (AMPHORA_GPU_NODES=2) ---------------------------------------

SPREAD=(spread-1 spread-2)

node_of() { # node_of <deployment>: the node its serving pod runs on
  kubectl get pod "$(md_field "$1" .status.activePod)" -n "$NS" -o jsonpath='{.spec.nodeName}' 2>/dev/null || true
}
serving_on() { phase_is "$1" Serving && [ "$(node_of "$1")" = "$2" ]; }

# answers <model>: asks it through the proxy until it answers 200, for up to a
# minute, re-opening the port-forwards in between (a replacement proxy pod may
# not be ready yet). LAST_CODE keeps the last status.
answers() {
  local deadline=$((SECONDS + 60))
  while :; do
    LAST_CODE="$(ask "$1" "2+2=")"
    [ "$LAST_CODE" != 200 ] || return 0
    [ "$SECONDS" -lt "$deadline" ] || return 1
    sleep 3
    forwards || true
  done
}

# Two SingleTenant models, each of which gets a GPU of its own: the scheduler
# uses both nodes, and each model answers through the proxy.
c16_nodes_spread() {
  [ "$NODES" = 2 ] || { result c16_nodes_spread SKIP "for two GPU nodes (AMPHORA_GPU_NODES=2)"; return; }
  undeploy --all
  local m nodes="" placed=""
  for m in "${SPREAD[@]}"; do deploy_server "$m" 0.3; done
  for m in "${SPREAD[@]}"; do
    serve_within "$m" "spread_${m#spread-}_to_serving" || { result c16_nodes_spread FAIL "$m is not Serving"; return; }
    [ "$(ask "$m" "2+2=")" = 200 ] || { result c16_nodes_spread FAIL "$m does not answer through the proxy"; return; }
    nodes+="$(node_of "$m")"$'\n'; placed+="$m on $(node_of "$m"), "
  done
  if [ "$(sort -u <<<"$nodes" | grep -c .)" = 2 ]; then
    result c16_nodes_spread PASS "${placed%, }; all answer through the proxy"
  else
    result c16_nodes_spread FAIL "not spread over both nodes: ${placed%, }"
  fi
}

# The second node is lost (its kubelet stopped, its Node deleted): a model that
# ran there is placed again on the first node and answers. The node then joins
# again for the next checks.
c17_node_loss() {
  [ "$NODES" = 2 ] || { result c17_node_loss SKIP "for two GPU nodes (AMPHORA_GPU_NODES=2)"; return; }
  local first second m victim="" room=""
  first="$(node_name)"; second="$(second_node)"
  for m in "${SPREAD[@]}"; do
    if serving_on "$m" "$second"; then victim="${victim:-$m}"; elif serving_on "$m" "$first"; then room="$m"; fi
  done
  [ -n "$victim" ] || { result c17_node_loss FAIL "no model Serving on $second (run c16_nodes_spread first)"; return; }
  # Make room for it on the first node.
  if [ -n "$room" ]; then undeploy "$room"; fi
  log "stopping $second, where $victim runs"
  if gpu_mode; then agent_ssh sudo systemctl stop k3s-agent; else docker stop "$second" >/dev/null; fi
  kubectl delete node "$second" --wait=true >/dev/null
  local start=$SECONDS outcome
  if wait_for "$START_TIMEOUT" serving_on "$victim" "$first"; then
    timing node_lost_to_serving_elsewhere $((SECONDS - start))
    # The proxy pod a port-forward went to may have been on the lost node.
    forwards || log "the proxy port-forwards are not answering"
    if answers "$victim"; then
      outcome="PASS:$victim moved from $second to $first after the node was lost, and answers"
    else
      outcome="FAIL:$victim moved to $first but does not answer through the proxy (HTTP $LAST_CODE: $(head -c 200 "$OUT/last-response" 2>/dev/null))"
    fi
  else
    outcome="FAIL:$victim is not Serving on $first after $second was lost ($(md_field "$victim" .status.phase))"
  fi
  log "bringing $second back"
  if gpu_mode; then agent_ssh sudo systemctl start k3s-agent; else docker start "$second" >/dev/null; fi
  if node_rejoins "$second"; then
    result c17_node_loss "${outcome%%:*}" "${outcome#*:}"
  else
    result c17_node_loss FAIL "${outcome#*:}; and $second did not come back"
  fi
  undeploy "${SPREAD[@]}"
}

# node_rejoins <node>: waits for it to be Ready again and gives it back the
# labels deleting it removed (and, on a GPU, waits for its GPU shares).
node_rejoins() {
  local node="$1" first; first="$(node_name)"
  wait_for 300 kubectl get node "$node" || return 1
  kubectl wait --for=condition=Ready "node/$node" --timeout=300s >/dev/null || return 1
  kubectl label node "$node" --overwrite "$ROLE_LABEL=second" \
    "amphora.amphora.sh/gpu-vram-mb=$(kubectl get node "$first" -o jsonpath='{.metadata.labels.amphora\.amphora\.sh/gpu-vram-mb}')" \
    "topology.kubernetes.io/region=$REGION" >/dev/null
  if mig_mode; then
    mig_node "$node" || return 1
  elif gpu_mode; then
    wait_for 600 gpu_shares_offered "$node" || return 1
  else
    kind_gpus "$node" || return 1
  fi
  # A node that registers again gets a new pod network range, which the other
  # nodes route only after a while; until then the eval gate cannot reach a
  # model pod there and (correctly) refuses it.
  wait_for 300 node_network_ready "$node"
}

# node_network_ready <node>: a pod on the node reaches the proxy's Service.
node_network_ready() {
  local phase="" tries=30
  kubectl delete pod amphora-netcheck -n default --ignore-not-found --now >/dev/null 2>&1
  kubectl run amphora-netcheck -n default --restart=Never --image=curlimages/curl:8.10.1 \
    --overrides="{\"apiVersion\": \"v1\", \"spec\": {\"nodeName\": \"$1\"}}" --command -- \
    curl -skf -m 5 -o /dev/null https://amphora-proxy.amphora-system.svc:8080/healthz >/dev/null 2>&1 || return 1
  while [ "$tries" -gt 0 ]; do
    tries=$((tries - 1))
    phase="$(kubectl get pod amphora-netcheck -n default -o jsonpath='{.status.phase}' 2>/dev/null || true)"
    case "$phase" in Succeeded | Failed) break ;; esac
    sleep 2
  done
  kubectl delete pod amphora-netcheck -n default --ignore-not-found --now >/dev/null 2>&1
  [ "$phase" = Succeeded ]
}

# A model allowed only in a second region runs on the node in that region and,
# when the regions of the two nodes are swapped, moves to the other node.
c18_nodes_residency() {
  [ "$NODES" = 2 ] || { result c18_nodes_residency SKIP "for two GPU nodes (AMPHORA_GPU_NODES=2)"; return; }
  undeploy --all
  local first second outcome
  first="$(node_name)"; second="$(second_node)"
  kubectl label node "$second" --overwrite "topology.kubernetes.io/region=$REGION_B" >/dev/null
  ALLOWED="$REGION_B" deploy_server roam 0.3
  if ! { serve_within roam residency_second_region_to_serving && serving_on roam "$second"; }; then
    outcome="FAIL:roam (allowed only in $REGION_B) is not Serving on $second, the node in $REGION_B (on '$(node_of roam)')"
  else
    kubectl label node "$first" --overwrite "topology.kubernetes.io/region=$REGION_B" >/dev/null
    kubectl label node "$second" --overwrite topology.kubernetes.io/region=elsewhere >/dev/null
    local start=$SECONDS
    if wait_for "$START_TIMEOUT" serving_on roam "$first" && [ "$(ask roam "2+2=")" = 200 ]; then
      timing residency_moved_to_other_node $((SECONDS - start))
      outcome="PASS:roam served on $second in $REGION_B; after the regions were swapped it serves on $first"
    else
      outcome="FAIL:roam did not move to $first when $second left $REGION_B ($(md_field roam .status.phase))"
    fi
  fi
  undeploy roam
  kubectl label node "$first" "$second" --overwrite "topology.kubernetes.io/region=$REGION" >/dev/null
  result c18_nodes_residency "${outcome%%:*}" "${outcome#*:}"
}

# --- three GPU nodes (AMPHORA_GPU_NODES=3) --------------------------------------

THREE=(three-1 three-2 three-3)

set_region() { fixed_region || kubectl label node "${@:2}" --overwrite "topology.kubernetes.io/region=$1" >/dev/null; } # set_region <region> <node...>

# Three SingleTenant models each get a node of their own. A fourth waits, with the reason
# in its status, and serves on the node of the one that is then deleted.
c26_three_nodes_spread() {
  three_nodes || { result c26_three_nodes_spread SKIP "for three GPU nodes (AMPHORA_GPU_NODES=3)"; return; }
  undeploy --all
  local m freed nodes="" placed=""
  for m in "${THREE[@]}"; do deploy_server "$m" 0.3; done
  for m in "${THREE[@]}"; do
    serve_within "$m" "${m}_to_serving" ||
      { result c26_three_nodes_spread FAIL "$m is not Serving ($(ready_message "$m"))"; return; }
    answers "$m" || { result c26_three_nodes_spread FAIL "$m does not answer through the proxy (HTTP $LAST_CODE)"; return; }
    nodes+="$(node_of "$m")"$'\n'; placed+="$m on $(node_of "$m"), "
  done
  [ "$(sort -u <<<"$nodes" | grep -c .)" = 3 ] ||
    { result c26_three_nodes_spread FAIL "not one on each node: ${placed%, }"; return; }
  deploy_server three-4 0.3
  if ! wait_for 120 waiting_because three-4 "sharing rules for SingleTenant"; then
    result c26_three_nodes_spread FAIL "with every node taken, a fourth is $(md_field three-4 .status.phase): $(ready_message three-4)"; return
  fi
  freed="$(node_of three-2)"
  undeploy three-2
  if wait_for "$START_TIMEOUT" serving_on three-4 "$freed" && answers three-4; then
    result c26_three_nodes_spread PASS "${placed%, }; a fourth waited, then served on $freed once it was free"
  else
    result c26_three_nodes_spread FAIL "the fourth does not serve on $freed ($(ready_message three-4))"
  fi
  undeploy --all
}

# region_pair: puts the second and third node in a region of their own, starts "resident",
# which may run only there, and sets HERE (its node) and THERE (the other of the two). Where
# regions are fixed, "neighbor" takes the first node instead, and THERE is the only free one.
region_pair() { # region_pair <check>
  local first second third placed=
  first="$(node_name)"; second="$(second_node)"; third="$(third_node)"
  undeploy --all
  if fixed_region; then
    # On the first node, which also holds the audit record's storage: without that, no model is promoted.
    kubectl cordon "$second" >/dev/null; kubectl cordon "$third" >/dev/null
    ALLOWED="$REGION" deploy_server neighbor 0.3
    serve_within neighbor neighbor_to_serving && serving_on neighbor "$first" && placed=yes
    kubectl uncordon "$second" >/dev/null; kubectl uncordon "$third" >/dev/null
    [ -n "$placed" ] || { result "$1" FAIL "neighbor is not Serving on $first ($(ready_message neighbor))"; return 1; }
    ALLOWED="$REGION" deploy_server resident 0.3
    serve_within resident resident_to_serving || { result "$1" FAIL "resident is not Serving ($(ready_message resident))"; return 1; }
    HERE="$(node_of resident)"
    case "$HERE" in
      "$second") THERE="$third" ;;
      "$third") THERE="$second" ;;
      *) result "$1" FAIL "resident shares $HERE with neighbor"; return 1 ;;
    esac
    WHERE="the only free node"
    return
  fi
  WHERE="the other node of its region"
  set_region "$REGION" "$first"; set_region "$REGION_B" "$second" "$third"
  deploy_server resident 0.3
  serve_within resident region_pair_to_serving || { result "$1" FAIL "resident is not Serving ($(ready_message resident))"; return 1; }
  HERE="$(node_of resident)"
  case "$HERE" in
    "$second") THERE="$third" ;;
    "$third") THERE="$second" ;;
    *) result "$1" FAIL "resident (allowed only in $REGION_B) is on $HERE"; return 1 ;;
  esac
}

# The node a model runs on is drained, as for an upgrade: the model starts on the other node
# of its region, not on the free one outside it, and not on the drained node again.
c27_three_nodes_drain() {
  three_nodes || { result c27_three_nodes_drain SKIP "for three GPU nodes (AMPHORA_GPU_NODES=3)"; return; }
  if ALLOWED="$REGION_B" region_pair c27_three_nodes_drain; then
    log "draining $HERE, where resident runs"
    local start=$SECONDS
    if ! kubectl drain "$HERE" --ignore-daemonsets --delete-emptydir-data --force --timeout=300s >"$OUT/c27-drain.txt" 2>&1; then
      result c27_three_nodes_drain FAIL "$HERE could not be drained (see c27-drain.txt)"
    elif wait_for "$START_TIMEOUT" serving_on resident "$THERE" && answers resident; then
      timing drained_to_serving_elsewhere $((SECONDS - start))
      result c27_three_nodes_drain PASS "$HERE drained: resident serves on $THERE, $WHERE, and answers"
    else
      result c27_three_nodes_drain FAIL "resident is $(md_field resident .status.phase) on '$(node_of resident)', not Serving on $THERE"
    fi
    kubectl uncordon "$HERE" >/dev/null
  fi
  undeploy --all
  # shellcheck disable=SC2046 # one argument per node
  set_region "$REGION" $(gpu_nodes)
}

node_is() { [ "$(kubectl get node "$1" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" = "$2" ]; }
no_pod() { [ -z "$(kubectl get pod "$1" -n "$NS" --ignore-not-found -o name)" ]; }

# The machine a model runs on loses its power and nobody tells Kubernetes. Once Kubernetes
# gives its pods up (after about six minutes by default), the model starts on the other node
# of its region. The machine then comes back, its old pod goes, and it serves again.
c28_three_nodes_power_loss() {
  three_nodes || { result c28_three_nodes_power_loss SKIP "for three GPU nodes (AMPHORA_GPU_NODES=3)"; return; }
  local outcome old
  if ! ALLOWED="$REGION_B" region_pair c28_three_nodes_power_loss; then
    # shellcheck disable=SC2046
    set_region "$REGION" $(gpu_nodes); return
  fi
  old="$(md_field resident .status.activePod)"
  log "switching off $HERE, where resident runs"
  local start=$SECONDS
  if ! node_power "$HERE" off; then
    outcome="FAIL:$HERE could not be switched off"
  elif wait_for $((START_TIMEOUT + 480)) serving_on resident "$THERE"; then
    timing power_lost_to_serving_elsewhere $((SECONDS - start))
    # The proxy pod a port-forward went to may have been on the lost node.
    forwards || log "the proxy port-forwards are not answering"
    if answers resident; then
      outcome="PASS:$HERE lost its power: resident serves on $THERE, $WHERE, and answers"
    else
      outcome="FAIL:resident is on $THERE but does not answer (HTTP $LAST_CODE)"
    fi
  else
    outcome="FAIL:resident is $(md_field resident .status.phase) on '$(node_of resident)' after $HERE lost its power, not Serving on $THERE"
  fi
  log "switching $HERE on again"
  start=$SECONDS
  # On a GPU node the driver is set up again after a start.
  if ! node_power "$HERE" on || ! wait_for 900 node_is "$HERE" True || ! wait_for 300 no_pod "$old" ||
    { gpu_mode && ! wait_for 1200 gpu_shares_offered "$HERE"; }; then
    outcome="FAIL:${outcome#*:}; and $HERE did not come back"
  else
    timing power_back_to_usable $((SECONDS - start))
    set_region returned "$HERE"
    # Where regions are fixed, it is the only free node.
    if fixed_region; then deploy_server back 0.3; else ALLOWED=returned deploy_server back 0.3; fi
    if serve_within back returned_node_to_serving && serving_on back "$HERE" && answers back; then
      outcome+="; $HERE came back and serves again"
    else
      outcome="FAIL:${outcome#*:}; and nothing serves on $HERE after it came back"
    fi
  fi
  undeploy --all
  # shellcheck disable=SC2046
  set_region "$REGION" $(gpu_nodes)
  result c28_three_nodes_power_loss "${outcome%%:*}" "${outcome#*:}"
}

# --- two GPU nodes with MIG ----------------------------------------------------

mig_nodes() { mig_mode && multinode; }
fill_ns() { if [ $(($1 % 2)) = 1 ]; then echo "$NS"; else echo "$NS_B"; fi; } # the two tenants take turns
fill_undeploy() {
  local ns
  for ns in "$NS" "$NS_B"; do kubectl delete modeldeployment --all -n "$ns" --wait=true >/dev/null 2>&1 || true; done
}

# One regulated model more than a node has slices, from two tenants: the models
# fill one node's slices and the rest go to the other node, none stuck on the full
# one. Each has a slice of its own. Leaves them running for c20.
c19_mig_nodes_full() {
  mig_nodes || { result c19_mig_nodes_full SKIP "needs MIG and two GPU nodes"; return; }
  fill_undeploy
  NS="$NS_B" canaries
  local slices i ns pod nodes="" devices="" waiting="" states=""
  slices="$(gpu_allocatable)"
  # One at a time, so that each is placed knowing the ones before it.
  for i in $(seq $((slices + 1))); do
    ns="$(fill_ns "$i")"
    regulated "$ns" "fill-$i"
    if NS="$ns" serve_within "fill-$i" "mig_fill_${i}_to_serving"; then
      nodes+="$(NS="$ns" node_of "fill-$i")"$'\n'
    else
      waiting+=" fill-$i"
      kubectl get modeldeployment "fill-$i" -n "$ns" -o yaml >"$OUT/c19-fill-$i.yaml" 2>&1 || true
      kubectl get pods -n "$ns" -o wide >"$OUT/c19-fill-$i-pods.txt" 2>&1 || true
    fi
  done
  states="$(grep . <<<"$nodes" | sort | uniq -c | awk '{printf "%s: %s, ", $2, $1}')"
  states="${states%, }"
  if [ -n "$waiting" ]; then
    result c19_mig_nodes_full FAIL "not Serving:$waiting (each node has $slices slices; Serving: $states)"; return
  fi
  if [ "$(grep . <<<"$nodes" | sort -u | wc -l)" != 2 ]; then
    result c19_mig_nodes_full FAIL "not placed on both nodes: $states"; return
  fi
  if gpu_mode; then
    for i in $(seq $((slices + 1))); do
      ns="$(fill_ns "$i")"; pod="$(NS="$ns" md_field "fill-$i" .status.activePod)"
      devices+="$(mig_uuids "$ns" "$pod")"$'\n'
    done
    printf '%s' "$devices" >"$OUT/c19-mig-devices.txt"
    if [ "$(grep -c . <<<"$devices")" != $((slices + 1)) ] || [ -n "$(grep . <<<"$devices" | sort | uniq -d)" ]; then
      result c19_mig_nodes_full FAIL "each pod must see exactly one MIG device of its own (see c19-mig-devices.txt)"; return
    fi
  fi
  result c19_mig_nodes_full PASS "$((slices + 1)) regulated models of two tenants, $slices slices per node; $states"
}

# The second node is lost while regulated models of two tenants run: one that ran
# there gets a slice on the first node and answers. When the node is back it offers
# its slices again and a regulated model serves on it.
c20_mig_node_loss() {
  mig_nodes || { result c20_mig_node_loss SKIP "needs MIG and two GPU nodes"; return; }
  fill_undeploy
  local first second node outcome
  first="$(node_name)"; second="$(second_node)"
  # Regions put one model on each node: lost may run in both, and the first node is in
  # neither while it is placed; stays may run only in the first node's region. Neither
  # is edited later, because a changed deployment is released again.
  kubectl label node "$first" --overwrite topology.kubernetes.io/region=elsewhere >/dev/null
  ALLOWED="$REGION, $REGION_B" regulated "$NS" lost
  if ! { serve_within lost mig_lost_to_serving && serving_on lost "$second"; }; then
    kubectl label node "$first" --overwrite "topology.kubernetes.io/region=$REGION" >/dev/null
    result c20_mig_node_loss FAIL "no regulated model Serving on $second"; return
  fi
  kubectl label node "$first" --overwrite "topology.kubernetes.io/region=$REGION_B" >/dev/null
  NS="$NS_B" ALLOWED="$REGION_B" regulated "$NS_B" stays
  if ! NS="$NS_B" serve_within stays mig_stays_to_serving; then
    kubectl label node "$first" --overwrite "topology.kubernetes.io/region=$REGION" >/dev/null
    result c20_mig_node_loss FAIL "no regulated model Serving on $first"; return
  fi
  local stays_pod; stays_pod="$(NS="$NS_B" md_field stays .status.activePod)"
  log "stopping $second, where $NS/lost runs"
  if gpu_mode; then agent_ssh sudo systemctl stop k3s-agent; else docker stop "$second" >/dev/null; fi
  kubectl delete node "$second" --wait=true >/dev/null
  local start=$SECONDS
  if ! wait_for "$START_TIMEOUT" serving_on lost "$first"; then
    outcome="FAIL:lost is not Serving on $first after $second was lost ($(md_field lost .status.phase))"
  else
    timing mig_node_lost_to_serving_elsewhere $((SECONDS - start))
    forwards || log "the proxy port-forwards are not answering"
    if ! answers lost; then
      outcome="FAIL:lost moved to $first but does not answer through the proxy (HTTP $LAST_CODE)"
    elif ! NS="$NS_B" phase_is stays Serving || [ "$(NS="$NS_B" md_field stays .status.activePod)" != "$stays_pod" ]; then
      outcome="FAIL:the other tenant's model on $first was disturbed"
    elif gpu_mode && [ "$(mig_uuids "$NS" "$(md_field lost .status.activePod)")" = "$(mig_uuids "$NS_B" "$stays_pod")" ]; then
      outcome="FAIL:both tenants' models see the same MIG device on $first"
    else
      outcome="PASS:lost moved from $second to a slice on $first and answers; the other tenant's model kept running"
    fi
  fi
  log "bringing $second back"
  if gpu_mode; then agent_ssh sudo systemctl start k3s-agent; else docker start "$second" >/dev/null; fi
  if ! node_rejoins "$second"; then
    outcome="FAIL:${outcome#*:}; and $second did not come back with its slices"
  else
    kubectl label node "$second" --overwrite topology.kubernetes.io/region=returned >/dev/null
    ALLOWED=returned regulated "$NS" back
    if serve_within back mig_rejoined_node_to_serving && serving_on back "$second"; then
      outcome+="; $second came back with $(gpu_allocatable "$second") slices and serves again"
    else
      outcome="FAIL:${outcome#*:}; and no regulated model serves on $second after it came back"
    fi
  fi
  fill_undeploy
  for node in "$first" "$second"; do
    kubectl label node "$node" --overwrite "topology.kubernetes.io/region=$REGION" >/dev/null
  done
  result c20_mig_node_loss "${outcome%%:*}" "${outcome#*:}"
}

# --- several GPUs in one node ----------------------------------------------------

# several_gpus <check> [whole]: true on one node with several GPUs and no MIG (and, with
# whole, no time-slicing); otherwise records why the check is skipped.
several_gpus() {
  local why=""
  if multinode; then why="for one GPU node"
  elif [ "$(gpu_count)" -lt 2 ]; then why="the node has one GPU"
  elif mig_mode; then why="for GPUs without MIG"
  elif [ "${2:-}" = whole ] && ! whole_gpus; then why="for GPUs that are not time-sliced (AMPHORA_GPU_SHARES=1)"
  fi
  [ -n "$why" ] || return 0
  result "$1" SKIP "$why"; return 1
}

sharing_model() { # sharing_model <name>: a model that may share the node, on one GPU (or share of one)
  TENANCY=TrustedMultiTenant SPEC_EXTRA="gpuFraction: timeslice" deploy_server "$1" 0.3
}

# gpu_uuids <deployment>: the GPUs its serving container can see, one per line
gpu_uuids() {
  kubectl exec -n "$NS" "$(md_field "$1" .status.activePod)" -c model -- nvidia-smi -L 2>/dev/null |
    grep -o 'GPU-[0-9a-f-]*' || true
}

ready_message() { md_field "$1" '.status.conditions[?(@.type=="Ready")].message'; }
# waiting_because <deployment> <text>: it was not placed, and its status says why
waiting_because() { phase_is "$1" Pending && [[ "$(ready_message "$1")" == *"$2"* ]]; }

# As many models as the node has GPUs, each asking for one: all serve and answer, and
# each sees one GPU. Without time-slicing the GPUs are all different, and one more
# model waits until one of the others has gone.
c21_gpus_apart() {
  several_gpus c21_gpus_apart || return 0
  undeploy --all
  local count i seen="" what
  count="$(gpu_count)"
  for i in $(seq "$count"); do sharing_model "apart-$i"; done
  for i in $(seq "$count"); do
    serve_within "apart-$i" "gpus_apart_${i}_to_serving" ||
      { result c21_gpus_apart FAIL "apart-$i is not Serving ($(ready_message "apart-$i"))"; return; }
    answers "apart-$i" || { result c21_gpus_apart FAIL "apart-$i does not answer through the proxy (HTTP $LAST_CODE)"; return; }
  done
  if gpu_mode; then
    for i in $(seq "$count"); do seen+="$(gpu_uuids "apart-$i" | sed "s/^/apart-$i /")"$'\n'; done
    grep . <<<"$seen" >"$OUT/c21-gpus.txt" || true
    if [ "$(cut -d' ' -f1 "$OUT/c21-gpus.txt" | sort | uniq -c | awk '$1 == 1' | wc -l)" != "$count" ]; then
      result c21_gpus_apart FAIL "each model must see exactly one GPU (see c21-gpus.txt)"; return
    fi
    what="each sees one GPU, $(cut -d' ' -f2 "$OUT/c21-gpus.txt" | sort -u | wc -l) GPU(s) used in all"
  else
    what="which GPU each got is not checked in kind mode"
  fi
  if ! whole_gpus; then
    undeploy --all
    result c21_gpus_apart PASS "$count models on $count time-sliced GPUs answer; $what"; return
  fi
  if gpu_mode && [ "$(cut -d' ' -f2 "$OUT/c21-gpus.txt" | sort -u | wc -l)" != "$count" ]; then
    result c21_gpus_apart FAIL "two models were given the same GPU (see c21-gpus.txt)"; return
  fi
  sharing_model apart-more
  if ! wait_for 120 waiting_because apart-more "without 1 free nvidia.com/gpu"; then
    result c21_gpus_apart FAIL "with every GPU taken, one more model is $(md_field apart-more .status.phase): $(ready_message apart-more)"; return
  fi
  undeploy apart-1
  if serve_within apart-more gpu_freed_to_serving; then
    result c21_gpus_apart PASS "$count models, one GPU each, answer; $what; one more waited until a GPU was free"
  else
    result c21_gpus_apart FAIL "apart-more did not start after a GPU was free ($(ready_message apart-more))"
  fi
  undeploy --all
}

# One model spread over two GPUs (vLLM's tensor parallelism) sees both, uses the
# memory of both and answers; a model asking for more GPUs than the node has waits.
c22_gpus_together() {
  several_gpus c22_gpus_together whole || return 0
  undeploy --all
  local more used=""; more=$(($(gpu_count) + 1))
  GPUS_EACH=$more deploy_server toomany
  if ! wait_for 120 waiting_because toomany "without $more free nvidia.com/gpu"; then
    result c22_gpus_together FAIL "a model asking for $more GPUs is $(md_field toomany .status.phase): $(ready_message toomany)"; return
  fi
  undeploy toomany
  GPUS_EACH=2 deploy_server together 0.35 --tensor-parallel-size 2
  if ! serve_within together two_gpu_model_to_serving; then
    kubectl logs -n "$NS" -l amphora.amphora.sh/hijacked-by=together -c model --tail=200 >"$OUT/c22-together.log" 2>&1 || true
    result c22_gpus_together FAIL "the model on two GPUs is not Serving ($(ready_message together); see c22-together.log)"; return
  fi
  answers together || { result c22_gpus_together FAIL "it does not answer through the proxy (HTTP $LAST_CODE)"; return; }
  if gpu_mode; then
    gpu_uuids together >"$OUT/c22-gpus.txt"
    host_nvidia_smi --query-gpu=uuid,memory.used --format=csv,noheader,nounits >"$OUT/c22-memory.txt"
    if [ "$(sort -u "$OUT/c22-gpus.txt" | wc -l)" != 2 ] ||
      [ "$(grep -Ff "$OUT/c22-gpus.txt" "$OUT/c22-memory.txt" | awk -F', ' '$2 > 1000' | wc -l)" != 2 ]; then
      result c22_gpus_together FAIL "it does not hold memory on two GPUs (see c22-gpus.txt, c22-memory.txt)"; return
    fi
    used=" and holds memory on both"
  fi
  undeploy together
  result c22_gpus_together PASS "a model on two GPUs answers$used; one asking for $more GPUs waits"
}

# A SingleTenant model on one GPU keeps the whole node: another model waits, although
# a GPU is free, and is placed once the first has gone.
c23_gpus_single_tenant() {
  several_gpus c23_gpus_single_tenant || return 0
  undeploy --all
  deploy_server alone
  serve_within alone single_tenant_to_serving || { result c23_gpus_single_tenant FAIL "alone is not Serving"; return; }
  sharing_model beside
  if ! wait_for 120 waiting_because beside "sharing rules for TrustedMultiTenant"; then
    result c23_gpus_single_tenant FAIL "a model beside a SingleTenant one is $(md_field beside .status.phase): $(ready_message beside)"; return
  fi
  phase_is alone Serving || { result c23_gpus_single_tenant FAIL "the SingleTenant model stopped serving"; return; }
  undeploy alone
  if serve_within beside after_single_tenant_to_serving; then
    result c23_gpus_single_tenant PASS "another model waited while a GPU was free, and serves now that the SingleTenant one has gone"
  else
    result c23_gpus_single_tenant FAIL "beside did not start after the SingleTenant model had gone ($(ready_message beside))"
  fi
  undeploy --all
}

# A model that fits the memory of the GPUs together but no single one is not placed.
# The node is relabelled to have small GPUs, then given its real memory back.
c24_gpus_too_small() {
  several_gpus c24_gpus_too_small || return 0
  undeploy --all
  local node label=amphora.amphora.sh/gpu-vram-mb total outcome
  node="$(node_name)"
  total="$(kubectl get node "$node" -o jsonpath="{.metadata.labels.${label//./\\.}}")"
  kubectl label node "$node" --overwrite "$label=$((6000 * $(gpu_count)))" >/dev/null
  sharing_model big # counts as 8192 MB
  if wait_for 120 waiting_because big "8192 MB each"; then
    outcome="PASS:8192 MB not placed on $(gpu_count) GPUs of 6000 MB"
  else
    outcome="FAIL:8192 MB on $(gpu_count) GPUs of 6000 MB is $(md_field big .status.phase): $(ready_message big)"
  fi
  kubectl label node "$node" --overwrite "$label=$total" >/dev/null
  if serve_within big gpu_memory_restored_to_serving; then
    outcome+="; with the real memory it serves"
  else
    outcome="FAIL:${outcome#*:}; and it does not serve with the real memory ($(ready_message big))"
  fi
  undeploy --all
  result c24_gpus_too_small "${outcome%%:*}" "${outcome#*:}"
}

# With MIG on several GPUs: one regulated model more than one GPU has slices, from two
# tenants. All serve, each on a slice of its own, and the slices are on two GPUs.
c25_gpus_mig_slices() {
  mig_mode || { result c25_gpus_mig_slices SKIP "not a MIG run (AMPHORA_GPU_MIG)"; return; }
  ! multinode || { result c25_gpus_mig_slices SKIP "for one GPU node"; return; }
  local gpus slices models i ns pod seen=""
  gpus="$(gpu_count)"; slices="$(gpu_allocatable)"
  [ "$gpus" -ge 2 ] || { result c25_gpus_mig_slices SKIP "the node has one GPU"; return; }
  models=$((slices / gpus + 1))
  fill_undeploy
  NS="$NS_B" canaries
  for i in $(seq "$models"); do regulated "$(fill_ns "$i")" "slice-$i"; done
  for i in $(seq "$models"); do
    ns="$(fill_ns "$i")"
    if ! NS="$ns" serve_within "slice-$i" "mig_gpus_${i}_to_serving"; then
      result c25_gpus_mig_slices FAIL "slice-$i is not Serving ($(NS="$ns" ready_message "slice-$i"))"; return
    fi
    if gpu_mode; then
      pod="$(NS="$ns" md_field "slice-$i" .status.activePod)"
      seen+="slice-$i $(kubectl exec -n "$ns" "$pod" -c model -- nvidia-smi -L 2>/dev/null |
        grep -oE '(GPU|MIG)-[0-9a-f-]+' | tr '\n' ' ' || true)"$'\n'
    fi
  done
  if gpu_mode; then
    printf '%s' "$seen" >"$OUT/c25-mig-devices.txt"
    local devices parents
    devices="$(grep -oE 'MIG-[0-9a-f-]+' "$OUT/c25-mig-devices.txt" || true)"
    parents="$(grep -oE 'GPU-[0-9a-f-]+' "$OUT/c25-mig-devices.txt" | sort -u | wc -l || true)"
    if [ "$(grep -c . <<<"$devices")" != "$models" ] || [ "$(sort -u <<<"$devices" | wc -l)" != "$models" ] ||
      [ "$parents" -lt 2 ]; then
      result c25_gpus_mig_slices FAIL "each pod must see one MIG device of its own, on at least two GPUs together (see c25-mig-devices.txt)"; return
    fi
    seen=" on $parents GPUs"
  fi
  fill_undeploy
  result c25_gpus_mig_slices PASS "$models regulated models of two tenants, each on a slice of its own$seen; $((slices / gpus)) slices per GPU"
}

ALL=(c01_gpu c02_cold_create c03_hijack c04_release c05_rollout c06_identity_and_streaming c07_model_files
  c08_residency c09_failures c16_nodes_spread c17_node_loss c18_nodes_residency
  c26_three_nodes_spread c27_three_nodes_drain c28_three_nodes_power_loss
  c21_gpus_apart c22_gpus_together c23_gpus_single_tenant c24_gpus_too_small c15_pod_gate c10_audit c11_mig_slices c12_mig_tenants c13_mig_tenancy_rules c14_mig_release
  c19_mig_nodes_full c20_mig_node_loss c25_gpus_mig_slices)

main() {
  # A run that was stopped part-way can leave deployments holding the GPU.
  for ns in "$NS" "$NS_B"; do
    kubectl delete modeldeployment,pausepool --all -n "$ns" --wait=true >/dev/null 2>&1 || true
  done
  forwards || die "port-forwards to the proxy failed"
  canaries
  [ ! -s "$RESULTS" ] || mv "$RESULTS" "$OUT/results.$(date -u +%Y%m%dT%H%M%S).tsv"
  local checks=("$@")
  [ ${#checks[@]} -gt 0 ] || checks=("${ALL[@]}")
  for c in "${checks[@]}"; do
    log "--- $c"
    forwards || log "the proxy port-forwards are not answering"
    "$c" || result "$c" FAIL "the check itself failed (exit $?)"
  done
  echo
  column -t -s $'\t' "$RESULTS" 2>/dev/null || cat "$RESULTS"
  ! grep -q $'\tFAIL\t' "$RESULTS"
}

main "$@"
