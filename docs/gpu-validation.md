# Validation on a real GPU

What has been checked on real GPU hardware, with what, and what has not. The checks are the
[GPU validation suite](../test/gpu/README.md) in this repository; anyone can rerun it on their own GPU
machine.

## Scope

| | Validated | Not validated |
|---|---|---|
| GPU | one NVIDIA L4 (24 GB), time-sliced into 4 shares; one NVIDIA RTX PRO 6000 (96 GB), split into 4 MIG slices; one NVIDIA A100 (80 GB) per node, split into 7 MIG slices; two NVIDIA A100 (80 GB) in one node: whole, time-sliced into 4 shares each, and split into 7 MIG slices each | other GPU models, more than two GPUs per node, several nodes with several GPUs each. The H100 is split into slices the same way as the A100, but Amphora has not been run on one. |
| Cluster | single-node k3s; two-node k3s (server and agent, one L4 or one A100 each); Azure Kubernetes Service with one A100 node, time-sliced and with MIG, and with three, time-sliced; outside the suite, OpenShift 4.22 with one A100 node, time-sliced and with MIG | more than three GPU nodes, MIG on several nodes of a managed service, other managed Kubernetes services, the suite itself on OpenShift |
| Model server | vLLM v0.34.0, run by Amphora and as a plain Deployment behind the pod gate; outside the suite, SGLang v1.0.1 (one model on the A100) | other servers (TGI, Triton, KServe) |
| Model | `Qwen/Qwen2.5-0.5B-Instruct` (and `Qwen/Qwen3-0.6B` for `c03`); outside the suite, `Qwen/Qwen2.5-7B-Instruct`, `Qwen/Qwen2.5-14B-Instruct` and `HuggingFaceTB/SmolLM2-1.7B-Instruct` on the A100, and `Qwen/Qwen2.5-1.5B-Instruct` and `Qwen/Qwen2.5-72B-Instruct` on the machine with two; NVIDIA's NGC model `nvidia/tao/dashcamnet:pruned_onnx_v1.0.5`, signature verification only (`c07`) | larger models |
| Amphora's checks | the [suite's checks](../test/gpu/README.md); outside the suite, the block on outbound traffic (AKS and OpenShift), container image signatures made with a key, OpenID Connect tokens, gateway mode with Istio and with agentgateway, an upgrade and two hours of traffic with releases (all AKS except Istio), and the audit record in Azure Blob Storage | among others: keyless image and model signatures |

