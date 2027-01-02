# Security controls

How Amphora controls who reaches a model, which tenants share hardware, where models run, and which images and model files may run at all.

## The ModelDeployment resource

`ModelDeployment` (`amphora.amphora.sh/v1beta1`) declares an immutable `tenancyClass`
(`SingleTenant` / `TrustedMultiTenant` / `RegulatedMultiTenant`), `gpuFraction` (a MIG profile, or
`timeslice` for a time-sliced share),
`allowedRegions`, and `evalGate`.

## Model server settings

`spec.args`, `spec.env` and `spec.volumes` configure a stock model server image (for example vLLM's
`--model`, a Hugging Face token from a Secret, the weights from a claim, a memory-backed `/dev/shm`).
They are kept narrow so a deployment cannot reach beyond its own namespace or undo Amphora's checks:
- env values come only from a literal, a ConfigMap key or a Secret key in the deployment's
  namespace; names starting with `AMPHORA_` are reserved;
- volumes are PersistentVolumeClaims, ConfigMaps, Secrets (both always mounted read-only) or
  emptyDir (disk or `Memory`); there is no hostPath. Names starting with `amphora-` are reserved;
- with `spec.modelFiles`, no volume may be mounted at, above or inside the verified model directory,
  and the claim holding the model files cannot be mounted a second time.

Admission refuses anything else, and the controller rejects it too if admission was bypassed.
Reading a Secret this way needs no more than the right to create a `ModelDeployment` in that
namespace, so grant that right as you would the right to create pods.

## Requests go through the proxy

The proxy has connection deferral (requests for a model that exists but is not warm yet are held
open rather than failed; a model that does not exist is an immediate `404`, and the number of
parked requests is capped per model and overall, shedding load with `503` + `Retry-After`),
namespace-qualified model keys (`X-Amphora-Model: <namespace>/<name>`), and routing only
to deployments that have passed the gate.

## Caller identity

Off by default. `config/samples/podtls-callers`, or `proxy.callerCertificates.enabled` in the Helm chart,
turns it on with a CA of its own for callers ([install, step 4](install.md)). That CA's issuer is
namespaced to `amphora-system`, because a tenant who can create `Certificate` objects could use a
cluster-wide issuer to obtain another tenant's name. Anyone who can create `Certificate` or
`CertificateRequest` objects, read Secrets, or create pods (which can mount those Secrets) in
`amphora-system` can act as any tenant.

With `-tls-cert`, `-tls-key` and
`-tls-client-ca`, callers must present a certificate signed by that CA. The tenant is taken from
the verified certificate's common name, not the `X-Amphora-Tenant` header, and a tenant may only
reach models in its own namespace (`<tenant>/<name>`): another tenant's model, a spoofed tenant
header, and a nonexistent model of another tenant all get the same `403`, and a caller with no
certificate gets `401`. The serving certificate is re-read on change, so cert-manager rotation
needs no restart; the client CA file is read when the proxy starts. `/healthz` (also on
port 8082, for the liveness check) and `/metrics` stay reachable without a client certificate.
Without `-tls-client-ca` the proxy logs that the tenant header is client-asserted.

### OpenID Connect tokens (opt-in)

With `-oidc-issuer`, `-oidc-audience` and `-oidc-tenant-claim` (and `-tls-cert`/`-tls-key`: a token is
never accepted over plain http), callers may instead send `Authorization: Bearer <token>`, a JWT from
that OpenID Connect provider (an ID token or a JWT access token, for example from a client-credentials
grant). The proxy checks its signature against the keys the issuer publishes (only the algorithms the
issuer's discovery document lists; an unsigned token never passes), its issuer, that the audience
includes `-oidc-audience`, and that it has not expired. The tenant is the token's `-oidc-tenant-claim`
claim, which must be a string, and the same rules as for a certificate apply: own namespace only, the
same `403` for another tenant's model, a spoofed tenant header or a nonexistent model. A token that
does not verify gets `401`. A verified client certificate is used first when a caller presents both.
The proxy removes the `Authorization` header before forwarding, so model servers never see the token.

The issuer's discovery document and keys are fetched over https (with `-oidc-ca` as the only trusted
CA for a private provider), first in the background at startup. While they cannot be fetched, a request
with a token gets `503` (reason `identity_provider_unavailable`) and the fetch is retried at most every
10 seconds; callers with certificates are not affected. Keys are fetched again when a token names one
the proxy does not have. Access entries record the tenant source `oidc`.

