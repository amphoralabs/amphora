#!/usr/bin/env bash
# Takes a fresh Ubuntu machine with an NVIDIA GPU, or several (AMPHORA_GPU_MODE=gpu, the
# default; run as a user with sudo) or this workstation (AMPHORA_GPU_MODE=kind,
# a dry run with no GPU) to a cluster with Amphora installed and ready for
# run.sh. Safe to re-run, also with another AMPHORA_GPU_SHARES or, once MIG mode is on
# (mig-host.sh), with AMPHORA_GPU_MIG=true.
#
# gpu mode installs k3s, the NVIDIA GPU Operator (time-slicing each GPU into
# AMPHORA_GPU_SHARES shares; 1: not sliced), cert-manager, a MinIO server with an Object Lock
# bucket for the audit record, and Amphora's images at AMPHORA_TAG from
# AMPHORA_REGISTRY (built from this checkout when AMPHORA_TAG is unset). It
# downloads AMPHORA_HF_MODEL to the node and signs it with a key and with a
# certificate, and downloads a public NVIDIA NGC model NVIDIA signed.
#
# With AMPHORA_GPU_NODES=2, a second machine (AMPHORA_GPU_AGENT) joins as a k3s
# agent and gets the same GPU sharing, labels, images and model files; in kind
# mode the cluster gets a worker node.
#
# aks mode (run by aks.sh) installs the same on an existing AKS cluster, from any machine:
# the GPU Operator also installs the driver, and with AMPHORA_GPU_MIG=true it turns MIG mode on,
# which restarts the node. Without AMPHORA_TAG the Amphora images are built where this runs.
#
# `bootstrap.sh prepare` only does what needs no cluster (tools, model files, keys), so that
# aks.sh can do it before it rents anything. `bootstrap.sh amphora` only installs Amphora, from
# this checkout, over what is there: an upgrade.
source "$(dirname "$0")/lib.sh"

K3S_VERSION="${AMPHORA_K3S_VERSION:-v1.34.13+k3s1}"
# The k3s installer, from the commit of the v1.34.13+k3s1 tag, checked against this
# hash before it runs. It installs whichever K3S_VERSION it is given.
K3S_INSTALLER_COMMIT=b3bd2818fe9d5bee0f257143af6cf41337f21b7b
K3S_INSTALLER_SHA256=40b487f0d8ef4f5d1bf422e7bb6228cc7789c40ecc66c5ab067d396bbee9816e
GPU_OPERATOR_VERSION="${AMPHORA_GPU_OPERATOR_VERSION:-v26.7.3}"
# Set to true when the image already has the NVIDIA driver (most GPU cloud images).
DRIVER_PREINSTALLED="${AMPHORA_DRIVER_PREINSTALLED:-true}"
CERT_MANAGER_VERSION="v1.21.3"
MINIO_IMAGE="cgr.dev/chainguard/minio@sha256:7cba7a29c46ea160cf4680fec4071732fb46837c2ef403bd322cd8ed8a7c2589"
MODELS_DIR="/var/lib/amphora-gpu"   # on the node: models/<name> and models/<name>.sig
VENV="$STATE/venv"
PKI="$STATE/pki"
SYSTEM_NS=amphora-system

# --- cluster ---------------------------------------------------------------

# k3s_installer <file>: downloads the pinned k3s installer and checks its hash.
k3s_installer() {
  curl -fsSL -o "$1" "https://raw.githubusercontent.com/k3s-io/k3s/$K3S_INSTALLER_COMMIT/install.sh"
  echo "$K3S_INSTALLER_SHA256  $1" | sha256sum -c - >/dev/null || die "the k3s installer does not match its pinned hash"
}

# install_helm: the helm release the Makefile pins, checked against its published checksum.
install_helm() {
  local v f d
  v="$(sed -n 's/^HELM_VERSION ?= //p' "$REPO_ROOT/Makefile")"
  f="helm-$v-linux-amd64.tar.gz"
  d="$(mktemp -d)"
  curl -fsSL -o "$d/$f" "https://get.helm.sh/$f"
  curl -fsSL -o "$d/$f.sha256sum" "https://get.helm.sh/$f.sha256sum"
  (cd "$d" && sha256sum -c "$f.sha256sum" >/dev/null) || die "helm $v does not match its published checksum"
  tar -xzf "$d/$f" -C "$d"
  sudo install -m 0755 "$d/linux-amd64/helm" /usr/local/bin/helm
  rm -rf "$d"
}

