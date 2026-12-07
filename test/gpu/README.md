# Validation on a real GPU

Scripts that install Amphora on one NVIDIA GPU machine and check, with a real model server
(vLLM serving a small Qwen model), that it does what the docs say. The same scripts run on a local
kind cluster with the stub model server, to check the scripts themselves.

| Script | What it does |
|---|---|
| `bootstrap.sh` | From a fresh machine to a ready cluster: k3s, the NVIDIA GPU Operator (the GPU time-sliced into 4 shares), cert-manager, a MinIO server with an Object Lock bucket for the audit record, and Amphora with the TLS sidecar, client certificates at the proxy, signed model files and the audit record turned on. Downloads the model to the node and signs it. |
| `run.sh` | The checks below. Each prints PASS, FAIL or SKIP; results go to `results.tsv`, timings to `timings.tsv`. `run.sh c04_release` runs one check. |
| `collect.sh` | Resources, events, logs, `nvidia-smi -q`, results and the audit report in one tarball. |
| `aws.sh` | Rents one GPU machine on AWS EC2, runs the three scripts above on it, copies the evidence back and deletes everything it created (below). |

| Check | What it shows |
|---|---|
| `c01_gpu` | The node offers GPU shares and the `nvidia` RuntimeClass. |
| `c02_cold_create` | A stock vLLM image, configured only through `args`, `env` and `volumes`, passes the eval gate and answers through the proxy, on the GPU. |
| `c03_hijack` | A pause-pool pod takes a model by image swap and still sees the GPU. |
| `c04_release` | A version that answers wrongly is refused while the old one keeps serving; a good one replaces it. |
| `c05_rollout` | Under steady load, a new version gets 10%, then 50%, then all traffic, and the proxy counts its requests. |
| `c06_identity_and_streaming` | No client certificate gets 401, another tenant's model 403; the pod has the TLS sidecar; streamed answers arrive in chunks. |
| `c07_model_files` | Signed model files are verified and served; one changed byte is rejected. |
| `c08_residency` | Relabelling the node out of the allowed region stops the model; restoring it brings it back. |
| `c09_failures` | A model asking for more GPUs than exist, or given too little GPU memory, never goes live; the serving model is unaffected. |
| `c10_audit` | `amphora-audit verify` and `report` on the record the run produced. |

## On a GPU machine

Ubuntu 22.04 or 24.04, one NVIDIA GPU with 24 GB or more, root through sudo, Go (see `go.mod`) and
Python 3. Most GPU cloud images ship the driver; otherwise set `AMPHORA_DRIVER_PREINSTALLED=false`
and the GPU Operator installs it.

```bash
git clone https://github.com/amphoralabs/amphora && cd amphora
export AMPHORA_TAG=<tag of the images to test>     # optional: unset builds the images from this checkout
test/gpu/bootstrap.sh
test/gpu/run.sh
test/gpu/collect.sh
```

Without `AMPHORA_TAG` the Amphora images are built on the machine (Docker is installed if missing) and
imported into k3s; with it they are pulled from `ghcr.io/amphoralabs` unless `AMPHORA_REGISTRY` is set.

`c03_hijack` starts vLLM with no arguments (a running pool pod cannot gain them), so the server loads its
image's default model from Hugging Face (`Qwen/Qwen3-0.6B` for the pinned image); set
`AMPHORA_HIJACK_SERVED_NAME` if you change `AMPHORA_VLLM_IMAGE`.
Other settings (`AMPHORA_VLLM_IMAGE`, `AMPHORA_HF_MODEL`, `AMPHORA_GPU_OPERATOR_VERSION`,
`AMPHORA_K3S_VERSION`, ...) are at the top of `lib.sh` and `bootstrap.sh`.

## On AWS

`aws.sh` launches one `g6.2xlarge` (one NVIDIA L4, 24 GB) with plain Ubuntu 24.04; the GPU Operator
installs the driver. It uses the AWS CLI's credentials; `aws-policy.json` is the least access it needs
(it can only launch that instance type, and only change or delete what it tagged). Needs an on-demand
"G and VT instances" quota of at least 8 vCPUs in the region.

```bash
export AMPHORA_AWS_REGION=eu-central-1
test/gpu/aws.sh up       # checks credentials, quota and the launch request (dry run), then launches
test/gpu/aws.sh run      # ships the checked-out commit, runs the suite, copies evidence to bin/gpu-aws/evidence
test/gpu/aws.sh down     # terminates the machine, deletes its security group and key pair
test/gpu/aws.sh status   # anything still left
```

Only committed changes are shipped. SSH is open to the caller's address only. The machine powers itself
off after `AMPHORA_AWS_HOURS` (default 4), which deletes it and its disk even if `down` is never run;
the security group and key pair cost nothing but are left until `down`. `run` survives a dropped
connection: run it again to reattach.

## Dry run on kind

Needs Docker, Go and Python 3. Uses its own cluster (`amphora-gpu-dryrun`) and kubeconfig, and the
scripts refuse any other context.

```bash
export AMPHORA_GPU_MODE=kind AMPHORA_GPU_STATE=$PWD/bin/gpu-dryrun
test/gpu/bootstrap.sh && test/gpu/run.sh
kind delete cluster --name amphora-gpu-dryrun
```
