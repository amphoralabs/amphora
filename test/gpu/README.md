# Validation on a real GPU

Scripts that install Amphora on one or two NVIDIA GPU machines, with one GPU each or several, or on a small Azure Kubernetes Service cluster, and check, with a real model server
(vLLM serving a small Qwen model), that it does what the docs say. The same scripts run on a local
kind cluster with the stub model server, to check the scripts themselves.

| Script | What it does |
|---|---|
| `bootstrap.sh` | From a fresh machine to a ready cluster: k3s, the NVIDIA GPU Operator (each GPU time-sliced into 4 shares), cert-manager, a MinIO server with an Object Lock bucket for the audit record, and Amphora with the TLS sidecar, client certificates at the proxy, signed model files and the audit record turned on. Downloads the model to the node and signs it with a key and with a certificate, and downloads the NGC model `c07` checks. |
| `run.sh` | The checks below. Each prints PASS, FAIL or SKIP; results go to `results.tsv`, timings to `timings.tsv`. `run.sh c04_release` runs one check. |
| `collect.sh` | Resources, events, logs, `nvidia-smi -q`, results and the audit report in one tarball. |
| `aws.sh` | Rents one GPU machine (or two) on AWS EC2, runs the three scripts above on it, copies the evidence back and deletes everything it created (below). |
| `azure.sh` | The same on Azure, for A100 machines, with or without MIG (below). |
| `aks.sh` | Rents a small Azure Kubernetes Service cluster with one A100 node, runs the scripts against it from this machine and deletes everything it created (below). |
| `mig-host.sh` | Run by `azure.sh up` and `aws.sh up` for a MIG run: installs the NVIDIA driver if there is none and turns MIG mode on, on every GPU, restarting the VM as needed. `azure.sh up` runs it without MIG too, for the driver only. |