# fast_disk: puts the cluster's datastore on AMPHORA_GPU_FAST_DISK, a local disk of the
# machine. On a slow system disk etcd's writes can take seconds, and k3s restarts. Only an empty disk is formatted; fstab mounts it again after a restart.
K3S_DB=/var/lib/rancher/k3s/server/db
fast_disk() {
  local disk="${AMPHORA_GPU_FAST_DISK:-}" uuid
  [ -n "$disk" ] || return 0
  if ! [ -b "$disk" ]; then log "no disk $disk: the datastore stays on the system disk"; return; fi
  if [ -n "$(sudo wipefs --no-act "$disk")" ]; then log "$disk is not empty: the datastore stays on the system disk"; return; fi
  sudo mkfs.ext4 -q "$disk"
  uuid="$(sudo blkid -s UUID -o value "$disk")"
  sudo mkdir -p "$K3S_DB"
  echo "UUID=$uuid $K3S_DB ext4 defaults,nofail,x-systemd.before=k3s.service 0 2" | sudo tee -a /etc/fstab >/dev/null
  sudo mount "$K3S_DB"
  sudo chmod 700 "$K3S_DB"
  log "the cluster's datastore is on $disk"
}

cluster_gpu() {
  if ! command -v k3s >/dev/null; then
    fast_disk
    log "installing k3s $K3S_VERSION"
    # Embedded etcd: under the suite's write load the default SQLite datastore
    # failed a commit and stopped the k3s server in two of three L4 runs.
    k3s_installer "$STATE/k3s-install.sh"
    INSTALL_K3S_VERSION="$K3S_VERSION" sh "$STATE/k3s-install.sh" --write-kubeconfig-mode 600 --cluster-init
  fi
  # shellcheck disable=SC2024 # root reads k3s's file; the user writes its own copy
  sudo cat /etc/rancher/k3s/k3s.yaml >"$KUBECONFIG"
  chmod 600 "$KUBECONFIG"
  wait_for 120 kubectl get nodes || die "k3s did not come up"
  # k3s names the node after the host, lowercased; its API answers before the node has registered.
  local host; host="$(hostname | tr '[:upper:]' '[:lower:]')"
  wait_for 180 kubectl get node "$host" || die "the node $host did not register"
  kubectl label node "$host" --overwrite "$ROLE_LABEL=first" >/dev/null
  if multinode; then join_agent; fi

  command -v helm >/dev/null || install_helm
  # On k3s only the socket is set: the toolkit adds its runtime through the
  # drop-in directory k3s's containerd config imports.
  gpu_operator --set driver.enabled="$([ "$DRIVER_PREINSTALLED" = true ] && echo false || echo true)" \
    --set toolkit.env[0].name=CONTAINERD_SOCKET --set toolkit.env[0].value=/run/k3s/containerd/containerd.sock
  label_gpu_nodes
  if [ -z "$TAG" ]; then
    command -v docker >/dev/null || apt_install docker.io docker-buildx
    build_images "sudo k3s ctr -n k8s.io images import -"
    if multinode; then build_images "agent_ssh sudo k3s ctr -n k8s.io images import -"; fi
  fi
}

# The cluster aks.sh made: its GPU nodes come without a driver, so the GPU Operator installs one.
cluster_aks() {
  check_context
  command -v helm >/dev/null || die "helm is needed"
  # Oldest first, so the first node stays the first when others are added.
  local nodes i roles=(first second third)
  mapfile -t nodes < <(kubectl get nodes -l "$AKS_GPU_LABEL" --sort-by=.metadata.creationTimestamp \
    -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
  [ "${#nodes[@]}" = "$NODES" ] || die "${#nodes[@]} nodes are labelled $AKS_GPU_LABEL; AMPHORA_GPU_NODES is $NODES"
  for i in "${!nodes[@]}"; do kubectl label node "${nodes[$i]}" --overwrite "$ROLE_LABEL=${roles[$i]}" >/dev/null; done
  loader_pods # the model server's image is large: it is pulled while the driver installs
  gpu_operator --set driver.enabled=true
  label_gpu_nodes
  aks_images
}

# aks_images: without AMPHORA_TAG, builds the Amphora images here and puts them on every node, so
# that code that is in no registry can be tested. A node has no shell: a pod there loads them.
aks_images() {
  if [ -n "$TAG" ]; then return; fi
  local node c loads=() load
  log "building images from this checkout"
  for c in "${COMPONENTS[@]}"; do
    docker build -q -t "$(image "${c%%:*}")" -f "$REPO_ROOT/${c#*:}" "$REPO_ROOT" >/dev/null
  done
  for c in "${COMPONENTS[@]}"; do image "${c%%:*}"; done | xargs docker save | gzip -1 >"$STATE/images.tar.gz"
  for node in $(kubectl get nodes -o jsonpath='{.items[*].metadata.name}'); do
    kubectl delete pod "images-$node" --ignore-not-found --now >/dev/null
    kubectl apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: "images-$node", namespace: default}
spec:
  nodeName: $node
  restartPolicy: Never
  containers:
  - name: images
    image: $LOADER_IMAGE
    command: [sleep, "3600"]
    securityContext: {privileged: true}
    volumeMounts: [{name: host, mountPath: /host}]
  volumes: [{name: host, hostPath: {path: /}}]
EOF
    (kubectl wait --for=condition=Ready "pod/images-$node" --timeout=300s >/dev/null &&
      kubectl exec -i "images-$node" -- chroot /host ctr -n k8s.io images import - <"$STATE/images.tar.gz" >/dev/null &&
      kubectl delete pod "images-$node" --now >/dev/null) &
    loads+=($!)
  done
  for load in "${loads[@]}"; do wait "$load" || die "the images did not reach every node"; done
  log "the images are on every node"
}
LOADER_IMAGE=busybox:1.37
AKS_GPU_LABEL=amphora-gpu-test/gpu=true # set by aks.sh on its GPU node pools