The MIG checks (`c11`-`c14`) ran on the RTX PRO 6000 ([MIG run](#mig-run-2026-12-13)) and on the A100
([A100 run](#a100-mig-run-2026-12-29)). `c01`-`c20`, with the MIG checks for two nodes (`c19`, `c20`), ran on two A100
machines ([two-node A100 run](#two-node-a100-mig-run-2026-12-30)). The checks for several GPUs in one node (`c21`-`c25`) ran on
a machine with two A100 ([two-GPU run](#two-gpu-a100-run-2026-12-31)). The checks for three nodes (`c26`-`c28`) ran on
Azure Kubernetes Service ([AKS run](#aks-run-2027-01-01)), and the MIG checks ran there a day later
([second AKS run](#second-aks-run-2027-01-02)). On OpenShift a shorter set of checks ran instead of the suite
([OpenShift run](#openshift-run-2027-01-01)).

## Environment

| Component | Version |
|---|---|
| Machine | AWS `g6.2xlarge` (1x NVIDIA L4 24 GB, 8 vCPUs), `eu-central-1` |
| OS | Ubuntu 24.04.5 LTS, kernel 7.0.0-1021-aws |
| Kubernetes | k3s v1.34.13+k3s1 (SQLite datastore) |
| NVIDIA GPU Operator | v26.7.3 (driver 595.91.07, CUDA 13.2), time-slicing with 4 replicas |
| cert-manager | v1.21.3 |
| Audit record store | MinIO with an Object Lock bucket |
| Amphora | `main` at `66f2c35`, images built from that commit |

Amphora was installed from `config/samples/podtls` with the TLS sidecar, client certificates at the
proxy, signed model files and the audit record turned on.

## Results (2026-12-08)

| Check | Result | What was shown |
|---|---|---|
| `c01_gpu` | PASS | The node offers 4 `nvidia.com/gpu` shares and the `nvidia` RuntimeClass. |
| `c02_cold_create` | PASS | A stock vLLM image, configured only through `args`, `env` and `volumes`, passed the eval gate (canaries) and answered through the proxy. |
| `c03_hijack` | PASS | A pause-pool pod took the model by image swap and passed the eval gate on the GPU. |
| `c04_release` | PASS | A version that answered wrongly was refused while the old one kept serving; a good version then replaced it. |
| `c05_rollout` | PASS | Under steady load the new version got 10%, then 50%, then all traffic. |
| `c06_identity_and_streaming` | PASS | No client certificate: 401. Another tenant's model: 403. The pod had the TLS sidecar; streamed answers arrived in chunks. |
| `c07_model_files` | PASS | Signed model files were verified and served; a copy with one changed byte was refused (`ModelFilesRefused`). |
| `c08_residency` | PASS | Relabelling the node out of the allowed region stopped the model (`Pending`); restoring the label brought it back to `Serving`. |
| `c09_failures` | PASS | A model asking for 64 GPUs stayed `Pending`; one given too little GPU memory never went live; the serving model was unaffected. |
| `c10_audit` | PASS | `amphora-audit verify` found every chain intact; `amphora-audit report` produced the report below. |

`c02`, `c04`, `c05` and `c06` passed in a second run on the same machine and commit. In the first run
the k3s server itself restarted (its SQLite datastore failed a commit) and closed the port-forwards these
four checks use to reach the proxy; Amphora's pods kept running. The suite now re-opens dropped
port-forwards and saves k3s restarts with the evidence.

## Measurements

Single runs on the machine above, in seconds. They describe this setup, not a benchmark.

| What | Time |
|---|---|
| New serving pod to `Serving` (vLLM start, model load, eval gate), image already on the node | 49-56 s |
| The same, first pod on a fresh node (includes pulling the 10 GB vLLM image) | about 8 min |
| Pause-pool pod to `Serving` after the image swap (vLLM downloads its default model at start) | 100 s |
| Signed model files: verification plus start to `Serving` | 53 s |
| Release: new version created, checked and switched to | 51 s |
| Node back in its allowed region to `Serving` | 50 s |

The latency the proxy adds is measured separately: see [proxy overhead](benchmarks.md#proxy-overhead).

## Sample audit report

An excerpt of the report `amphora-audit report` produced from the record of this run:

```markdown
## Record verification

**Verified.** Every chain is intact: each entry links to the one before it, every segment is signed
by a trusted key, and no segment is missing.

## Model deployments

| Deployment | Versions promoted | Versions stopped | Approvals |
|---|---|---|---|
| team-a/hijack | 1 | 0 | 0 |
| team-a/llm | 4 | 4 | 0 |
| team-a/nofit | 0 | 0 | 0 |
| team-a/signed | 1 | 0 | 0 |
| team-a/tampered | 0 | 2 | 0 |
| team-a/toobig | 0 | 0 | 0 |

### team-a/hijack

| Time | Decision | Version | Details |
|---|---|---|---|
| 2026-12-08T16:20:39Z | phase | generation 1 `vllm/vllm-openai:v0.34.0` | -> Warming |
| 2026-12-08T16:22:18Z | promoted | generation 1 `vllm/vllm-openai:v0.34.0` | pod gpu-pool-pause-2gw9d took traffic; quality: CanaryPassed |
```

## Problems found on the GPU

The first run found one product bug and some script bugs, all fixed before the run above:

- The `number` canary matcher refused `4,` as an answer to a number question (it only ignored a
  trailing `.`), so the eval gate failed closed and paused the deployment. It now ignores trailing
  punctuation ([#75](https://github.com/amphoralabs/amphora/pull/75)).
- The setup scripts missed an `apt-get update`, passed several `--exclude` patterns wrongly to the
  Hugging Face downloader, and reported a failed suite as success ([#74](https://github.com/amphoralabs/amphora/pull/74)).

## MIG run (2026-12-13)

| Component | Version |
|---|---|
| Machine | AWS `g7e.2xlarge` (1x NVIDIA RTX PRO 6000 Blackwell Server Edition 96 GB, 8 vCPUs), `eu-central-1` |
| OS | Ubuntu 24.04.5 LTS, kernel 7.0.0-1021-aws |
| NVIDIA driver | 595.112.07 on the host (Ubuntu's open server driver), MIG mode on |
| GPU partitioning | GPU Operator v26.7.3 MIG Manager, mixed strategy, layout `all-1g.24gb-me` (4 slices) |
| Kubernetes, vLLM, model, cert-manager, audit store | as above |
| Amphora | `main` at `7907db0`, images built from that commit |

Every model asked for one slice (`gpuFraction: 1g.24gb-me`, resource `nvidia.com/mig-1g.24gb-me: 1`)
instead of a time-sliced share. All fourteen checks passed in one run; `c01`-`c10` showed the same as
on the L4. The MIG checks:

| Check | Result | What was shown |
|---|---|---|
| `c11_mig_slices` | PASS | MIG mode on; the node offers 4 `nvidia.com/mig-1g.24gb-me` slices. |
| `c12_mig_tenants` | PASS | Two tenants each serve a `RegulatedMultiTenant` model; inside each pod `nvidia-smi` lists exactly one MIG device, and not the same one. |
| `c13_mig_tenancy_rules` | PASS | A `TrustedMultiTenant` model stayed `Pending` rather than sharing the node with the regulated ones; a `RegulatedMultiTenant` model without a MIG `gpuFraction` was refused at admission. |
| `c14_mig_release` | PASS | A new version of a regulated model was rolled out gradually onto its own slice, answered through the proxy, and the old version was removed. |

Timings on this machine (single runs, image already on the node): new serving pod to `Serving` about
98-102 s, signed model files to `Serving` 101 s, release switch 100 s, regulated release switch 126 s.

The run found one script bug: the driver step did not recognise Ubuntu's open driver package, which this
GPU needs ([#95](https://github.com/amphoralabs/amphora/pull/95)); that step was finished by hand. It also
needed `gpuFraction` to accept suffixed MIG profile names such as `1g.24gb-me`, the only 24 GB slices
this GPU offers ([#93](https://github.com/amphoralabs/amphora/pull/93)).

## L4 run with the pod gate check (2026-12-16)

The same L4 machine type and versions as the first run, with `main` at `712fbd9` (images built from that
commit), now including `c15_pod_gate`. `c01`-`c10` and `c15` passed; `c11`-`c14` were skipped (not a MIG
run).

| Check | Result | What was shown |
|---|---|---|
| `c15_pod_gate` | PASS | A plain vLLM Deployment that Amphora does not run, in a namespace labelled for the pod gate, loaded its signed model files with vLLM's streaming loader (`--load-format runai_streamer`) from the verified mount, was pinned to its allowed region and answered. A copy with one changed file never started; a pod pointing the server at `s3://` was refused. |

As in the first L4 run, the k3s server restarted during the run (its SQLite datastore failed a commit)
and the suite lost the port-forwards it uses to reach the proxy, so `c02`, `c04`, `c05` and `c06` failed
in the first run and passed in a second run on the same machine and commit. Amphora's pods kept running.

Timings (single runs, image already on the node): new serving pod to `Serving` 47-55 s, pause-pool pod
after the image swap 94 s, signed model files 50 s, node back in its allowed region 47 s, gated vLLM
Deployment to ready 54 s.

## L4 run with certificate-signed model files (2026-12-17)

The same L4 machine type and versions, with `main` at `ed7c704` (images built from that commit). k3s now
runs with its embedded etcd datastore instead of SQLite. `c01`-`c10` and `c15` all passed in one run;
`c11`-`c14` were skipped (not a MIG run). The k3s server did not restart during the checks, and the suite
did not have to re-open a port-forward.

`c07_model_files` now covers model files signed with a certificate as well as with a key:

| Check | Result | What was shown |
|---|---|---|
| `c07_model_files` | PASS | Files signed with a key were verified and served. The same files signed with a certificate from a test CA (`model_signing sign certificate`) were verified and served, and `ModelFilesVerified` and the audit record named the signer (`certificate CN=amphora-gpu-test-model-signer`). NVIDIA's published signature over the NGC model `nvidia/tao/dashcamnet:pruned_onnx_v1.0.5` verified against NVIDIA's model signing root, signed by `certificate CN=NVIDIA Model Signing Issuer NGC 001,O=NVIDIA` (vLLM cannot serve that ONNX model, so it was only verified). A copy of either with one changed byte was refused (`ModelFilesRefused`). |

Timings (single runs, image already on the node): new serving pod to `Serving` 47-56 s, pause-pool pod
after the image swap 99 s, release switch 48 s, key-signed model files 49 s, certificate-signed model
files 46 s, node back in its allowed region 47 s, gated vLLM Deployment to ready 54 s.

## Two-node run (2026-12-19)

| Component | Version |
|---|---|
| Machines | two AWS `g6.xlarge` (1x NVIDIA L4 24 GB, 4 vCPUs each), `eu-central-1`, one k3s server and one k3s agent |
| OS, Kubernetes, GPU Operator, vLLM, model, cert-manager, audit store | as in the [certificate run](#l4-run-with-certificate-signed-model-files-2026-12-17) (driver 595.91.07) |
| Amphora | `main` at `639e5a0` ([#154](https://github.com/amphoralabs/amphora/pull/154), the setup fix), run from its branch commit `9edea96` (the same files), images built from it |

Each L4 was time-sliced into 4 shares. `c01`-`c10` and `c15` passed as on one machine, and so did the
two-node checks:

| Check | Result | What was shown |
|---|---|---|
| `c16_nodes_spread` | PASS | Two `SingleTenant` models, each given a GPU of its own, ran on different nodes and both answered through the proxy. |
| `c17_node_loss` | PASS | The k3s agent on the node serving one of them was stopped and its Node deleted; the model was placed on the other node and answered through the proxy. The node then joined again. |
| `c18_nodes_residency` | PASS | A model allowed only in a second region ran on the node labelled with that region; after the two nodes' regions were swapped it served on the other node. |

Timings (single runs, image already on the nodes; the first start on a node, with the image pull on 4
vCPUs, took 441 s): new serving pod to `Serving` 49-53 s; a model on a
lost node `Serving` on the other node 94 s after the Node was deleted; the residency move 48 s.

The first attempt stopped in setup: the script labelled the k3s node before it had registered
([#154](https://github.com/amphoralabs/amphora/pull/154)).

## A100 MIG run (2026-12-29)

| Component | Version |
|---|---|
| Machine | Azure `Standard_NC24ads_A100_v4` (1x NVIDIA A100 80 GB, 24 vCPUs), `southcentralus` |
| OS | Ubuntu 24.04.5 LTS, kernel 7.0.0-1027-azure |
| NVIDIA driver | 595.112.13 on the host (Ubuntu's server driver), MIG mode on |
| GPU partitioning | GPU Operator v26.7.3 MIG Manager, mixed strategy, layout `all-1g.10gb` (7 slices) |
| Kubernetes, vLLM, model, cert-manager | k3s v1.34.13+k3s1 with embedded etcd; the rest as above |
| Amphora | `main` at `0930a08`, images built from that commit |

`c01`-`c15` all passed in one run; the two-node checks were skipped (one node). The MIG checks:

| Check | Result | What was shown |
|---|---|---|
| `c11_mig_slices` | PASS | MIG mode on; the node offers 7 `nvidia.com/mig-1g.10gb` slices. |
| `c12_mig_tenants` | PASS | Two tenants each serve a `RegulatedMultiTenant` model; each pod sees only its own MIG device. |
| `c13_mig_tenancy_rules` | PASS | A `TrustedMultiTenant` model stayed `Pending` rather than sharing the node with the regulated ones; a `RegulatedMultiTenant` model without a slice was refused at admission. |
| `c14_mig_release` | PASS | A new version of a regulated model was rolled out onto its own slice and the old version was removed. |

Timings (single runs): first new serving pod, including the image download, 314 s; later new serving pods
56 s; pause-pool pod after the image swap 99 s; release switch 52 s; signed model files 59 s;
node back in its allowed region 56 s; gated vLLM Deployment to ready 60 s; regulated release switch 81 s.

The k3s server exited twice early in the run, while the first vLLM image was being downloaded to the
machine's disk; the checks still passed.

More was tried on the same machine after the suite, with scripts written for that session (not part of the
suite), and, except for the quick start, with the first fix below in place:

| What | Result |
|---|---|
| Seven models started at once, one per slice | All served 63 s after they were created (91 s in a second run). |
| Manager restarted; manager and NVIDIA device plugin restarted together | The same seven pods kept running. |
| One tenant's model ran out of GPU memory in its slice | The other tenant's model kept answering; no pod restarted. |
| 40 minutes of requests with 16 gradual releases, about two minutes apart | 14,434 of 14,438 requests answered; the other 4 led to the second fix below. No manager or proxy restart; their memory did not grow. |
| Slices of different sizes on one GPU: `3g.40gb`, `2g.20gb` and `1g.10gb` | Signed `Qwen/Qwen2.5-7B-Instruct`, signed `HuggingFaceTB/SmolLM2-1.7B-Instruct` and the 0.5B model served side by side, each seeing one MIG device. A second `3g.40gb` model stayed `Pending`. |
| Machine restarted with those three models running | All three answered again 6 minutes after the machine started, with no manual step. |
| [Uninstall guide](uninstall.md) | Its last step found nothing left. |
| [Gateway mode](install.md) with Istio, vLLM on `1g.10gb` slices | The seven checks `make test-gateway` had at the time passed, adapted to vLLM; the version meant to fail was still the stand-in server. Whether the model server receives the caller's token was not checked: vLLM does not report it. |
| [Quick start](quickstart.md) with MIG off: chart and images built from source, weights downloaded at start-up | First refused: the model answered `2+2=` with `4 -` where the test prompt asked for two tokens and accepts only a number. With one token it served about 75 s after it was created, on its first try, and every step gave the result the page describes. |

SmolLM2 was first refused: its published files include `training_args.bin`, a pickle file, which could run code when
loaded. It was served after that file was removed and the folder signed again. While these models were being
downloaded and copied to the machine's disk, the Kubernetes API server stopped answering several times.

The run led to these fixes:

- An eighth `1g.10gb` model was placed on the full node, because the scheduler counted only GPU memory
  (eight times 10 GB fits in 80 GB, but the GPU offers seven slices), and the kubelet refused its pod.
  The scheduler now also counts the slices each node offers
  ([#204](https://github.com/amphoralabs/amphora/pull/204)). With that change on the same machine, models
  that found no free slice waited as `Pending` with the reason and no pod, and served once slices were
  freed.
- When a release replaced a version, answers it was still writing were lost: in a test with answers of about 7
  seconds, every request in flight at the switch failed (12 of 104 requests over three releases). The old
  version now keeps running for 25 more seconds: 140 of 140 were answered in the same test
  ([#205](https://github.com/amphoralabs/amphora/pull/205)).
- During setup the GPU Operator's MIG manager could turn MIG mode off and restart the machine before the
  layout was set. `bootstrap.sh` now leaves the GPU alone until it sets the layout.

## Two-node A100 MIG run (2026-12-30)

| Component | Version |
|---|---|
| Machines | two Azure `Standard_NC24ads_A100_v4` (1x NVIDIA A100 80 GB, 24 vCPUs each), `southcentralus`, one k3s server and one k3s agent |
| OS, driver, GPU Operator, k3s, vLLM, model, cert-manager, MIG layout | as in the [A100 run](#a100-mig-run-2026-12-29) (7 slices on each machine) |
| Amphora | `main` at `af99769`, images built from that commit |

`c01`-`c20` passed, `c03` on its second try. The first `c03` failed because the machine's system disk was too slow for the
cluster's datastore: k3s restarted several times, and the kubelet refused the waiting pool pod after a restart. With the
datastore moved to the machine's local NVMe disk, `c03` passed and k3s did not restart again. New in this run:

| Check | Result | What was shown |
|---|---|---|
| `c19_mig_nodes_full` | PASS | Eight `RegulatedMultiTenant` models of two tenants on nodes with 7 slices each: seven ran on one node and the eighth on the other, each with a MIG device of its own. |
| `c20_mig_node_loss` | PASS | The second node was lost: the regulated model that ran there got a slice on the first node and answered, while the other tenant's model there kept running. The node joined again with its 7 slices and served a regulated model. |

Timings (single runs): regulated model to `Serving` 53-56 s; a model on a lost node `Serving` on the other node after 53 s
(on a MIG slice) and 88 s (`c17`).

More was tried on the same machines after the suite, with scripts written for that session (not part of the suite). The rows
marked * ran `main` at `ac83b3f`, on a cluster set up anew:

| What | Result |
|---|---|
| Three releases while answers of about 7 seconds were being written | 140 of 140 requests answered. |
| 40 minutes of requests with 16 gradual releases | 14,547 of 14,547 requests answered, all 16 releases finished, and the audit record verified. No manager or proxy restart; their memory did not grow. |
| Upgrade from `v0.1.0-beta.1` (published images) with a vLLM model serving | 771 of 771 requests answered; the model kept its pod. A release on the new version then worked. |
| Tenants that may not share a node* | A `TrustedMultiTenant` model waited as `Pending`, with the reason, while a deleted `RegulatedMultiTenant` model was still stopping; its pod was created one second after the old one was gone. |
| A model waiting for a slice* | With all 7 slices taken it stayed `Pending`; its pod was created within a second of a slice becoming free. |
| One of the two machines restarted under load* | Its model answered again 5.5 minutes after the restart began, with no manual step; the machine itself took 5 of them. One client sent requests to the model on the other machine, each after the answer to the one before: one request got no answer and ran into its two-minute limit, the other 336 were answered. The likely cause, reproduced in kind (this run has no log of which proxy got the request): the restarted machine ran one of the two proxies, and until Kubernetes notices that a machine is gone it keeps sending new connections there. With many clients, many can wait ([what to do](install.md#when-a-machine-stops)). |
| Audit record in Azure Blob Storage* | The manager and the proxies wrote to a container with version-level immutability, signed in with the machines' managed identity; the record verified. |
| SGLang v1.0.1 as the model server* | On a MIG slice, with signed model files and `evalGate.timeoutMillis: 5000`, it passed the eval gate and answered through the proxy. It needed the longer readiness limit of [#216](https://github.com/amphoralabs/amphora/pull/216), and the manager ran with that change. With 32 clients at once for a minute, all 322 requests were answered and the pod stayed Ready. |
| A larger model* | `Qwen/Qwen2.5-14B-Instruct` (28 GB, signed) on a whole A100 with MIG off, with vLLM and the manager with that same change: its files were verified in 24 s, and it was `Serving` after 124 s and answered. |

The run led to these fixes:

- The suite's setup script could hang while it split the GPUs into slices
  ([#214](https://github.com/amphoralabs/amphora/pull/214)).
- The readiness check gave a model server one second to answer. SGLang needs slightly more, so its pod never became
  Ready; the limit is now 5 seconds ([#216](https://github.com/amphoralabs/amphora/pull/216)).

## Two-GPU A100 run (2026-12-31)

| Component | Version |
|---|---|
| Machine | one Azure `Standard_NC48ads_A100_v4` (2x NVIDIA A100 80 GB), `southcentralus` |
| OS, driver, GPU Operator, k3s, vLLM, model, cert-manager | as in the [A100 run](#a100-mig-run-2026-12-29) |
| Amphora | `main` at `8fe9834`, images built from that commit |

The suite ran three times on this machine, with the GPUs shared in a different way each time. Every check that was run passed:

| GPUs | Checks |
|---|---|
| Whole GPUs | `c01`-`c10`, `c15`, `c21`-`c24` |
| Time-sliced, 4 shares each | `c21`, `c23`, `c24` |
| MIG, 7 `1g.10gb` slices each | `c02`, `c10`-`c14`, `c25` |

New in this run:

| Check | Result | What was shown |
|---|---|---|
| `c21_gpus_apart` | PASS | Two models ran on two different GPUs, each seeing one, and both answered. With whole GPUs a third model waited until a GPU was free. |
| `c22_gpus_together` | PASS | One model spread over both GPUs held memory on both and answered; a model asking for three GPUs waited. |
| `c23_gpus_single_tenant` | PASS | While a `SingleTenant` model ran on one GPU, another model waited although the other GPU was free; it served once the first had gone. |
| `c24_gpus_too_small` | PASS | With the node labelled as having two GPUs of 6,000 MB, a model counted as 8,192 MB was not placed; with the real memory it served. |
| `c25_gpus_mig_slices` | PASS | Eight `RegulatedMultiTenant` models of two tenants served, each on a MIG slice of its own, on two GPUs. |

Timings (single runs, image already on the node): new serving pod to `Serving` 47-75 s on whole GPUs, one model on two GPUs 56 s,
release switch 49 s, regulated release switch 81 s.

More was tried on the same machine, with scripts written for that session (not part of the suite):

| What | Result |
|---|---|
| A model too large for one GPU | `Qwen/Qwen2.5-72B-Instruct` (signed) ran on both GPUs. Its files were verified in 105 s, and it was `Serving` after 215 s and answered. An update for which there was no room waited (`ReleaseBlocked`) while the running version kept answering. |
| Machine restarted with a model on each GPU | Both answered again 155 s after the machine started, with no manual step. |
| A busy neighbour (`Qwen/Qwen2.5-1.5B-Instruct`; median time of a whole answer, neighbour idle and busy) | A GPU each: 276 and 276 ms. A MIG slice each: 1,110 and 1,110 ms. Sharing one GPU by time-slicing: 274 and 612-620 ms. No request failed. |
| A program that takes all free memory of a time-sliced GPU | The model beside it answered all 436 requests and did not restart. |
| Data left in GPU memory | A program in a plain pod, not one of Amphora's, filled the GPU memory with a marker and was killed; a second one, in another namespace, then took the memory without clearing it and searched it. It found no marker, and all of the memory it got was zero, with whole GPUs, time-slicing and MIG, and also with both programs on a time-sliced GPU at once. This shows how the GPU and its driver behave, in one test with one driver version; it is not a guarantee: time-slicing gives no memory isolation. |

## AKS run (2027-01-01)

| Component | Version |
|---|---|
| Cluster | Azure Kubernetes Service, Kubernetes v1.36.6, Cilium network policies, Ubuntu 24.04.5 nodes |
| Nodes | one `Standard_D4s_v7`, and one, later three, `Standard_NC24ads_A100_v4` (one NVIDIA A100 80 GB each, time-sliced into 4 shares) |
| GPU driver | 595.91.07, installed by GPU Operator v26.7.3 |
| Amphora | the published v0.1.0-beta.2 images, manifests from `main` at `3b87da3` |
| vLLM, model | as above |

With one GPU node, `c01`-`c10` and `c15` passed, `c08` in a changed form: AKS refuses to change a node's region label, so the first try, which
relabels the node, failed with the model still serving on a node that had not moved. The check now has a form for such clusters, and it passed: a model allowed only in
another region got no pod, and it served once its region was allowed. Stopping a model whose node leaves its region was therefore not checked on AKS.

With three GPU nodes:

| Check | Result | What it showed |
|---|---|---|
| `c26_three_nodes_spread` | PASS | Three `SingleTenant` models each ran on a node of their own and answered; a fourth waited, and served on the node that was freed. |
| `c27_three_nodes_drain` | PASS | The node a model ran on was drained; the model served on the only free node after 54 s and answered. |
| `c28_three_nodes_power_loss` | PASS | The VM a model ran on was switched off without telling Kubernetes; the model served on the only free node after 117 s and answered. The VM was started again and was usable after 143 s; a new model served on it. |
| `c10_audit` | PASS | The record verified after these checks. |

Timings (single runs, image already on the node): new serving pod to `Serving` 47-71 s, pause-pool pod after the image swap 89 s, release switch 51 s,
signed model files 82 s, gated vLLM Deployment to ready 55 s.

Also tried on the same cluster, outside the suite:

| What | Result |
|---|---|
| Outbound traffic from a model pod | Without Amphora's policy the pod reached the internet, the Kubernetes API and Azure's metadata service; with it, none of them. |
| [Uninstall guide](uninstall.md) | Its last step found nothing left. |
| [Quick start](quickstart.md) with the published chart and images | The model was deployed and answered; `helm upgrade` in step 6 then failed, because AKS had changed Amphora's webhooks. With `--force-conflicts` every step worked ([On AKS](install.md#on-aks)). |
| A namespace with AKS's label `control-plane=true` | Amphora's webhooks were not called there: an invalid `ModelDeployment` was accepted, and the pod gate did not add the region rule to a pod. |

## Second AKS run (2027-01-02)

| Component | Version |
|---|---|
| Cluster | Azure Kubernetes Service, Kubernetes v1.36.6, Cilium network policies |
| Nodes | one `Standard_D4s_v7` and one `Standard_NC24ads_A100_v4` (one NVIDIA A100 80 GB) |
| GPU driver | 595.91.07, installed by GPU Operator v26.7.3 |
| Amphora | images built from `main` at `b9c561b`, installed over the published v0.1.0-beta.2 |
| vLLM, model | as above |

The suite ran twice on this cluster: with the GPU time-sliced into 4 shares, then, after the GPU Operator had turned MIG on (the node did
not need to restart), with seven `1g.10gb` slices. `c01`-`c10` and `c15` passed both times (`c08` in the form for AKS, see above), and with MIG also:

| Check | Result | What it showed |
|---|---|---|
| `c11_mig_slices` | PASS | Kubernetes offered seven slices. |
| `c12_mig_tenants` | PASS | Two `RegulatedMultiTenant` models of two tenants each saw only a slice of their own. |
| `c13_mig_tenancy_rules` | PASS | A `TrustedMultiTenant` model was not placed beside them; a `RegulatedMultiTenant` model without a slice was refused. |
| `c14_mig_release` | PASS | A new version took over on a slice of its own; the old one was removed. |

Timings (single runs, image already on the node), time-sliced and with MIG: new serving pod to `Serving` 50-54 s and 56-58 s, pause-pool pod after the
image swap 88 s and 99 s, release switch 50 s and 55 s, signed model files 78 s and 86 s, gated vLLM Deployment to ready 54 s and 64 s.

Also run on the same cluster, outside the suite, once each:

| What | Result |
|---|---|
| Upgrade from v0.1.0-beta.2 under traffic, with `kubectl apply --server-side --force-conflicts` | All 823 requests were answered; the model's pod was the same and had not restarted. AKS's change was gone from Amphora's webhooks ([On AKS](install.md#on-aks)). |
| Outbound traffic from a model pod | As in the first run: blocked by Amphora's policy. |
| Container images signed with a key (cosign v3.1.7) | An image named by tag was refused. An unsigned vLLM image and one signed with another key got no pod; the signed one served. An unsigned update was held back while the old version went on serving, and took over once it was signed. |
| OpenID Connect tokens at the proxy (from Dex) | The tenant's token reached its model; another tenant's got `403`; no token, and a token with a wrong signature, `401`. |
| Gateway mode with agentgateway 1.8.1 | By certificate and by token the tenant reached its model and another tenant got `403`; a caller without a certificate got no connection. All 1,230 requests were answered during two releases, one at once and one step by step. With the access check down, nothing got through. |
| Two hours of traffic to two `RegulatedMultiTenant` models on MIG slices, with a new version every 10 minutes | All 98,193 requests were answered (about 14 per second); all 11 versions took over; no pod of Amphora restarted, and each one's memory stayed under 25 MiB. The audit record verified, and for each model it held as many requests as the traffic had sent. |

## OpenShift run (2027-01-01)

Not the suite: a shorter set of checks, run by hand once.

| Component | Version |
|---|---|
| Cluster | OpenShift 4.22.27 (Kubernetes v1.35.11), installed by OpenShift's own installer on Azure virtual machines; Red Hat Enterprise Linux CoreOS 9.8 |
| Nodes | three `Standard_D8s_v5` (control plane, also running ordinary pods) and one `Standard_NC24ads_A100_v4` (one NVIDIA A100 80 GB) |
| GPU driver | 595.91.07, installed by GPU Operator v26.7.3 from OpenShift's software catalog, with Red Hat's Node Feature Discovery Operator |
| Amphora | images built from `main` at `1c3d39f`, installed with Helm |
| vLLM, model | v0.34.0, `Qwen/Qwen2.5-0.5B-Instruct` |

| What | Result |
|---|---|
| vLLM as it comes | It could not write to its home folder and never started; Amphora sent it no traffic. |
| vLLM with `HOME=/tmp` ([On OpenShift](install.md#on-openshift)), GPU time-sliced into 4 shares | Serving after 65 s, under the `restricted-v2` security context constraint, and answered correctly. |
| A second model on the same GPU | Serving after 62 s; both answered. |
| A new version under traffic | It took over after 67 s; all 156 requests were answered. |
| Network policies | Another namespace could not call the model pod directly, and the model pod could not reach the internet. |
| `PausePool` | An idle pod was running after 6 s. |
| MIG: the A100 split into seven `1g.10gb` slices | The slices were there 215 s after the node was labelled. Two `RegulatedMultiTenant` models in two namespaces served, each on a slice of its own, and answered. |
| Uninstall | No Amphora object was left. |

The run also found that a model whose GPU count is written as a plain number (`nvidia.com/gpu: 1`) never started. It is not specific to OpenShift and was fixed afterwards;
with v0.1.0-beta.2 and earlier write `"1"`. The checks above used the quoted form.

## Rerunning it

See [test/gpu/README.md](../test/gpu/README.md): `bootstrap.sh`, `run.sh` and `collect.sh` on any
Ubuntu machine with one or more NVIDIA GPUs, or `aws.sh` / `azure.sh` / `aks.sh` to rent some. `collect.sh` gathers the
same evidence this page is based on (results, timings, versions, logs, `nvidia-smi`, the audit report).