In gateway mode (`-ext-authz`), `amphora-gatekeeper` with the same flags accepts a token only from a caller
the gateway verified no client certificate of: no `X-Forwarded-Client-Cert`, or the `none` the shipped
agentgateway policy sends. A malformed `X-Forwarded-Client-Cert` is still `401`, and a verified
certificate still wins over a token. The gateway must pass `Authorization` to the check (the shipped
configurations do) and needs a listener that does not ask for a client certificate for such callers.
The gateway, not Amphora, forwards the request, so the tenant's route must remove the `Authorization`
header (a `RequestHeaderModifier` filter) or the model server receives the token. Access entries record
the tenant source `oidc` and the gateway's certificate name.

## Behind an inference gateway (opt-in)

With `-ext-authz`, the proxy forwards nothing: it answers an inference gateway's external
authorization checks (Envoy's HTTP `ext_authz`: the gateway sends each request's headers and body,
and routes the request only on `200`). The tenant is the common name of the client certificate the
gateway verified and passed on in `X-Forwarded-Client-Cert`; the model is the request body's `model`
field, always looked up in the tenant's own namespace. The proxy believes that header only from a
caller presenting a certificate signed by `-tls-client-ca` whose common name is listed in
`-ext-authz-gateways` (both are required): any other caller gets `403`, one without a certificate
`401`. A header that does not name exactly one tenant is `401`, and so is one whose `Subject` is not a
whole field (for example a quote in the certificate's name that a gateway did not escape); a missing or invalid model is `400`;
another tenant's model, an unknown one and one that is not serving all get the same `403`. The
request's path must not name another tenant, because a route may pick its backend by path (KServe's
routes are `/<namespace>/<name>/v1/...` and `/publishers/<namespace>/models/<model>/...`): it is let
through only when it is `/`, starts with `/v1/`, or starts with the tenant's own namespace or with
`/publishers/<tenant>/`; any other path, and one with escaped characters, backslashes, empty, `.` or
`..` segments, gets `403`. And
until the model list is loaded every check is `503` and `/readyz` reports not ready. On `200` it
returns `X-Amphora-Tenant` and `X-Amphora-Model` for the gateway to set on the forwarded request.
Every decision goes to the audit record with tenant source `gateway-certificate` and the gateway's
certificate name. The gateway must fail closed when the check cannot be reached, replace any
`X-Forwarded-Client-Cert` the client sent (Envoy `SANITIZE_SET`) and overwrite the two headers.