# gpu_operator [helm flags...]: installs it and waits until every GPU node offers its shares or slices.
gpu_operator() {
  kubectl create namespace gpu-operator --dry-run=client -o yaml | kubectl apply -f -
  kubectl apply -n gpu-operator -f - <<EOF
apiVersion: v1
kind: ConfigMap
metadata: {name: time-slicing-config}
data:
  any: |-
    version: v1
    sharing:
      timeSlicing:
        resources:
        - name: nvidia.com/gpu
          replicas: $((GPU_SHARES > 1 ? GPU_SHARES : 2)) # not used with 1
EOF
  helm repo add nvidia https://helm.ngc.nvidia.com/nvidia >/dev/null 2>&1 || true
  helm repo update nvidia >/dev/null
  # Whole GPUs, time-slicing them, or MIG slices with each slice its own
  # resource (mixed strategy). Enabling MIG mode needs a reboot on a cloud VM;
  # mig-host.sh does that before this runs, the reboot here is a fallback. No
  # default layout, without MIG too: the MIG manager's own (all-disabled) would turn MIG
  # off again, with a reboot, on a node that mig_node has not labelled yet.
  local sharing=(--set migManager.config.default= --wait)
  if [ "$GPU_SHARES" -gt 1 ]; then
    sharing+=(--set devicePlugin.config.name=time-slicing-config --set devicePlugin.config.default=any)
  fi
  if mig_mode; then
    # No --wait: with MIG mode on and no slices yet, the device plugin finds no
    # device and never gets Ready. mig_node creates the slices below.
    sharing=(--set mig.strategy=mixed --set migManager.config.default= --set 'migManager.env[0].name=WITH_REBOOT'
      --set-string 'migManager.env[0].value=true')
  fi
  log "installing the GPU Operator $GPU_OPERATOR_VERSION"
  helm upgrade --install gpu-operator nvidia/gpu-operator -n gpu-operator --version "$GPU_OPERATOR_VERSION" \
    "${sharing[@]}" "$@" --timeout 20m
  local node
  if mig_mode; then
    wait_for 900 mig_managers_ready || die "the GPU Operator's MIG manager is not Ready on every GPU node"
    for node in $(gpu_nodes); do mig_node "$node" || die "$node does not offer at least two $(gpu_resource) slices"; done
  else
    for node in $(gpu_nodes); do wait_for 1200 gpu_shares_offered "$node" || die "$node does not offer each GPU $GPU_SHARES times"; done
  fi
}

# Before the MIG manager runs, setting up the container toolkit restarts k3s,
# which can break off a layout change that has already begun.
mig_managers_ready() {
  [ "$(kubectl get daemonset -n gpu-operator nvidia-mig-manager -o jsonpath='{.status.numberReady}')" = \
    "$(gpu_nodes | wc -w)" ]
}

# Amphora's labels on every GPU node: the memory of its GPUs together (both machines are the
# same type, so the first one's) and the region. run.sh calls it again after a
# node it removed has joined again.
label_gpu_nodes() {
  local mib node
  mib="$(host_nvidia_smi --query-gpu=memory.total --format=csv,noheader,nounits | awk '{s += $1} END {print s}')"
  for node in $(gpu_nodes); do
    kubectl label node "$node" --overwrite "amphora.amphora.sh/gpu-vram-mb=$mib" \
      "topology.kubernetes.io/region=$REGION" >/dev/null
  done
}

# The second machine joins as a k3s agent, over the private network.
join_agent() {
  local token ip node
  if ! agent_ssh command -v k3s >/dev/null; then
    log "joining $AGENT as a k3s agent"
    token="$(sudo cat /var/lib/rancher/k3s/server/node-token)"
    ip="$(hostname -I | awk '{print $1}')"
    k3s_installer "$STATE/k3s-install.sh"
    agent_ssh "cat >/tmp/k3s-install.sh" <"$STATE/k3s-install.sh"
    agent_ssh "INSTALL_K3S_VERSION='$K3S_VERSION' K3S_URL='https://$ip:6443' \
      K3S_TOKEN='$token' sh /tmp/k3s-install.sh agent" >/dev/null
  fi
  node="$(agent_ssh hostname | tr '[:upper:]' '[:lower:]')"
  wait_for 300 kubectl get node "$node" || die "$AGENT did not join the cluster"
  kubectl wait --for=condition=Ready "node/$node" --timeout=300s >/dev/null || die "$node is not Ready"
  kubectl label node "$node" --overwrite "$ROLE_LABEL=second" >/dev/null
}