| Check | What it shows |
|---|---|
| `c01_gpu` | The node offers GPU shares and the `nvidia` RuntimeClass. |
| `c02_cold_create` | A stock vLLM image, configured only through `args`, `env` and `volumes`, passes the eval gate and answers through the proxy, on the GPU. |
| `c03_hijack` | A pause-pool pod takes a model by image swap and still sees the GPU. |
| `c04_release` | A version that answers wrongly is refused while the old one keeps serving; a good one replaces it. |
| `c05_rollout` | Under steady load, a new version gets 10%, then 50%, then all traffic, and the proxy counts its requests. |
| `c06_identity_and_streaming` | No client certificate gets 401, another tenant's model 403; the pod has the TLS sidecar; streamed answers arrive in chunks. |
| `c07_model_files` | Model files signed with a key, and the same files signed with a certificate from a test CA, are verified and served. NVIDIA's published signature over a public NGC model (`nvidia/tao/dashcamnet:pruned_onnx_v1.0.5`, downloaded by `bootstrap.sh`) verifies against NVIDIA's root and names NVIDIA's signer; vLLM cannot serve that ONNX model, so it is only verified. A copy of either with one changed byte is rejected. |
| `c08_residency` | Relabelling the node out of the allowed region stops the model; restoring it brings it back. On AKS, which refuses to change that label: a model allowed only in another region gets no pod, and serves once its region is allowed. |
| `c09_failures` | A model asking for more GPUs than exist, or given too little GPU memory, never goes live; the serving model is unaffected. |
| `c15_pod_gate` | A plain vLLM Deployment Amphora does not run, in a namespace labelled for the pod gate, loads its signed model files with vLLM's streaming loader (`--load-format runai_streamer`): the gate adds the verification step and the region rule, and the server answers. A copy with one changed file never starts; a pod pointing the server at `s3://` is refused. Image signing is not turned on in this suite. Runs before `c10_audit`, so its decisions are in the record. |
| `c10_audit` | `amphora-audit verify` and `report` on the record the run produced. |
| `c11_mig_slices` | MIG mode is on and the node offers at least two `nvidia.com/mig-1g.10gb` slices. |
| `c12_mig_tenants` | Two tenants (`team-a`, `team-b`) each serve a `RegulatedMultiTenant` model on a slice; inside each pod `nvidia-smi` sees exactly one MIG device, and not the same one. |
| `c13_mig_tenancy_rules` | A `TrustedMultiTenant` model is not placed beside the regulated ones; a `RegulatedMultiTenant` model without `gpuFraction` is refused at admission. |
| `c14_mig_release` | A new version of a regulated model is rolled out gradually onto its own slice and answers through the proxy. |
| `c16_nodes_spread` | With two GPU nodes: two `SingleTenant` models, each given a GPU of its own, are placed on both nodes and each answers through the proxy. |
| `c17_node_loss` | With two GPU nodes: the second node is lost (its kubelet stopped and its Node deleted); a model that ran there is placed on the first node and answers. The node then joins again. |
| `c18_nodes_residency` | With two GPU nodes: a model allowed only in a second region runs on the node in that region and, when the two nodes' regions are swapped, moves to the other node. |
| `c19_mig_nodes_full` | With MIG and two GPU nodes: one more `RegulatedMultiTenant` model than a node has slices, from two tenants. All serve, none is stuck on the full node, and each pod sees one MIG device of its own. |
| `c20_mig_node_loss` | With MIG and two GPU nodes: the second node is lost; a regulated model that ran there gets a slice on the first node and answers, while the other tenant's model there keeps running. The node then joins again, offers its slices and serves a regulated model. |
| `c21_gpus_apart` | With several GPUs in the node: as many models as GPUs, one each, all answer, and each sees exactly one GPU. Without time-slicing, the GPUs are all different, and one more model waits, with the reason in its status, until a GPU is free. |
| `c22_gpus_together` | With several GPUs, not time-sliced: one model spread over two GPUs (vLLM's `--tensor-parallel-size 2`) sees both, holds memory on both and answers; a model asking for more GPUs than the node has waits. |
| `c23_gpus_single_tenant` | With several GPUs: a `SingleTenant` model on one GPU keeps the whole node; another model waits although a GPU is free, and serves once the first has gone. |
| `c24_gpus_too_small` | With several GPUs: a model that fits their memory together but no single one is not placed (the node is relabelled to have small GPUs); with the real memory back it serves. |
| `c25_gpus_mig_slices` | With MIG on several GPUs: one more `RegulatedMultiTenant` model than one GPU has slices, from two tenants. All serve, each on a slice of its own, on at least two GPUs together. |
| `c26_three_nodes_spread` | With three GPU nodes: three `SingleTenant` models each get a node of their own and answer; a fourth waits, with the reason in its status, and serves on the node that is freed. |
| `c27_three_nodes_drain` | With three GPU nodes, two of them in a second region: the node a model runs on is drained (`kubectl drain`); the model starts on the other node of its region, not on the free one outside it. On AKS, where regions are fixed: another model takes one of the nodes, and the drained model starts on the only free one. |
| `c28_three_nodes_power_loss` | The same two regions: the machine a model runs on is switched off without telling Kubernetes; once Kubernetes gives its pods up, the model serves on the other node of its region. The machine comes back and serves again. On AKS the regions are replaced as in `c27`. |

`c16`-`c18` run with `AMPHORA_GPU_NODES=2` and `c26`-`c28` with `AMPHORA_GPU_NODES=3` (on AKS or kind only, without MIG); otherwise SKIP.
`c11`-`c14` run with `AMPHORA_GPU_MIG=true` (otherwise SKIP); `c19` and `c20` need both settings. In MIG mode the GPU is split into
`AMPHORA_GPU_MIG_PROFILE` slices (default `1g.10gb`, for an 80 GB A100 or H100; `1g.24gb-me` for an
RTX PRO 6000) with the GPU Operator's
mixed strategy, and every model asks for one slice instead of a time-sliced share.

`c21`-`c25` run on one node with several GPUs (otherwise SKIP). How the
GPUs are shared decides which: `AMPHORA_GPU_SHARES=1` gives each model a whole GPU (`c21`-`c24`), the default of
4 time-slices them (`c21`, `c23`, `c24`), and `AMPHORA_GPU_MIG=true` splits them (`c25`).

## Last result

On one NVIDIA L4 (AWS `g6.2xlarge`) with Ubuntu 24.04, k3s v1.34.13+k3s1, GPU Operator v26.7.3
(driver 595.91.07), vLLM v0.34.0 and `Qwen/Qwen2.5-0.5B-Instruct`: `c01`-`c10` and `c15` all PASS in
one run (2026-12-17, `main` at `ed7c704`), including `c07` with certificate-signed files and NVIDIA's
signature over the NGC model. A model took about 50 s from pod start to serving.

On one NVIDIA RTX PRO 6000 Blackwell Server Edition (AWS `g7e.2xlarge`), MIG mode with four
`1g.24gb-me` slices, host driver 595.112.07 and otherwise the same versions: `c01`-`c14` all PASS in
one run.

On two AWS `g6.xlarge` machines (one NVIDIA L4 each, a k3s server and an agent) with the same versions:
`c01`-`c10`, `c15` and the two-node checks `c16`-`c18` all PASS in one run (2026-12-19).

On one NVIDIA A100 80 GB (Azure `Standard_NC24ads_A100_v4`), MIG mode with seven `1g.10gb` slices, host
driver 595.112.13 and otherwise the same versions: `c01`-`c15` all PASS in one run (2026-12-29, `main` at
`0930a08`).

On two of these A100 machines (a k3s server and an agent) with the same versions: `c01`-`c20` PASS (2026-12-30, `main` at
`af99769`), `c03` after the cluster's datastore was moved to a faster disk.

On one machine with two A100 (Azure `Standard_NC48ads_A100_v4`) with the same versions (2026-12-31, `main` at `8fe9834`): with
whole GPUs `c01`-`c10`, `c15` and `c21`-`c24`, time-sliced `c21`, `c23` and `c24`, with MIG `c02`, `c10`-`c14` and `c25`, all PASS.

On Azure Kubernetes Service 1.36 (2027-01-01, v0.1.0-beta.2 images, time-sliced): `c01`-`c10` and `c15` PASS with one A100 node, `c26`-`c28`
and `c10` with three.
On 2027-01-02, with images built from `main`, on one A100 node: `c01`-`c10` and `c15` PASS time-sliced, and with `c11`-`c14` on MIG slices.

Versions, timings and a sample audit report: [docs/gpu-validation.md](../../docs/gpu-validation.md).

## On a GPU machine

Ubuntu 22.04 or 24.04, an NVIDIA GPU with 24 GB or more, root through sudo, Go (see `go.mod`) and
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
off `AMPHORA_AWS_HOURS` (default 4) after its first boot, also across restarts, which deletes it and its
disk even if `down` is never run; the security group and key pair cost nothing but are left until
`down`. `run` survives a dropped connection: run it again to reattach.

For a MIG run use a MIG-capable type, for example `g7e.2xlarge` (one RTX PRO 6000, 96 GB; 8 vCPUs, so
the same quota). `up` then installs Ubuntu's NVIDIA server driver and turns MIG mode on before the
cluster exists, restarting the machine from inside, and fails at once if MIG cannot be enabled. It
prints the GPU's MIG profiles (`nvidia-smi mig -lgip`) when MIG is on.

```bash
export AMPHORA_AWS_REGION=eu-central-1 AMPHORA_AWS_INSTANCE_TYPE=g7e.2xlarge
export AMPHORA_GPU_MIG=true AMPHORA_GPU_MIG_PROFILE=1g.24gb-me
test/gpu/aws.sh up && test/gpu/aws.sh run; test/gpu/aws.sh down
```

For two GPU machines set `AMPHORA_GPU_NODES=2`, for example with two `g6.xlarge` (one L4 and 4 vCPUs
each, so both fit an 8-vCPU quota). `up` launches the second machine in the first one's zone if it can,
and lets the two reach each other on every port. `run` gives the first machine a key of the test's own for
SSH to the second, which joins the cluster as a k3s agent and gets the same GPU sharing, labels, Amphora
images and model files. `aws.sh` does not combine two machines with MIG.

```bash
export AMPHORA_AWS_REGION=eu-central-1 AMPHORA_AWS_INSTANCE_TYPE=g6.xlarge AMPHORA_GPU_NODES=2
test/gpu/aws.sh up && test/gpu/aws.sh run; test/gpu/aws.sh down
```

## On Azure (A100)

`azure.sh` creates one `Standard_NC24ads_A100_v4` (one A100 80 GB) with Ubuntu 24.04 in its own resource
group (`AMPHORA_AZURE_GROUP`, default `amphora-gpu-test`). `up` installs Ubuntu's NVIDIA
server driver; with `AMPHORA_GPU_MIG=true` it also turns MIG mode on before the cluster exists, and fails at
once if the VM cannot enable MIG. It uses the Azure CLI's login; a login with Contributor on that resource group
only is enough (the quota check then needs read access to the subscription, or is skipped). Needs a
"Standard NCADS_A100_v4 Family" quota of at least 24 vCPUs in the region.

```bash
export AMPHORA_AZURE_REGION=<region> AMPHORA_GPU_MIG=true
test/gpu/azure.sh up       # checks the size, quota and login, creates the VM, turns MIG on
test/gpu/azure.sh run      # ships the checked-out commit, runs the suite, copies evidence to bin/gpu-azure/evidence
test/gpu/azure.sh down     # deletes the resource group and everything in it
test/gpu/azure.sh status   # anything still left
```

The cluster's datastore goes on the VM's local NVMe disk (`AMPHORA_GPU_FAST_DISK`, default `/dev/nvme0n1`): on
the system disk etcd's writes took seconds in one run, and k3s restarted.

A shutdown from inside an Azure VM does not stop its billing, so instead Azure's auto-shutdown
deallocates the VM `AMPHORA_AZURE_HOURS` (default 4) after `up`; only the disk is left until `down`.
If a region has no capacity (`AllocationFailed`), run `down`, then `up` again with `AMPHORA_AZURE_ZONE=1`, `2` or
`3` to ask one availability zone. The VM is created with Trusted Launch and Secure Boot off, so the driver loads; set
`AMPHORA_AZURE_SECURITY_TYPE=Standard` where the size does not support Trusted Launch.

For two VMs set `AMPHORA_GPU_NODES=2` (quota: 48 vCPUs of that family). Both are in one virtual network, each
has its own auto-shutdown, and `run` joins the second to the first's cluster as on AWS.

For two GPUs in one VM set `AMPHORA_AZURE_VM_SIZE=Standard_NC48ads_A100_v4` (quota: 48 vCPUs of that family).
`again` runs the suite, or the checks named, once more on the same VM with other settings, so one VM covers all three ways of sharing
its GPUs. Turn MIG on last: the scripts do not turn it off again.

```bash
export AMPHORA_AZURE_REGION=<region> AMPHORA_AZURE_VM_SIZE=Standard_NC48ads_A100_v4
test/gpu/azure.sh up
AMPHORA_GPU_SHARES=1 test/gpu/azure.sh run     # whole GPUs
test/gpu/azure.sh again c21_gpus_apart c23_gpus_single_tenant c24_gpus_too_small   # time-sliced
AMPHORA_GPU_MIG=true test/gpu/azure.sh again   # MIG slices
test/gpu/azure.sh down
```

## On AKS (A100)

`aks.sh` creates an Azure Kubernetes Service cluster in its own resource group (`AMPHORA_AKS_GROUP`, default `amphora-gpu-aks`): one
`Standard_D4s_v7` for everything but the models, and one `Standard_NC24ads_A100_v4` on which the GPU Operator installs the driver.
The scripts run on your machine, which needs `az`, `kubectl`, Docker, Go and Python 3. The login must be able to create a role
assignment on that group (Owner), for the timer below. Needs a "Standard NCADS_A100_v4 Family" quota of 24 vCPUs and a
"Standard Dsv7 Family" quota of 4 in the region.

```bash
export AMPHORA_AZURE_REGION=<region>
export AMPHORA_TAG=<tag of the images to test>     # optional: unset builds the images from this checkout
test/gpu/aks.sh up       # checks sizes, quota and login, arms the timer, creates the cluster
test/gpu/aks.sh run      # bootstrap.sh, run.sh and collect.sh; evidence in bin/gpu-aks
test/gpu/aks.sh down     # deletes the resource group and everything in it
test/gpu/aks.sh status   # anything still left
```

AKS has no auto-shutdown. Instead a small container in the same resource group deletes the group `AMPHORA_AZURE_HOURS` (default 4)
after `up`, even if your machine is off. `up` creates the cluster only after that container has signed in and seen the group.
If the region has no A100 free, `up` tries the availability zones in turn (`AMPHORA_AKS_GPU_ZONES`).

Without `AMPHORA_TAG` the Amphora images are built on your machine (Docker) from this checkout and loaded onto the nodes; nothing is
pushed to a registry. The manifests always come from this checkout.

With `AMPHORA_GPU_MIG=true`, `run` has the GPU Operator turn MIG mode on, which restarts the GPU node if the change needs it. It also works on a cluster that
ran without MIG; turn it on last, as the scripts do not turn it off again. It [has run](../../docs/gpu-validation.md#second-aks-run-2027-01-02) on one A100 node:

```bash
AMPHORA_GPU_MIG=true test/gpu/aks.sh run
```

`grow` adds two more GPU nodes to the running cluster (quota: 72 vCPUs of the A100 family in all):

```bash
test/gpu/aks.sh grow
AMPHORA_GPU_NODES=3 test/gpu/aks.sh run c26_three_nodes_spread c27_three_nodes_drain c28_three_nodes_power_loss c10_audit
```

`c28` powers a VM off with `az vmss stop --skip-shutdown` and starts it again; it stays allocated, and billed, in between.

## Dry run on kind

Needs Docker, Go and Python 3. Uses its own cluster (`amphora-gpu-dryrun`) and kubeconfig, and the
scripts refuse any other context.

```bash
export AMPHORA_GPU_MODE=kind AMPHORA_GPU_STATE=$PWD/bin/gpu-dryrun
test/gpu/bootstrap.sh && test/gpu/run.sh
kind delete cluster --name amphora-gpu-dryrun
```

With `AMPHORA_GPU_NODES=2` the kind cluster has a second node (`kind-two-nodes.yaml`), and `c17` stops
its container. With `AMPHORA_GPU_NODES=3` it has three (`kind-three-nodes.yaml`), and `c28` freezes one. With `AMPHORA_GPU_MIG=true` each node is labelled MIG-capable and advertises 7 slices as a plain
Kubernetes resource, so `c12`-`c14`, `c19` and `c20` check placement, admission, a full node and release with the stub model; `c11` and the `nvidia-smi` parts need a GPU.

`AMPHORA_GPU_KIND_GPUS=2` lets each node stand in for a machine with two GPUs: it gets the label NVIDIA's feature
discovery sets and advertises `nvidia.com/gpu` (or 14 slices with MIG) as a plain resource, which the kubelet counts, so `c21`-`c25`
check placement, waiting and the reasons given. Which GPU a pod really gets needs a GPU.
