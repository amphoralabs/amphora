# Amphora

[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/amphoralabs/amphora/badge)](https://scorecard.dev/viewer/?uri=github.com/amphoralabs/amphora)
[![OpenSSF Best Practices](https://www.bestpractices.dev/projects/19107/badge)](https://www.bestpractices.dev/projects/19107)
[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/amphora)](https://artifacthub.io/packages/helm/amphora/amphora)

**A security and release gate for the AI models you run on your own Kubernetes GPU clusters.**

Running an open model on your own GPUs is easy now; trusting what runs there is not. Amphora sits
between your users and your model servers (for example vLLM) and checks five things before a model
may serve: that it is the model you signed, that it cannot call out, who may reach it, where it runs,
and that a new version passed its tests. Every decision goes into a tamper-evident record you can
verify and show to an auditor. When Amphora cannot decide, it says no: every check you
turn on fails closed.

**Who it is for:** platform and security teams that serve their own models on Kubernetes, especially
when several teams or customers share the GPUs, or when a regulator, customer or internal policy asks
where models ran, who used them and what was released.

![Amphora on a laptop: an unsafe spec refused, a model promoted only after passing its test, a bad release held back, and a model kept in its region](docs/images/demo.gif)

See it yourself on a laptop with no GPU (Docker, `kubectl`, `git`, `curl` and `make`):
`git clone https://github.com/amphoralabs/amphora && cd amphora && make demo`, then follow
[try it locally](docs/try-it-locally.md).

> **Status: beta** (latest pre-release
> [`v0.1.0-beta.2`](https://github.com/amphoralabs/amphora/releases/tag/v0.1.0-beta.2)).
> CI runs each of the five checks and the audit record end to end on a real Kubernetes cluster with a stub model server;
> some parts, such as keyless signatures, are tested there [without a cluster](docs/limitations.md). The [GPU validation suite](docs/gpu-validation.md) has passed
> with vLLM on one NVIDIA L4 (time-sliced), on one NVIDIA RTX PRO 6000 and one NVIDIA A100 split into MIG slices, on one
> machine with two A100, on two-node clusters with one L4 or one A100 per node, and on Azure Kubernetes Service with one
> A100 node (time-sliced and MIG) and three (time-sliced). It does not cover container image signatures or the block on outbound traffic; the block,
> and signatures made with a key, were checked outside the suite on Azure Kubernetes Service. Also outside it, a shorter set of checks passed on OpenShift 4.22 with one A100. Amphora has not had an independent security review, and larger clusters and other GPUs
> are not validated: try it on a non-critical cluster first. See [known limitations](docs/limitations.md).

## The five checks

| Check | What it stops | How |
|---|---|---|
| **Load** | A tampered or unknown model going live | Once you configure the signers you trust, container images must carry a valid signature and are pinned to their digest; the model files a deployment declares on a volume are checked against an [OpenSSF Model Signing](https://github.com/sigstore/model-transparency) signature before the server starts, whether you signed them with your own key, their publisher signed them with a certificate (as NVIDIA does for NGC models), or they were signed keylessly with Sigstore. A signed folder that holds code a server would run (Python files, pickle weights beside safetensors) is refused, as are settings that turn on remote code, unless the operator allows remote code. |
| **Connect** | A model server sending data out, or loading unverified weights at run time | Shipped network policies block all outbound traffic from model pods and allow inbound traffic only from Amphora (needs a CNI that enforces them). |
| **Access** | One team or customer reaching another's model | Once you turn on client certificates or OpenID Connect tokens, each caller is identified, at the proxy or at an inference gateway's check, and reaches only its own namespace's models. Tenancy classes decide which models may share a node or a GPU, down to hardware-isolated MIG slices. |
| **Location** | A model running outside the regions it is allowed in | Models are placed only on nodes in their allowed regions; one that drifts out of region is stopped and moved. |
| **Release** | A bad version reaching users | A new version starts beside the serving one and must pass a health probe, canary prompts with expected answers and, optionally, your own test service. It can take traffic step by step and is rolled back automatically if its requests start failing. |

**Proof:** every request allowed or refused and every decision above is written to a signed,
hash-chained record in S3 Object Lock or Azure Blob immutable storage. `amphora-audit` verifies it and turns it into a report and a
CycloneDX inventory of what ran (models, model file signers, images, regions, tenants), independently of the components that wrote it.

Some checks are switched on by configuration: signatures need the signers you trust (public keys, a
CA such as NVIDIA's, or a Sigstore identity), caller identity
needs a client CA or your OpenID Connect provider, the network policies are applied per tenant namespace, and the record needs a signing
key and a bucket or an Azure Blob container. Until you set one up, that check does not run (a deployment that declares model files is
refused until you add a model signer): without caller identity, for example, the
proxy does not check who is calling, and any caller can reach any model. Placement, tenancy and the release checks work out of the box.

The load, location and connect checks can also cover model servers Amphora does not run (a vLLM
Deployment or KServe) through a pod gate that is turned on per namespace.

If you already route requests through an Envoy-based inference gateway, Amphora can work behind it
instead of its own proxy: it answers the gateway's access check for every request, the gateway reaches
only the versions that passed the release checks, and a gradual rollout is judged on the requests that
reached the new version. Manifests ship for Istio and agentgateway; both are tested in CI on kind with a
stub model. Access checks and releases were also tried once with vLLM on an NVIDIA A100 with each gateway ([what was covered](docs/limitations.md)). See [behind an inference gateway](docs/security-controls.md#behind-an-inference-gateway-opt-in).

**What it is not:** a model server (it runs yours), a prompt or response filter (it never reads request
content), or an autoscaler (a deployed model keeps its GPU until it is removed).

## How it works

<p align="center">
  <img src="docs/images/how-it-works.svg" width="100%"
       alt="Platform teams deploy through the admission webhooks and the controller; apps and users go through the proxy; models run on network-locked GPU nodes in allowed regions; every decision and request goes to a signed audit record that amphora-audit verifies.">
</p>

**Where the checks apply.**

1. **Models Amphora runs.** You describe each model in a `ModelDeployment`: image, server settings,
   tenancy class, allowed regions and release checks. The admission webhooks refuse invalid or unsafe
   specs up front. The controller places the model on a node in an allowed region, verifies the
   signatures of its image and declared model files if signing is set up, and starts it beside the version
   already serving.
2. **The release gate.** The new version must pass the eval gate: a health probe, canary prompts, and
   optionally your own checker. Only then does the controller hand it to the proxy, all at once or
   step by step, with automatic rollback if its requests start failing. A version that fails is
   removed and the current one keeps serving.
3. **Model servers you already run.** Label a namespace `amphora.amphora.sh/gate=enforce` and every new
   pod in it passes the same Load and Location checks: its allowed regions are
   enforced and, with signing set up, its image must be signed and pinned and its declared model files are
   verified before the server starts. The rest
   of the cluster is not affected. These servers keep their own Services: the proxy's caller checks
   cover only the models Amphora runs, and in gateway mode the gateway's access check also covers servers
   whose pods all went through the gate ([details](docs/security-controls.md#behind-an-inference-gateway-opt-in)).
4. **Requests.** With client certificates or OpenID Connect tokens turned on, the proxy checks who each
   caller is and lets them reach only their own team's models. Shipped network policies, applied per namespace, stop model pods from
   opening outbound connections, and only Amphora can reach them.

**When unsure, it refuses.** A signature that fails, a registry that cannot be reached, a node with no
region label, or an audit record that can no longer be written each stop the model or the request. The
reason shows on the deployment (`kubectl get modeldeployment` has a Reason column) and in the audit
record, which `amphora-audit` verifies and reports on independently of the components that wrote it.

## Quick start

To see it work first, run the laptop demo shown at the top (about 20 minutes).
On a test cluster with one NVIDIA GPU, the [quick start](docs/quickstart.md) installs it with Helm and serves
a small vLLM model behind it.

You need Kubernetes 1.34+, cert-manager, GPU nodes labelled with their memory
(`amphora.amphora.sh/gpu-vram-mb`) and region (`topology.kubernetes.io/region`), and a `nvidia`
RuntimeClass. Install the operator and proxy as described in [docs/install.md](docs/install.md) (the
newest pre-release is [`v0.1.0-beta.2`](https://github.com/amphoralabs/amphora/releases/tag/v0.1.0-beta.2);
its images and `amphora-audit` binaries are signed and come with SBOMs and build provenance), then deploy a model:

```yaml
apiVersion: amphora.amphora.sh/v1beta1
kind: ModelDeployment
metadata:
  name: llm
  namespace: team-a
spec:
  image: vllm/vllm-openai@sha256:...    # a stock server image; no custom build
  args: [--model, /weights/qwen2.5-1.5b-instruct, --served-model-name, llm]
  volumes:
    - name: weights
      mountPath: /weights
      persistentVolumeClaim: model-weights
      readOnly: true
  tenancyClass: TrustedMultiTenant
  gpuFraction: timeslice                # a time-sliced share; or a MIG slice such as 1g.10gb or 1g.24gb-me
  resources:
    limits: {nvidia.com/gpu: "1"}
  allowedRegions: [eu-west-1]
  evalGate:
    enabled: true
    canaryConfigMapRef: llm-canaries   # prompts and the answers they must give
  rollout:
    steps: [10, 50]                     # % of traffic for each step before taking all of it
```

Send requests to the `amphora-proxy` Service with the header `X-Amphora-Model: team-a/llm`.
`kubectl get modeldeployment llm -n team-a` shows its phase; its status names the serving pod and any
release in progress.

## Documentation

- [Try it locally](docs/try-it-locally.md): a local cluster with no GPU, a bad release held back,
  models kept in their region.
- [Quick start](docs/quickstart.md): a test cluster with one GPU, a vLLM model behind the release gate.
- [Install](docs/install.md): prerequisites, installing, signing images and model files.
- [Install without internet](docs/offline-install.md): private registry, own CA, signing and auditing in a
  cluster that reaches no public address.
- [Uninstall](docs/uninstall.md): removing Amphora in the right order, leaving nothing behind.
- [Release gate](docs/release-gate.md): the eval gate, canaries, checkers, replacing a serving model,
  gradual rollout.
- [Security controls](docs/security-controls.md): caller identity, tenant isolation, network policies,
  encrypted transport, data residency, signatures, the pod gate.
- [Audit record](docs/audit.md): what is recorded, setting it up, verifying it, reporting on it and
  exporting an inventory of what ran.
- [Known limitations](docs/limitations.md): what Amphora does not do, or does only partly.
- [Validation on a real GPU](docs/gpu-validation.md): what has run on GPU hardware, the results and
  the versions used.
- [Benchmarks](docs/benchmarks.md): the latency the proxy adds (well under a millisecond at p99 in
  local measurements), the controller's reconcile time (p99 at most 150ms in a soak on kind) and how long
  audit entries take to reach the bucket (at most 2.01s against a local MinIO).

## Development

Requires Go (see `go.mod`) and Docker for the end-to-end tests.

```bash
make test             # unit and envtest suites
make test-race        # the same suites with Go's race detector
make test-e2e         # builds the images and runs the full path on a throwaway kind cluster
make lint             # golangci-lint (the version CI uses)
make shellcheck       # every shell script
make test-deploy      # installs the shipped manifests with a real cert-manager
make test-upgrade     # installs the latest release, then upgrades it to this checkout while requests flow
make test-soak        # the install test plus SOAK_DURATION (default 1h) of steady traffic and repeated releases of up to 21 models; reports reconcile times; CI runs it weekly
make test-stress      # the proxy's image, held to its default limits, loaded beyond them: audit storage outage, callers, streams, connections (Linux, Docker); CI runs it weekly
make test-gateway     # installs gateway mode with a real cert-manager and Istio, or agentgateway with GATEWAY=agentgateway, and sends requests through it
make test-objectlock  # audit store tests against a throwaway MinIO server
make chart-check      # the Helm chart (charts/amphora) is current and installs what config/samples/podtls does
make fuzz             # fuzz the parsers of untrusted input, FUZZTIME each (default 30s); CI runs it weekly
make build-audit      # the amphora-audit CLI
```

The end-to-end, deploy and gateway tests create their own clusters and refuse to run against any other.
[test/gpu](test/gpu/README.md) is the validation suite for a real GPU machine; it can also rent one on AWS or Azure.

## Feedback

Evaluating or trying Amphora? Questions, problems and missing features are welcome as
[GitHub issues](https://github.com/amphoralabs/amphora/issues). Report security issues privately, as
described in [SECURITY.md](SECURITY.md).

Running AI models on your own GPUs? We're looking for two or three teams to test Amphora with: free, with
direct help from the founder. [Book a call](https://calendly.com/raminfazli/amphora-meeting?utm_source=github&utm_content=readme).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Report security issues as described in
[SECURITY.md](SECURITY.md), not in a public issue.

## License

[Apache-2.0](LICENSE)