# The Amphora images, and the Dockerfile of each.
COMPONENTS=(manager:Dockerfile proxy:Dockerfile.proxy podtls:Dockerfile.podtls modelverify:Dockerfile.modelverify)

# build_images <import command>: builds the Amphora images from this checkout
# and pipes each one (docker save) into the import command.
build_images() {
  log "building images from this checkout"
  local c f
  for c in "${COMPONENTS[@]}"; do
    f="${c#*:}"; c="${c%%:*}"
    sudo docker build -q -t "$(image "$c")" -f "$REPO_ROOT/$f" "$REPO_ROOT" >/dev/null
    sudo docker save "$(image "$c")" | $1 >/dev/null
  done
}

cluster_kind() {
  local kind
  kind="$(command -v kind || true)"
  if [ -z "$kind" ]; then
    (cd "$REPO_ROOT" && make kind >/dev/null)
    kind="$(find "$REPO_ROOT/bin" -maxdepth 1 -name 'kind-*' | sort | tail -1)"
  fi
  if ! grep -qx "$KIND_CLUSTER" <<<"$("$kind" get clusters 2>/dev/null)"; then
    local config=()
    if three_nodes; then config=(--config "$GPU_DIR/kind-three-nodes.yaml")
    elif multinode; then config=(--config "$GPU_DIR/kind-two-nodes.yaml"); fi
    "$kind" create cluster --name "$KIND_CLUSTER" --kubeconfig "$KUBECONFIG" "${config[@]}" --wait 120s
  fi
  kubectl label node "$KIND_CLUSTER-control-plane" --overwrite "$ROLE_LABEL=first" >/dev/null
  if multinode; then
    kubectl label node "$KIND_CLUSTER-worker" --overwrite "$ROLE_LABEL=second" >/dev/null
    if three_nodes; then kubectl label node "$KIND_CLUSTER-worker2" --overwrite "$ROLE_LABEL=third" >/dev/null; fi
    # Like the k3s machines, every node takes ordinary pods.
    kubectl taint node "$KIND_CLUSTER-control-plane" node-role.kubernetes.io/control-plane:NoSchedule- \
      >/dev/null 2>&1 || true
  fi
  kubectl label node --all --overwrite "amphora.amphora.sh/gpu-vram-mb=$((24000 * KIND_GPUS))" "topology.kubernetes.io/region=$REGION"
  local node
  for node in $(gpu_nodes); do kind_gpus "$node" || die "$node does not advertise its GPUs"; done
  # In MIG mode the node stands in for 80 GB cards, so c14's rollout fits beside two regulated models.
  if mig_mode; then
    kubectl label node --all --overwrite "amphora.amphora.sh/gpu-vram-mb=$((81920 * KIND_GPUS))"
    for node in $(gpu_nodes); do mig_node "$node" || die "$node does not advertise its $(gpu_resource) slices"; done
  fi
  printf 'apiVersion: node.k8s.io/v1\nkind: RuntimeClass\nmetadata: {name: nvidia}\nhandler: runc\n' |
    kubectl apply -f -
  log "building images from this checkout"
  local c f
  for c in "${COMPONENTS[@]}"; do
    f="${c#*:}"; c="${c%%:*}"
    docker build -q -t "$(image "$c")" -f "$REPO_ROOT/$f" "$REPO_ROOT" >/dev/null
    "$kind" load docker-image "$(image "$c")" --name "$KIND_CLUSTER" >/dev/null
  done
  docker build -q -t "$(model_image)" -f "$REPO_ROOT/test/e2e/stubmodel/Dockerfile" "$REPO_ROOT" >/dev/null
  "$kind" load docker-image "$(model_image)" --name "$KIND_CLUSTER" >/dev/null
}

# --- tools, model files and keys --------------------------------------------

# A fresh cloud image may not have the package lists for every component yet.
apt_install() {
  sudo DEBIAN_FRONTEND=noninteractive apt-get update -qq &&
    sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "$@" >/dev/null
}

tools() {
  if [ ! -x "$VENV/bin/model_signing" ]; then
    if [ "$MODE" = gpu ]; then apt_install python3-venv python3-pip; fi
    if ! python3 -m venv "$VENV" 2>/dev/null; then
      # No ensurepip here: an empty venv, given its own pip by the system one.
      rm -rf "$VENV"; python3 -m venv --without-pip "$VENV"
      pip3 --python "$VENV/bin/python" install -q --ignore-installed pip
    fi
    "$VENV/bin/python" -m pip install -q model-signing certifi pyopenssl huggingface_hub
  fi
  if [ ! -x "$STATE/amphora-audit" ]; then
    command -v go >/dev/null || die "Go is needed to build amphora-audit (see go.mod for the version)"
    (cd "$REPO_ROOT" && go build -o "$STATE/amphora-audit" ./cmd/amphora-audit)
  fi
}

