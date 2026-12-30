# Amphora

**A security and release gate for the AI models you run on your own Kubernetes GPU clusters.**

Amphora sits between your users and your model servers (for example vLLM) and checks five things before
a model may serve:

| Check | What it stops |
|---|---|
| **Load** | A tampered or unknown model going live: once you configure the signers you trust, images must be signed and are pinned to their digest, and the model files a deployment declares must carry an [OpenSSF Model Signing](https://github.com/sigstore/model-transparency) signature. |
| **Connect** | A model server sending data out: shipped network policies, applied per tenant namespace, block outbound traffic from model pods. |
| **Access** | One team or customer reaching another's model: once you turn on client certificates or OpenID Connect tokens, each caller is identified and reaches only its own namespace's models. |
| **Location** | A model running outside its allowed regions: models are placed only on nodes in those regions. |
| **Release** | A bad version reaching users: a new version must pass a health probe and, if you set them, canary prompts before it takes traffic, and is rolled back if its requests start failing. |

Every decision and every request allowed or refused goes into a signed, hash-chained record in S3 Object
Lock or Azure Blob immutable storage, which `amphora-audit` verifies. When Amphora cannot decide, it says no: every check you
turn on fails closed.

Placement, tenancy and the release checks work out of the box. Signature checks, caller identity, the
network policies and the audit record need setting up after the install. Until caller identity is on, the
proxy does not check who is calling, and any caller can reach any model.

> **Beta:** not yet independently security-reviewed; try it on a non-critical cluster first. See the
> [known limitations](https://github.com/amphoralabs/amphora/blob/main/docs/limitations.md) and
> [what has been validated on GPUs](https://github.com/amphoralabs/amphora/blob/main/docs/gpu-validation.md).

## What this chart installs

The Amphora manager (controller, packing scheduler and admission webhooks) and the proxy, with mutual TLS
between them and the model pods: the same objects as the kustomize overlay `config/samples/podtls`. The
templates are generated from that overlay (and `config/samples/podtls-callers` for caller certificates),
and CI fails if the chart installs anything else.

## Prerequisites

- Kubernetes 1.34 or newer (OpenShift 4.21 or newer).
- [cert-manager](https://cert-manager.io) in the `cert-manager` namespace.
- GPU nodes labeled `amphora.amphora.sh/gpu-vram-mb=<MiB>`, and a `RuntimeClass` named `nvidia`.
- Recommended: a CNI that enforces `NetworkPolicy`.

The [install guide](https://github.com/amphoralabs/amphora/blob/main/docs/install.md) has the details and
the steps after installing (signers, tenants, network policies, the audit record).

## Install

Each release publishes the chart to ghcr.io, signed like the images
([verifying a release](https://github.com/amphoralabs/amphora/blob/main/docs/install.md#verifying-a-release)):

```bash
helm install amphora oci://ghcr.io/amphoralabs/charts/amphora --version 0.1.0-beta.1 \
  -n amphora-system --create-namespace
```

From a checkout, `helm install amphora ./charts/amphora -n amphora-system --create-namespace` installs the
same chart.

To identify callers, add `--set proxy.callerCertificates.enabled=true` (not in chart 0.1.0-beta.1). The proxy
then serves https and answers `401` to a caller without a client certificate, and `403` for a model outside
the namespace its certificate names. Issuing the certificates:
[install, step 4](https://github.com/amphoralabs/amphora/blob/main/docs/install.md).

## Values

| Value | Default | What it sets |
|---|---|---|
| `manager.image.repository` / `.tag` | `ghcr.io/amphoralabs/amphora-manager` / the chart's `appVersion` | manager image |
| `manager.replicas` | `2` | manager replicas (one leader reconciles; all serve the webhooks) |
| `manager.resources` | as in `config/manager` | manager container resources |
| `manager.extraArgs` | `[]` | flags appended to the manager's (for example `--image-signing-public-key=...`) |
| `proxy.image.repository` / `.tag` | `ghcr.io/amphoralabs/amphora-proxy` / `appVersion` | proxy image |
| `proxy.replicas` | `2` | proxy replicas |
| `proxy.resources` | as in `config/proxy` | proxy container resources |
| `proxy.extraArgs` | `[]` | flags appended to the proxy's |
| `proxy.callerCertificates.enabled` | `false` | serve the proxy over https and identify callers by client certificate, with cert-manager issuing both |
| `podTLS.sidecarImage.repository` / `.tag` | `ghcr.io/amphoralabs/amphora-podtls` / `appVersion` | TLS sidecar image the manager adds to model pods |

The chart carries a values schema (`values.schema.json`): `helm install`, `upgrade` and `template` refuse a
value it does not have (a misspelled key, for example), a non-integer replica count and an empty image
repository, before anything is applied.

Everything else is fixed, as in the kustomize install: cluster-wide objects (resource definitions,
cluster roles, webhooks, cert-manager issuers) have fixed names, so install the chart once per cluster.

## Uninstall

The resource definitions are kept when the release is uninstalled, so `helm uninstall` never deletes
every tenant's deployments;
[uninstall](https://github.com/amphoralabs/amphora/blob/main/docs/uninstall.md) removes them afterwards.

## Other install modes

Plaintext model-pod traffic (`config/default`) and gateway mode behind Istio or agentgateway
(`config/samples/gateway`) are installed with kustomize only; see the
[install guide](https://github.com/amphoralabs/amphora/blob/main/docs/install.md).