Models of servers Amphora does not run are approved from Gateway API `InferencePool`s, which the
manager reads and publishes to the proxy in the `amphora-external-models` ConfigMap in its own namespace
(the proxy can read only that ConfigMap, not pods or pools). A pool declares the model names it serves in
the `amphora.amphora.sh/models` annotation (comma-separated); a pool KServe creates for an
`LLMInferenceService` also declares that service's model name and `publishers/<namespace>/models/<name>`.
A declared name is approved for a tenant only when every declaration of it is in the tenant's own
namespace, that namespace is labelled for the [pod gate](#pod-gate-for-model-servers-amphora-does-not-run-opt-in)
and stamped, the pool selects pods by labels only, every pod it selects was created at or after the stamp,
and at least one of them is ready; otherwise the request gets the same `403`. A name declared in two
namespaces is refused for every tenant, and so is a `ModelDeployment` name that another tenant's pool
declares. The audit record names the approved pools. The manager checks the pools again when pools, pods
or namespaces change and at least every ten minutes.

The gateway, not the proxy, picks the pod a request goes to. With the TLS sidecar,
`--pod-tls-gateway-clients` on the manager lets the listed gateway certificates (signed by each
tenant's `amphora-model-tls` CA) call serving pods directly, under the same check as the proxy: a
request must name exactly one model in the pod's own namespace, so one the gateway sends to another
tenant's pod is refused there. The sidecar takes that header from the gateway, so give the
certificate only to gateways that send every request through this check, and allow the gateway's
namespace to reach the sidecar port in the model-pod ingress policy. Model servers that Amphora did
not create (such as KServe or llm-d) have no sidecar. Their routes may pick a server by
`X-Gateway-Model-Name` (KServe's do; llm-d's payload processor sets it, and `X-Gateway-Base-Model-Name`,
from the body), which a client can also set where nothing overwrites it: every value of either header
must be the body's model or a model the check approves for the tenant on its own, or the request gets
`403`. The shipped configurations pass both headers to the check. Where a route picks one of these
servers by any other header the client can set, it can receive another tenant's approved request (see
`limitations.md`).

The controller labels the one pod of a deployment that is published as `status.endpoint` with
`amphora.amphora.sh/serving: "true"`; a pod that is starting, being checked, a release candidate,
rolled back or no longer ready never carries it. Select on it, together with
`amphora.amphora.sh/hijacked-by: <deployment name>`, in the gateway's pool, so the gateway reaches only
the version that passed the release checks. The label comes off before `status.endpoint` is cleared;
if it cannot be removed, the endpoint is still cleared and the removal is retried. During a gradual
rollout the new version, which passed the same checks, carries `amphora.amphora.sh/serving: "next"`
until it takes all traffic; it loses the label only after `status.rollout` is cleared. While a release
switches, the version that served until now keeps `"true"` until the new one has it; both passed the
release checks.
A pod that restarts together with the managers keeps its label until a manager has seen the restart
([details](install.md#when-a-machine-stops)).

The check also splits a rollout's traffic: on every `200` it returns `X-Amphora-Version`, `next` for
the rollout's share of requests (picked at random, as the proxy splits) and `current` otherwise, and
it sets it on every answer, so a value the client sent is replaced. Have the gateway set it on the
forwarded request too, and route it with a second pool that selects the new version, for example:

```yaml
# InferencePool "llm-next" selects amphora.amphora.sh/serving: "next" (and hijacked-by: llm).
rules:
- matches: [{path: {type: PathPrefix, value: /v1/}, headers: [{name: X-Amphora-Version, value: next}]}]
  backendRefs: [{group: inference.networking.k8s.io, kind: InferencePool, name: llm-next}]
- matches: [{path: {type: PathPrefix, value: /v1/}}]
  backendRefs: [{group: inference.networking.k8s.io, kind: InferencePool, name: llm}]
```

The gateway must choose the route after the check has added the header. A route
without the first rule sends the new version nothing; its rollout is then judged on no traffic, so
set `minRequests`. When a rollout ends, `status.rollout` is cleared and the check stops answering
`next` before the new version loses its label or is removed.

With `--pod-tls-gateway-clients` set, a rollout is judged on the counts of the new version's own
sidecar, which sees every request that reaches it from the proxy or a gateway (not on the proxy's
counts, which miss a gateway's requests), and `spec.rollout` is admitted without
`--proxy-metrics-port`. The sidecar counts each request it forwards from a client other than the
controller, and a `5xx` answer or none as a failure, and serves the totals at `/.amphora/counts` to
the controller's certificate only (`-counts-readers`). Counts that cannot be read roll the new version
back. A failure between the gateway and the pod, which never reaches the sidecar, is not counted.

`config/samples/gateway` with `config/gateway/istio` or `config/gateway/agentgateway` set all of this
up with Istio or agentgateway as the gateway ([install](install.md)); `make test-gateway` installs them
on a kind cluster (`GATEWAY=agentgateway` for agentgateway) and checks the access check, the labels and
a rollout and a rollback through the gateway. agentgateway passes on no `X-Forwarded-Client-Cert`: the
shipped policy builds one, `Subject="CN=<name>"`, from the client certificate its listener verified,
only when the name can be a namespace name, and sends no other client header to the check but
`Content-Type` and the two `X-Gateway-*` model headers. It runs the check before choosing a route, so the route can match `X-Amphora-Version`.
Its client certificate is mounted into the gateway pod and read from files, because a policy can only
name a Secret in its own namespace: a tenant allowed to write agentgateway policies could make the
gateway present that certificate to its own backends, where another tenant's sidecar still refuses the
request.

## Network policies

`config/networkpolicy/model-pod-ingress.yaml` restricts connections
to model pods to the `amphora-system` namespace, so a pod cannot bypass the proxy (and its
identity checks, tagging and audit) by calling a model pod's IP directly. Apply it in every
namespace that holds `ModelDeployment`s; it is not applied by the controller.

`config/networkpolicy/model-pod-egress.yaml` blocks every outbound
connection from model pods and idle pause-pool pods (DNS included), so a compromised or malicious
model image cannot send data out or fetch more code. Serving, the eval gate and health probes
are unaffected, because they all connect in. Apply it next to the ingress policy; a model server
that must reach something at start-up needs an extra policy allowing exactly that destination.

## Encrypted transport to model pods (opt-in)

With `--pod-tls-sidecar-image`, every serving pod carries a small TLS-terminating sidecar
(`amphora-podtls`) that accepts only callers presenting a certificate from the cluster CA with an
allow-listed identity (the proxy and the controller), then forwards to the model on loopback and
streams responses unbuffered. It also refuses (403) any request from the proxy that does not name
exactly one model in the pod's own namespace in its `X-Amphora-Model` header (the proxy sets it on
every request it forwards), so a request meant for another tenant never reaches the model even if it
is sent to the wrong pod. The controller's own calls to the pod it is checking are not subject to this.
The model image is untouched. The proxy and the controller's eval
gate reach pods over mutual TLS, verifying a per-tenant serving certificate
(`<namespace>.model.amphora.internal`) from the fixed-name Secret `amphora-model-tls` in each
tenant namespace, which cert-manager issues (`config/podtls`). A namespace without that Secret
fails closed: its pods stay in `ContainerCreating` instead of serving plaintext. Pair it with
`config/podtls/tenant/model-pod-ingress-tls.yaml` so only the sidecar port is reachable.

## Tenant isolation on shared GPUs

Admission webhooks on `ModelDeployment` and `PausePool` reject at create/update: a
regulated spec without a MIG `gpuFraction` or `allowedRegions`, malformed MIG profiles, and
slice/tenancy combinations that violate the tenancy matrix (such as `RegulatedMultiTenant` with
`gpuFraction: timeslice`). They reuse the scheduler's own rules.
Failure policy is `Fail`.

Which tenancy classes may share a node:

| Tenancy class | Shares a node with | GPU packing |
|---|---|---|
| `SingleTenant` | nobody | the whole node |
| `TrustedMultiTenant` | other `TrustedMultiTenant` models | MIG (the default, or a MIG profile in `gpuFraction`) or time-slicing (`gpuFraction: timeslice`) |
| `RegulatedMultiTenant` | other `RegulatedMultiTenant` models | MIG only; `gpuFraction` and `allowedRegions` required |

A model counts under these rules while it has a pod on the node, including the time an old version or a deleted
deployment takes to finish its requests. A pod that is removed by force (for example outside its allowed regions)
stops counting at once.

Time-slicing gives no guaranteed GPU memory or fault isolation between the models sharing a GPU, so
only use it between tenants that trust each other. With `gpuFraction: timeslice` (or no
`gpuFraction`) the scheduler counts 8 GiB of GPU memory per model. Ask for the GPU itself in
`spec.resources` (for example `nvidia.com/gpu: "1"` with the GPU Operator's time-slicing).

The scheduler places each model by best-fit GPU memory, only on a node with a free slice when
`spec.resources` asks for a MIG one (`nvidia.com/mig-*`). On a node with several GPUs, the
memory counted for a model that asks for no MIG slice (above) must be free on a single one; a model that asks for whole GPUs (for
example `nvidia.com/gpu: "2"`) needs that many unused ones. The scheduler enforces the same tenancy rules again at placement time, for the whole node, so a model never lands
beside a tenant it may not share hardware with. A node with an idle pool pod the model can take (below) is
chosen before other nodes that fit, under the same rules.

For faster starts, a `PausePool` keeps a fixed number of idle, node-pre-bound pods warm per
node/tenancy/slice. A scheduled deployment **hijacks** an idle pod in place (image swap plus a
model annotation read through the downward API), and the pool refills. If no pool has an idle
pod, the controller **cold-creates** a pod instead, counted by
`amphora_controller_cold_create_fallbacks_total`.

## Data residency

With `allowedRegions`, a model is placed only onto nodes whose standard
`topology.kubernetes.io/region` label is listed, failing closed (an unlabeled node never
matches). It is re-checked on every reconcile: if the spec changes or a node is relabeled so a
running deployment is out of region, its pod is deleted, traffic stops, and it is re-placed.

## Signed model images (opt-in)

Turned on with a trusted signer: a public key (`--image-signing-public-key`) or a keyless identity
(`--image-signing-oidc-issuer` with `--image-signing-identity` or `--image-signing-identity-regexp`, and
`--image-signing-trusted-root`). Every model image
must be pinned by digest (`image@sha256:...`; the webhook rejects anything else) and carry a
Sigstore signature bundle, attached to that digest as cosign v3.1 or newer writes it, that one of the
trusted signers made. A keyless signature must match the identity and issuer, carry a signed certificate
timestamp and be in the transparency log; it is checked against the trusted root file, without calling
Sigstore. Attestations on the same digest, such as build provenance, are not signatures: an image that
has only those counts as unsigned, even when the trusted signer made them. The controller checks this before any pod is created or hijacked, and
it **fails closed**: an unpinned image or an invalid signature is `Rejected`, a missing signature or
an unreachable registry leaves the deployment `Pending` (retried every 30s), and any pod it
has is deleted. An update is the exception: while an earlier, verified version is serving, the deployment stays `Serving`
with that version, and only the new one is held back (`Released=False`, reason `ReleaseBlocked`). The result is the `ImageVerified` condition and
`amphora_controller_image_verifications_total`. A passing check is kept until the spec changes.

## Signed model files (opt-in)

Turned on with `--model-verifier-image` and at least one trusted signer: a public key
(`--model-signing-public-key`, for `model_signing sign key`), CA certificates
(`--model-signing-certificate-roots`, for `model_signing sign certificate`, as NVIDIA signs its NGC
models) or a keyless identity (`--model-signing-oidc-issuer` with `--model-signing-identity` or
`--model-signing-identity-regexp`, and `--model-signing-trusted-root`, for `model_signing sign sigstore`).
A signature is accepted when any of them verifies it. A certificate signature must chain to a trusted
CA as of the signing certificate's start date (as the reference tool checks it, so a signature
outlives its short-lived certificate); a Sigstore certificate is accepted only keylessly, never through
the CA certificates. A keyless signature must match the identity and issuer and carry a transparency
log entry and a trusted timestamp. A deployment may set `spec.modelFiles` (a PersistentVolumeClaim, the
model directory in it and an [OpenSSF Model Signing](https://github.com/sigstore/model-transparency)
signature). Its pod gets an `amphora-modelverify` init container
that checks the directory against the signature before the model server starts: every file must be
listed with a matching SHA-256 and every listed file must exist; unsigned files, untrusted signers,
symlinks the signature does not allow and unsupported formats are refused. The server mounts only
the model directory, read-only, at `spec.modelFiles.mountPath` (default `/models`). Such a deployment
always gets a newly created pod, never a PausePool pod, since a running pod cannot gain an init
container. It **fails closed**: refused files make the deployment `Rejected`, its pod is deleted and a
new pod re-checks them after 5 minutes; a check that cannot run (for example unreadable files) is
retried by the kubelet and nothing starts meanwhile; `spec.modelFiles` without a trusted signer is
refused by the webhook and rejected by the controller. The result is the `ModelFilesVerified`
condition, `status.modelFilesDigest` (the signature's root digest) and
`amphora_controller_model_file_verifications_total`. `spec.modelFiles` is immutable.
Only the files in that directory are checked. So that the server cannot be pointed past them, a
deployment with `spec.modelFiles` is refused when `spec.args` or an inline `spec.env` value names
object storage (`s3://`, `s3a://`, `gs://`, `gcs://`, `az://`, `abfs(s)://`, `wasb(s)://`), the
addresses streaming loaders such as vLLM's `--load-format runai_streamer` read from; stream from
`spec.modelFiles.mountPath` instead. Weights from anywhere else (a model hub, an address in a
ConfigMap or Secret) are not checked ([limitations](limitations.md)).
A signature says who published the files, not that they are safe to run, so the check also refuses a
folder holding files a model server would run as code: Python files (`.py`, `.pyc`), which a server
runs with remote code turned on, and pickle-format weights (`.bin`, `.pt`, `.pth`, `.pkl`, `.pickle`,
`.ckpt`) beside `.safetensors` ones, where a server choosing a format by itself could load the pickle
copy. A pickle that starts with the protocol marker, and PyTorch's zip format, are also recognised by content
under any name ([limitations](limitations.md)), and a file
named `.safetensors` must start as one does (a header length and that much JSON), or the folder
is refused. This covers every file in the folder, including those the signature ignores. A folder with only
pickle weights passes. A deployment with `spec.modelFiles` is also refused when `spec.args` or an
inline `spec.env` setting turns on remote code (`--trust-remote-code`, `TRUST_REMOTE_CODE=true`,
`"trust_remote_code": true`; only an explicit off value such as `--no-trust-remote-code` or `=false`
is accepted). The cluster operator can allow remote code with the manager flag
`--allow-model-remote-code`: such settings and Python files are then accepted for every deployment,
and each passed check records how many Python files the folder held (`modelCodeFiles` in the audit
record). Pickle weights beside safetensors are refused either way.

## Pod gate for model servers Amphora does not run (opt-in)

Admission webhooks on pods, limited by their `namespaceSelector`
to namespaces labelled `amphora.amphora.sh/gate=enforce`, so model servers Amphora does not run
(a vLLM Deployment or KServe predictors) get the same checks. Pods are checked when
they are created (and images again when they change), so pods already running when a namespace is
labelled are not checked until they are re-created. Setting it up: [install](install.md). On AKS, v0.1.0-beta.2 and
earlier skip namespaces that carry AKS's own labels: see [On AKS](install.md#on-aks).
- **Since when:** the manager stamps each labelled namespace with the annotation
  `amphora.amphora.sh/gated-since` (the time it first saw the label, rounded up to the next second) and
  removes it when the label goes. The webhooks fail closed, so every pod created at or after that time
  went through the gate (or was created by the manager); a pod's creation time is set by the API
  server. Do not edit the annotation: only cluster administrators can, as with the label. A namespace
  whose label is removed and added again between two of the manager's reads keeps its old stamp.
  A namespace with a label that AKS uses for its own (`control-plane`, or `kubernetes.azure.com/managedby=aks`) gets no
  stamp, and loses the one it has, because AKS may keep the webhooks from being called there. In v0.1.0-beta.2 its pods
  counted as having gone through the gate ([On AKS](install.md#on-aks)). The manager has to see the label: if it was
  removed before you upgraded from v0.1.0-beta.2, or added and removed between two of the manager's reads, the old stamp
  stays, so re-create the pods that were created while the label was there.
- **Images:** with a trusted image signer, every container image of the pod (init, regular and
  ephemeral containers, on create and whenever an image changes) must be pinned by digest and signed
  by a trusted signer. A passing image is not re-checked for 10 minutes.
- **Location:** with the namespace annotation `amphora.amphora.sh/allowed-regions: "eu-west-1,..."`,
  every pod gets a required node affinity on `topology.kubernetes.io/region` (added to each of its
  existing required terms), and a pod that is not restricted to those regions, or is bound to a node
  outside them, is refused. An empty list allows no region. A pod that itself asks for another region
  (for example with a `nodeSelector`) is admitted, but both requirements then apply, so it stays
  `Pending` and never runs.
- **Record:** with the audit record on, every decision (allow or deny, reason, user, images, owner) is
  an entry of kind `pod.admission`; dry runs are not recorded. A pod whose decision cannot be queued,
  or that arrives while the record has gone unwritten for 5 minutes, is refused.
- **Model files:** a pod declares the files its server loads with three annotations:
  `amphora.amphora.sh/model-volume` (a volume of the pod), `amphora.amphora.sh/model-path` (the model
  directory) and `amphora.amphora.sh/model-signature` (its OpenSSF Model Signing signature, outside
  the directory), both relative to the volume root. The gate appends the same verification init
  container `amphora-modelverify` that deployments with `spec.modelFiles` get, after every other init
  container, so files fetched by an earlier init container (such as KServe's storage initializer)
  are checked too; if the files do not match, the server never starts. The pod is refused unless
  nothing that runs after the check can change or reach beyond the files: every container, sidecar,
  ephemeral container or later init container that mounts the volume must mount it read-only and
  only at the model directory or below; no ordinary init container may follow the check; the check
  itself must be unchanged; no second volume may use the same claim; and the declaration cannot
  change on a running pod; and none of those containers may name object storage (the schemes listed
  under [signed model files](#signed-model-files-opt-in)) in its command, args or inline env values
  (init containers before the check may: they fetch what it checks), or turn on remote code in them
  (unless the manager has `--allow-model-remote-code`). Declaring model files requires a
  trusted model signer and `--model-verifier-image`; that image is not sent to image verification. With the namespace
  annotation `amphora.amphora.sh/require-model-files: "true"`, every pod must declare its files.
  With the audit record on as well, every run of the check in such a pod is an entry of kind
  `model-files.verification` (pass with the files' root digest, refuse with the reason, or error),
  recorded once per run (the pod's `amphora.amphora.sh/model-files-recorded` annotation holds the
  last recorded run). Only the exact check the gate adds, in an enforced namespace, is recorded, so a
  pod cannot put a result of its own in the record.
- It **fails closed**: an unsigned or unverifiable image, an unconfirmable region, unprotected model
  files or an unavailable record refuses the pod, and the webhooks use `failurePolicy: Fail`, so while the manager is down no
  pod can be created in an enforced namespace (other namespaces are not affected). Pods the manager
  itself creates are exempt, since the controller already checks them; the manager finds its own
  identity with a SelfSubjectReview at startup.
- `config/networkpolicy/gated-namespace-egress.yaml` blocks outbound connections from every pod of an
  enforced namespace; apply it there (it is not applied by the manager).