# Stages the model directory, a tampered copy and their signatures in $STATE/models.
stage_models() {
  local stage="$STATE/models" key="$STATE/model.key"
  mkdir -p "$stage"
  if [ ! -d "$stage/qwen" ]; then
    if gpu_mode; then
      "$VENV/bin/hf" download "$HF_MODEL" --local-dir "$stage/qwen" --exclude '*.md' --exclude '.gitattributes'
      rm -rf "$stage/qwen/.cache"
      [ -f "$stage/qwen/config.json" ] || { rm -rf "$stage/qwen"; die "$HF_MODEL downloaded without a config.json"; }
    else
      mkdir -p "$stage/qwen"
      echo '{"model_type": "stub"}' >"$stage/qwen/config.json"
      # A valid safetensors file: header length (65), header, one 1 MiB tensor.
      {
        printf '\x41\0\0\0\0\0\0\0'
        printf '{"t":{"dtype":"U8","shape":[1048576],"data_offsets":[0,1048576]}}'
        head -c 1048576 /dev/urandom
      } >"$stage/qwen/model.safetensors"
    fi
  fi
  if [ ! -f "$key" ]; then
    openssl ecparam -name prime256v1 -genkey -noout -out "$key"
    openssl ec -in "$key" -pubout -out "$STATE/model.pub" 2>/dev/null
  fi
  [ -f "$stage/qwen.sig" ] ||
    "$VENV/bin/model_signing" sign key "$stage/qwen" --private_key "$key" --signature "$stage/qwen.sig"
  # The tampered copy carries the original signature and one changed file.
  rm -rf "$stage/tampered"; cp -R "$stage/qwen" "$stage/tampered"; cp "$stage/qwen.sig" "$stage/tampered.sig"
  echo ' ' >>"$stage/tampered/config.json"
  certificate_signatures "$stage"
}

# Puts the staged files under $MODELS_DIR/models on every GPU node.
place_models() {
  local stage="$STATE/models"
  if aks_mode; then
    place_models_aks "$stage"
  elif gpu_mode; then
    sudo mkdir -p "$MODELS_DIR"
    sudo rm -rf "$MODELS_DIR/models"; sudo cp -r "$stage" "$MODELS_DIR/models"
    # The model server and the verifier run as non-root users.
    sudo chmod -R a+rX "$MODELS_DIR"
    if multinode; then
      sudo tar -C "$MODELS_DIR" -cf - models | agent_ssh "sudo mkdir -p $MODELS_DIR && sudo rm -rf $MODELS_DIR/models &&
        sudo tar -C $MODELS_DIR -xf - && sudo chmod -R a+rX $MODELS_DIR"
    fi
  else
    local node
    for node in $(gpu_nodes); do
      docker exec "$node" sh -c "rm -rf $MODELS_DIR && mkdir -p $MODELS_DIR"
      docker cp "$stage" "$node:$MODELS_DIR/models"
      docker exec "$node" chmod -R a+rX "$MODELS_DIR"
    done
  fi
}

# loader_pods: on every GPU node, a pod that can write its model directory. It uses the model
# server's image, which the node needs anyway.
loader_pods() { local node; for node in $(gpu_nodes); do loader_pod "$node"; done; }
loader_pod() { # loader_pod <node>
  kubectl apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: "loader-$1", namespace: default}
spec:
  nodeName: $1
  restartPolicy: Never
  containers:
  - name: loader
    image: $VLLM_IMAGE
    command: [sleep, "7200"]
    securityContext: {runAsUser: 0}
    volumeMounts: [{name: files, mountPath: /files}]
  volumes: [{name: files, hostPath: {path: $MODELS_DIR, type: DirectoryOrCreate}}]
EOF
}

# place_models_aks <stage dir>: puts the staged files on every GPU node through those pods. The
# weights are not sent: the pod downloads them itself, faster than from where this runs, and they
# must match the signatures.
place_models_aks() {
  local stage="$1" node
  loader_pods
  log "waiting for the model server's image on every GPU node"
  for node in $(gpu_nodes); do
    kubectl wait --for=condition=Ready "pod/loader-$node" --timeout=1800s >/dev/null ||
      die "the pod that loads the model files did not start on $node"
    load_node "$stage" "$node"
  done
}

load_node() { # load_node <stage dir> <node>
  local stage="$1" into=(kubectl exec -i "loader-$2" --)
  "${into[@]}" sh -c 'rm -rf /files/models && mkdir /files/models'
  tar -C "$stage" --exclude='*.safetensors' -cf - . | "${into[@]}" tar -C /files/models --no-same-owner -xf -
  local weights; weights="$(cd "$stage/qwen" && find . -maxdepth 1 -name '*.safetensors' -printf '%f\n')"
  # shellcheck disable=SC2086 # one argument per file
  "${into[@]}" python3 - "$HF_MODEL" $weights <<'EOF'
import shutil, sys, time, urllib.request
for name in sys.argv[2:]:
    for left in range(4, -1, -1):
        try:
            with urllib.request.urlopen(f"https://huggingface.co/{sys.argv[1]}/resolve/main/{name}", timeout=60) as r, \
                    open(f"/files/models/qwen/{name}", "wb") as f:
                shutil.copyfileobj(r, f, 1 << 22)
            break
        except OSError as e:
            if not left: raise
            print(f"{name}: {e}; trying again", file=sys.stderr); time.sleep(10)
    shutil.copy(f"/files/models/qwen/{name}", f"/files/models/tampered/{name}")
EOF
  # The model server and the verifier run as non-root users.
  "${into[@]}" chmod -R a+rX /files
  kubectl delete pod "loader-$2" --grace-period=1 >/dev/null
}

