# Amphora

**A security and release gate for AI models you run on Kubernetes.**

Amphora sits between your users and the models you serve on your own GPU clusters. It decides which
model versions may go live, who may reach them, where they may run and which tenants may share
hardware, and it keeps tamper-evident proof of every decision. When it cannot decide, it says no:
every check fails closed.

> **Status: early development, not production-ready.** Everything below runs end to end on a real
> Kubernetes cluster in CI, but only with a stub model server: it has not been validated on real
> GPUs. See [known limitations](docs/limitations.md).

## What it does

- **Nothing goes live untested.** A new model version takes traffic only after it passes a health
  probe, canary prompts with expected answers, and optionally your own test service. With keys
  configured, only signed images and signed model files run at all.
- **Bad releases roll back on their own.** A changed model starts beside the serving one, which keeps
  serving until the new version passes. It can then receive a growing share of traffic, and it is
  pulled back automatically if too many of its requests fail.
- **Data stays where it is allowed.** Models run only on nodes in their allowed regions, and one that
  drifts out of region is stopped and moved.
- **Tenants are kept apart.** With client certificates turned on, a caller reaches only its own
  team's models. Tenancy classes decide which models may share a node or GPU, and network policies
  keep model pods reachable only through Amphora, optionally over mutual TLS.
- **Every decision leaves proof.** Every request allowed or refused, every release decision and every
  approval goes into a signed, hash-chained record in S3 Object Lock storage. Anyone with the public
  key can verify it and turn it into a report.

The same image, region and model file checks can also cover model servers Amphora does not run
(a vLLM Deployment, KServe or OpenShift AI), through a pod gate turned on per namespace.

## How it works

```mermaid
flowchart LR
    Client([Caller]) --> Proxy
    subgraph Amphora
      Proxy["Proxy<br/>identity, routing,<br/>traffic split"]
      Controller["Controller + admission webhooks<br/>placement, release gate,<br/>rollback"]
    end
    Proxy --> Pod["Model pod"]
    Controller -- "creates and checks" --> Pod
    Controller -- "publishes which version serves" --> Proxy
    Proxy -. "every request" .-> Record[("Audit record<br/>S3 Object Lock")]
    Controller -. "every decision" .-> Record
```

- You describe each model with a `ModelDeployment`: its image and server settings, tenancy class,
  allowed regions and release checks.
- The **controller** places it on a suitable node, starts its pod, checks it and only then publishes it
  as serving. It also replaces and rolls back versions. Admission webhooks refuse invalid or unsafe
  specs up front.
- The **proxy** routes each request to the model version that is serving (or splits traffic during a
  rollout) after checking who the caller is, and it records every decision.
- `amphora-audit` verifies the record and reports on it, independently of the components that wrote it.

## Quick start

You need Kubernetes 1.34+, cert-manager, GPU nodes labelled with their memory
(`amphora.amphora.sh/gpu-vram-mb`) and region (`topology.kubernetes.io/region`), and a `nvidia`
RuntimeClass. Install the operator and proxy as described in [docs/install.md](docs/install.md), then
deploy a model:

```yaml
apiVersion: amphora.amphora.sh/v1alpha1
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

- [Install](docs/install.md): prerequisites, installing, signing images and model files.
- [Release gate](docs/release-gate.md): the eval gate, canaries, checkers, replacing a serving model,
  gradual rollout.
- [Security controls](docs/security-controls.md): caller identity, tenant isolation, network policies,
  encrypted transport, data residency, signatures, the pod gate.
- [Audit record](docs/audit.md): what is recorded, setting it up, verifying it and reporting on it.
- [Known limitations](docs/limitations.md): what Amphora does not do, or does only partly.
- [Proxy overhead](docs/benchmarks.md): the latency the proxy adds (well under a millisecond at p99 in
  local measurements).

## Development

Requires Go (see `go.mod`) and Docker for the end-to-end tests.

```bash
make test             # unit and envtest suites
make test-e2e         # builds the images and runs the full path on a throwaway kind cluster
make lint             # golangci-lint
make test-deploy      # installs the shipped manifests with a real cert-manager
make test-objectlock  # audit store tests against a throwaway MinIO server
make build-audit      # the amphora-audit CLI
```

The end-to-end and deploy tests create their own clusters and refuse to run against any other.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Report security issues as described in
[SECURITY.md](SECURITY.md), not in a public issue.

## License

[Apache-2.0](LICENSE)