# Signatures made with a certificate, as `model_signing sign certificate` writes
# them: the same Qwen files signed by a signer under a test CA (qwen-cert.sig),
# and the public NVIDIA NGC model NGC_MODEL with the signature NVIDIA publishes
# for it (copied from the repo's test data), plus a tampered copy. The trusted
# roots, the test CA and NVIDIA's, go to $STATE/model-roots.pem.
NGC_MODEL="nvidia/tao/dashcamnet:pruned_onnx_v1.0.5"
NGC_FILES="labels.txt nvinfer_config.txt resnet18_dashcamnet_pruned.onnx resnet18_pruned_int8.txt"
certificate_signatures() { # certificate_signatures <stage dir>
  local stage="$1" ca="$STATE/signing-ca" signer="$STATE/signer" ngc_data="$REPO_ROOT/internal/modelverify/testdata/ngc"
  if [ ! -f "$signer.crt" ]; then
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 30 \
      -keyout "$ca.key" -out "$ca.crt" -subj "/CN=amphora-gpu-test-model-signing-ca" 2>/dev/null
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$signer.key" -out "$signer.csr" \
      -subj "/CN=$MODEL_SIGNER_CN" 2>/dev/null
    openssl x509 -req -in "$signer.csr" -CA "$ca.crt" -CAkey "$ca.key" -CAcreateserial -days 30 \
      -out "$signer.crt" -extfile <(echo "keyUsage=critical,digitalSignature") 2>/dev/null
  fi
  [ -f "$stage/qwen-cert.sig" ] ||
    "$VENV/bin/model_signing" sign certificate "$stage/qwen" --private_key "$signer.key" \
      --signing_certificate "$signer.crt" --certificate_chain "$ca.crt" --signature "$stage/qwen-cert.sig"
  cat "$ca.crt" "$ngc_data/nvidia-model-signing-root.pem" >"$STATE/model-roots.pem"

  if [ ! -d "$stage/ngc" ]; then
    local org team model f
    IFS=/ read -r org team model <<<"${NGC_MODEL%%:*}"
    log "downloading the NGC model $NGC_MODEL"
    rm -rf "$stage/ngc.part"; mkdir -p "$stage/ngc.part"
    for f in $NGC_FILES; do
      curl -fsSL --retry 3 -o "$stage/ngc.part/$f" \
        "https://api.ngc.nvidia.com/v2/models/org/$org/team/$team/$model/${NGC_MODEL#*:}/files?redirect=true&path=$f" ||
        die "could not download $f of $NGC_MODEL"
    done
    mv "$stage/ngc.part" "$stage/ngc"
  fi
  cp "$ngc_data/result.sigstore" "$stage/ngc.sig"
  rm -rf "$stage/ngc-tampered"; cp -R "$stage/ngc" "$stage/ngc-tampered"; cp "$stage/ngc.sig" "$stage/ngc-tampered.sig"
  echo ' ' >>"$stage/ngc-tampered/labels.txt"
}

pki() {
  mkdir -p "$PKI"; cd "$PKI"
  [ -f ca.key ] || {
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 30 \
      -keyout ca.key -out ca.crt -subj "/CN=amphora-gpu-test-ca" 2>/dev/null
    issue proxy "amphora-proxy" "subjectAltName=DNS:localhost,DNS:amphora-proxy.$SYSTEM_NS.svc,IP:127.0.0.1"
    issue team-a "$NS" "extendedKeyUsage=clientAuth"
  }
  cd - >/dev/null
  [ -f "$STATE/audit.key" ] || "$STATE/amphora-audit" keygen -out "$STATE/audit"
}

issue() { # issue <file> <CN> <extension>
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$1.key" -out "$1.csr" \
    -subj "/CN=$2" 2>/dev/null
  openssl x509 -req -in "$1.csr" -CA ca.crt -CAkey ca.key -CAcreateserial -days 30 -out "$1.crt" \
    -extfile <(echo "$3") 2>/dev/null
}

# --- in-cluster services ----------------------------------------------------

cert_manager() {
  kubectl apply -f "https://github.com/cert-manager/cert-manager/releases/download/$CERT_MANAGER_VERSION/cert-manager.yaml" >/dev/null
  kubectl wait -n cert-manager --for=condition=Available deployment --all --timeout=300s >/dev/null
}

minio() {
  local pass
  if [ ! -f "$STATE/minio.pass" ]; then head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n' >"$STATE/minio.pass"; fi
  pass="$(cat "$STATE/minio.pass")"
  kubectl create namespace amphora-audit --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  kubectl apply -n amphora-audit -f - >/dev/null <<EOF
apiVersion: v1
kind: Secret
metadata: {name: minio}
stringData: {MINIO_ROOT_USER: amphora, MINIO_ROOT_PASSWORD: "$pass"}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: minio}
spec:
  selector: {matchLabels: {app: minio}}
  template:
    metadata: {labels: {app: minio}}
    spec:
      # Its data is an emptyDir: on the first node, which c17 never removes.
      nodeSelector: {$ROLE_LABEL: first}
      containers:
      - name: minio
        image: $MINIO_IMAGE
        args: [server, /data]
        envFrom: [{secretRef: {name: minio}}]
        ports: [{containerPort: 9000}]
        readinessProbe: {httpGet: {path: /minio/health/ready, port: 9000}}
        volumeMounts: [{name: data, mountPath: /data}]
      volumes: [{name: data, emptyDir: {}}]
---
apiVersion: v1
kind: Service
metadata: {name: minio}
spec:
  selector: {app: minio}
  ports: [{port: 9000}]
EOF
  kubectl wait -n amphora-audit --for=condition=Available deployment/minio --timeout=300s >/dev/null
  kubectl port-forward -n amphora-audit svc/minio 19000:9000 >/dev/null 2>&1 &
  local pf=$!
  wait_for 30 curl -fsS http://127.0.0.1:19000/minio/health/ready || die "MinIO is not reachable"
  curl -sS -X PUT --aws-sigv4 "aws:amz:us-east-1:s3" --user "amphora:$pass" \
    -H "x-amz-bucket-object-lock-enabled: true" http://127.0.0.1:19000/amphora-audit >/dev/null
  kill "$pf"
}

# --- Amphora ----------------------------------------------------------------

amphora() {
  local pass; pass="$(cat "$STATE/minio.pass")"
  kubectl create namespace "$SYSTEM_NS" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  kubectl -n "$SYSTEM_NS" create configmap amphora-model-signing --from-file=model.pub="$STATE/model.pub" \
    --from-file=roots.pem="$STATE/model-roots.pem" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  kubectl -n "$SYSTEM_NS" create secret generic amphora-audit-key --from-file=audit.key="$STATE/audit.key" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  kubectl -n "$SYSTEM_NS" create secret generic amphora-audit-s3 --from-literal=AWS_ACCESS_KEY_ID=amphora \
    --from-literal=AWS_SECRET_ACCESS_KEY="$pass" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  kubectl -n "$SYSTEM_NS" create secret generic amphora-proxy-serving --from-file=tls.crt="$PKI/proxy.crt" \
    --from-file=tls.key="$PKI/proxy.key" --from-file=ca.crt="$PKI/ca.crt" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null

  local overlay="$REPO_ROOT/test/gpu/.overlay"
  rm -rf "$overlay"; mkdir -p "$overlay"
  local audit_args="--audit-signing-key=/etc/amphora/audit/audit.key --audit-s3-bucket=amphora-audit
    --audit-s3-endpoint=minio.amphora-audit.svc:9000 --audit-s3-region=us-east-1 --audit-s3-insecure"
  {
    echo "resources: [../../../config/samples/podtls]"
    echo "images:"
    echo "- {name: controller, newName: $(image manager | sed 's/:[^:]*$//'), newTag: $(image manager | sed 's/.*://')}"
    echo "- {name: proxy, newName: $(image proxy | sed 's/:[^:]*$//'), newTag: $(image proxy | sed 's/.*://')}"
    echo "patches:"
    echo "- target: {kind: Deployment, labelSelector: control-plane=controller-manager}"
    echo "  patch: |-"
    for a in "--pod-tls-sidecar-image=$(image podtls)" \
      "--model-signing-public-key=/etc/amphora/model-signing/model.pub" \
      "--model-signing-certificate-roots=/etc/amphora/model-signing/roots.pem" \
      "--model-verifier-image=$(image modelverify)" $audit_args; do
      printf '    - {op: add, path: /spec/template/spec/containers/0/args/-, value: "%s"}\n' "$a"
    done
    echo "- target: {kind: Deployment, labelSelector: app.kubernetes.io/component=proxy}"
    echo "  patch: |-"
    for a in -tls-cert=/etc/amphora/tls/tls.crt -tls-key=/etc/amphora/tls/tls.key \
      -tls-client-ca=/etc/amphora/tls/ca.crt $audit_args; do
      printf '    - {op: add, path: /spec/template/spec/containers/0/args/-, value: "%s"}\n' "$a"
    done
    echo "- path: manager.yaml"
    echo "- path: proxy.yaml"
  } >"$overlay/kustomization.yaml"
  # Strategic merge patches: these lists merge by name, so nothing the
  # shipped manifests mount is replaced.
  cat >"$overlay/manager.yaml" <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: controller-manager, namespace: system}
spec:
  template:
    spec:
      containers:
      - name: manager
        envFrom: [{secretRef: {name: amphora-audit-s3}}]
        volumeMounts:
        - {name: audit-key, mountPath: /etc/amphora/audit, readOnly: true}
        - {name: model-signing, mountPath: /etc/amphora/model-signing, readOnly: true}
      volumes:
      - {name: audit-key, secret: {secretName: amphora-audit-key}}
      - {name: model-signing, configMap: {name: amphora-model-signing}}
EOF
  cat >"$overlay/proxy.yaml" <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: proxy, namespace: system}
spec:
  template:
    spec:
      containers:
      - name: proxy
        envFrom: [{secretRef: {name: amphora-audit-s3}}]
        livenessProbe: {httpGet: {scheme: HTTPS}}
        readinessProbe: {httpGet: {scheme: HTTPS}}
        volumeMounts:
        - {name: audit-key, mountPath: /etc/amphora/audit, readOnly: true}
        - {name: serving-tls, mountPath: /etc/amphora/tls, readOnly: true}
      volumes:
      - {name: audit-key, secret: {secretName: amphora-audit-key}}
      - {name: serving-tls, secret: {secretName: amphora-proxy-serving}}
EOF
  kubectl kustomize "$overlay" >"$STATE/amphora.yaml"
  # On AKS as docs/install.md says: its admission plug-in may have changed the webhooks of an older release.
  local how=(); if aks_mode; then how=(--server-side --force-conflicts); fi
  kubectl apply "${how[@]}" -f "$STATE/amphora.yaml" >/dev/null
  # The same tag can name newly built images.
  if aks_mode && [ -z "$TAG" ]; then kubectl rollout restart -n "$SYSTEM_NS" deployment >/dev/null; fi
  local d
  for d in $(kubectl get deployments -n "$SYSTEM_NS" -o name); do
    kubectl rollout status -n "$SYSTEM_NS" "$d" --timeout=300s >/dev/null
  done
  kubectl wait -n "$SYSTEM_NS" --for=condition=Available deployment --all --timeout=300s >/dev/null
}

tenant() { # tenant <namespace>: serving certificate, ingress policy and the model store
  local ns="$1" pv="amphora-gpu-models-$1"
  kubectl create namespace "$ns" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  sed "s/NAMESPACE/$ns/g" "$REPO_ROOT/config/podtls/tenant/serving-certificate.yaml" | kubectl apply -n "$ns" -f - >/dev/null
  kubectl apply -n "$ns" -f "$REPO_ROOT/config/podtls/tenant/model-pod-ingress-tls.yaml" >/dev/null
  # The model files, read-only, at the same path on every GPU node.
  kubectl apply -f - >/dev/null <<EOF
apiVersion: v1
kind: PersistentVolume
metadata: {name: $pv}
spec:
  capacity: {storage: 50Gi}
  accessModes: [ReadOnlyMany]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: ""
  claimRef: {namespace: $ns, name: model-store}
  local: {path: $MODELS_DIR}
  nodeAffinity:
    required:
      nodeSelectorTerms:
      - matchExpressions: [{key: $ROLE_LABEL, operator: Exists}] # also right when nodes are added
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: model-store, namespace: $ns}
spec:
  accessModes: [ReadOnlyMany]
  storageClassName: ""
  volumeName: $pv
  resources: {requests: {storage: 50Gi}}
EOF
}

tenants() {
  tenant "$NS"
  if mig_mode; then tenant "$NS_B"; fi
  # Admission is served by the manager; wait until it answers.
  cat >"$STATE/admission-probe.yaml" <<EOF
apiVersion: amphora.amphora.sh/v1beta1
kind: ModelDeployment
metadata: {name: admission-probe, namespace: $NS}
spec: {image: "$(model_image)", tenancyClass: SingleTenant}
EOF
  wait_for 120 kubectl apply --dry-run=server -f "$STATE/admission-probe.yaml" ||
    die "the admission webhook does not answer"
}

main() {
  if [ "${1:-}" = prepare ]; then tools; stage_models; pki; log "prepared"; return; fi
  if [ "${1:-}" = amphora ]; then
    aks_mode || die "bootstrap.sh amphora is for the aks mode"
    check_context; aks_images; amphora; log "Amphora is installed from this checkout"; return
  fi
  case "$MODE" in
    gpu) cluster_gpu ;;
    aks) cluster_aks ;;
    kind) cluster_kind ;;
    *) die "AMPHORA_GPU_MODE is gpu, aks or kind, not $MODE" ;;
  esac
  check_context
  tools
  stage_models
  place_models
  pki
  cert_manager
  minio
  amphora
  tenants
  log "ready: run test/gpu/run.sh with the same AMPHORA_GPU_MODE"
}

main "$@"
