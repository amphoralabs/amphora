# Amphora

**AI security gate for Kubernetes**

Amphora is an open-source Kubernetes operator and proxy that enforces security controls on AI model
serving in shared GPU clusters: who can reach each model, which tenants may share hardware, where a
model is allowed to run, and whether a new version may take traffic. Every check fails closed.

- **Access:** with client authentication enabled, callers present certificates and a tenant can
  reach only its own models. Another tenant's model, a spoofed tenant header and another tenant's
  nonexistent model all get the same `403`.
- **Isolation:** each deployment declares a tenancy class. Admission webhooks and the scheduler
  both enforce which classes may share a node or a GPU (MIG or time-slicing). With the shipped network
  policy, model pods are reachable only through the proxy, optionally over mutual TLS.
- **Residency:** models are placed only on nodes in their allowed regions. A deployment that drifts
  out of region is evicted and re-placed.
- **Image signatures (opt-in):** with a trusted public key configured, a model image runs only if it
  is pinned by digest and that digest is signed by the key.
- **Pod gate for other model servers (opt-in per namespace):** in a namespace labelled
  `amphora.amphora.sh/gate=enforce`, every pod (from a Deployment, KServe, OpenShift AI or anything else)
  must pass the same image signature check, is kept to the namespace's allowed regions, can have its
  model files checked against their signature before it starts, and every decision is recorded.
- **Model file signatures (opt-in):** a deployment can name model files on a volume and their OpenSSF
  Model Signing signature. The server starts only after every file has been checked against the
  signature, and it sees the files read-only.
- **Audit record (opt-in):** every request the proxy allows or refuses, and every decision the controller
  makes, goes into a hash-chained, signed record kept in an S3 Object Lock bucket. A model goes live only
  once its promotion is written there, and the proxy stops serving if it cannot keep its record current.
- **Release:** a new pod takes traffic only after passing a health probe and canary prompts
  (exact, normalized, contains, regex, numeric or JSON answers, optionally "N of M must pass"). Failures roll back, and repeated failures pause promotion until an operator approves.

> Status: **early development, not production-ready.** The control path works end to end on a
> real Kubernetes cluster (admission, placement, pod assignment, quality gate, routing), but it
> has only ever run against a GPU-less stub model: nothing here has been validated on real GPUs,
> MIG, or large models yet, and the storage/streaming layer is not built. See
> [What works today](#what-works-today) and the [roadmap](#roadmap).

## Architecture

```mermaid
flowchart TB
    Client([Inference request])

    subgraph Proxy["1 · Proxy"]
        Registry["Warm-target registry + connection deferral<br/>(follows ModelDeployment status)"]
    end

    subgraph Controller["2 · Controller + admission webhooks"]
        Webhook["Validating webhooks<br/>(tenancy matrix §4)"]
        Reconcile["ModelDeployment reconciler<br/>place → assign pod → eval gate"]
        Pool["PausePool reconciler<br/>keeps idle pods warm"]
    end

    subgraph Scheduler["3 · Packing Scheduler"]
        Matrix["Node capacity registry +<br/>tenancy isolation matrix (§4)"]
    end

    subgraph Pod["Serving pod"]
        NV["hijacked from a PausePool,<br/>or cold-created if none idle"]
    end

    subgraph Storage["4 · Storage / Streaming layer — not started"]
        S[NVMe → VRAM mmap stream]
    end

    subgraph Audit["Audit record (opt-in)"]
        Bucket["Hash-chained, signed segments<br/>in an S3 Object Lock bucket"]
    end

    Client --> Proxy
    Proxy -- "model is Serving → route" --> Pod
    Webhook -. "admits create/update" .-> Reconcile
    Reconcile -- "PlacementRequest" --> Scheduler
    Scheduler -- "node + packing mode" --> Reconcile
    Reconcile -- "hijack idle pod / cold-create" --> Pod
    Pool -- "creates idle pods" --> Pod
    Reconcile -- "status: Serving + endpoint" --> Proxy
    Pod -. "mmap load (planned)" .-> Storage
    Proxy -. "every access decision" .-> Audit
    Reconcile -. "every phase change;<br/>promotion written first" .-> Audit

    classDef built fill:#d4f7dc,stroke:#2f9e44,color:#1b4332;
    classDef planned fill:#f1f3f5,stroke:#adb5bd,color:#495057,stroke-dasharray: 4 3;
    class Proxy,Controller,Scheduler,Pod,Audit built;
    class Storage planned;
```

A **Cost & Audit Plane** cuts across all four components in the Technical Specification. Today the
proxy tags each routed request with model/tenant headers, and the proxy and controller write every
decision they make to a tamper-evident audit record (opt-in). Cost accounting and region tagging are
not built.

The Proxy and Controller are decoupled through the `ModelDeployment` status rather than a
separate RPC channel: the controller publishes `status.endpoint` only while a deployment is
`Serving`, and the proxy (run with `-sync-from-cluster`) watches those objects. There is no
gRPC link, so there is also no proxy → controller wakeup path yet (nothing scales to zero).

## What works today

All of this is covered by unit/envtest tests and a kind-cluster end-to-end suite
(`make test-e2e`, 45 specs, also run in CI; `make test-deploy` additionally installs the shipped
manifests with a real cert-manager, and `make test-objectlock` runs the audit store against a real
MinIO server):

- **`ModelDeployment` CRD** (`amphora.amphora.sh/v1alpha1`) with an immutable `tenancyClass`
  (`SingleTenant` / `TrustedMultiTenant` / `RegulatedMultiTenant`), `gpuFraction` (MIG profile),
  `allowedRegions`, and `evalGate`.
- **Admission webhooks** (`ModelDeployment`, `PausePool`) that reject at create/update: a
  regulated spec without a MIG `gpuFraction` or `allowedRegions`, malformed MIG profiles, and
  slice/tenancy combinations that violate the §4 matrix. They reuse the scheduler's own rules.
  Failure policy is `Fail`.
- **Packing Scheduler**: best-fit VRAM bin-packing that independently enforces the tenancy
  isolation matrix at placement time (defense in depth with the webhook).
- **Data residency** (`allowedRegions`): placement only onto nodes whose standard
  `topology.kubernetes.io/region` label is listed, failing closed (an unlabeled node never
  matches). It is re-checked on every reconcile: if the spec changes or a node is relabeled so a
  running deployment is out of region, its pod is deleted, traffic stops, and it is re-placed.
- **Pause-pod pool**: a `PausePool` CRD keeps a fixed number of idle, node-pre-bound pods warm per
  node/tenancy/slice. A scheduled deployment **hijacks** an idle pod in place (image swap plus a
  model annotation read through the downward API), and the pool refills. If no pool has an idle
  pod, the controller **cold-creates** a pod instead, counted by
  `amphora_controller_cold_create_fallbacks_total`.
- **Eval gate** before any traffic flip: the pod must be Ready and pass a health probe within
  `timeoutMillis`, and, if `canaryConfigMapRef` is set, answer its canary prompts
  (`/v1/completions`, temperature 0) within `canaryTimeoutMillis` (default 10s; set
  `servedModelName` if the server registers the model under a name other than the deployment's).
  The ConfigMap's `canaries.json` is an array of canaries (all must pass) or
  `{"min_passing": N, "canaries": [...]}`. Each canary has a `prompt`, optional `max_tokens`, and a
  `match` (answers are whitespace-trimmed first):
  - `exact` (default): equals `expected`, or one of `any_of`;
  - `normalized`: equal after lower-casing, collapsing whitespace and dropping surrounding quotes and
    trailing punctuation (`any_of` allowed);
  - `contains`: the normalized answer contains the normalized `expected` (or one of `any_of`);
  - `regex`: the whole answer matches the RE2 pattern in `expected`;
  - `number`: the answer is a number within `tolerance` of `expected`;
  - `json`: the answer (optionally in a ```` ``` ```` fence) is JSON containing `expected_json`: every
    expected field present and matching, arrays equal element by element, numbers within `tolerance`.

  A canary set that cannot be checked as written (unknown match, invalid pattern, `min_passing` out of
  range) fails the gate. A canary the pod cannot answer (error status, bad reply, deadline) fails the
  gate whatever `min_passing` allows; only wrong answers count against it.
  `QualityVerified` reports how many canaries passed.
- **Checkers** (your own tests): the operator registers checker services with the manager
  (`--checker name=url`, repeatable, http or https; `--checker-ca` for a private CA), and a deployment
  selects one with `spec.evalGate.checker: name` (admission refuses a name that is not registered).
  After the canaries, if any, the controller asks, the checker judges, within `checkerTimeoutMillis`
  (default 30s):
  1. `POST <url>/v1/cases` with `{"apiVersion": "amphora.sh/checker/v1", "deployment": {namespace,
     name, generation, image, servedModelName, modelFilesDigest}}`; the checker replies
     `{"cases": [{"id", "prompt", "max_tokens"?}]}` (1 to 50 cases, unique ids).
  2. The controller sends each prompt to the candidate pod (`/v1/completions`, temperature 0); the
     checker never reaches the pod, so the pod's network policy and TLS sidecar stay as they are.
  3. `POST <url>/v1/verdict` with the deployment and `{"answers": [{"id", "answer"}]}`; the checker
     replies `{"passed": true|false, "score"?: number, "summary"?: "..."}`.

  Anything else fails the gate like a failed canary: an unregistered checker, an error status, a
  redirect, a reply over 1 MiB or with unknown fields, invalid cases, a prompt the pod cannot answer,
  a verdict without `passed`, or the deadline. A pass sets `QualityVerified` to `CheckerPassed`, and
  the promotion's audit entry records the checker, its summary and score, and a SHA-256 of the cases
  and answers exchanged.
  It **fails closed**: a failed pod is deleted, and
  after 3 consecutive failures promotion pauses until an operator approves. Without canaries only
  latency is checked and `QualityVerified` stays `False`.
- **Safe replacement of a serving model**: a change to the spec of a `Serving` deployment (new image,
  gate settings, resources) is never applied to the pod in service. The controller places a new pod
  (`<name>-serve-<generation>`, labelled `amphora.amphora.sh/role: candidate`, shown in
  `status.candidatePod`) beside the serving one, verifies its image and model files, and runs the full
  eval gate on it while the old version keeps serving. Only when it passes, and its promotion is
  recorded, does `status.endpoint` switch to it in one update; the old pod is then deleted with its
  normal grace period, so requests it is answering can finish. If the new version fails, it is removed
  and the old one keeps serving (condition `Released=False`, reason `ReleaseFailed`), and it is
  retried after 5s; after 3 failures the release pauses until an operator approves, and a newer spec
  gets fresh attempts. A newer spec during a release replaces the candidate. A new pod is always
  created, never taken from a pause pool, and both pods need room at once: without it the release
  waits (`ReleaseBlocked`) and the old version keeps serving. A residency change is not a release: an
  out-of-region pod is still removed at once.
- **Gradual rollout** (`spec.rollout`): a new version that passed the gate, and whose promotion is
  recorded, first gets only part of the traffic: `steps` are the percentages it receives in turn (for
  example `[10, 50]`), each for `stepSeconds` (default 60) and, with `minRequests`, until it has
  answered that many requests; after the last step it takes all traffic. The proxy splits requests
  between the two versions (`status.rollout` holds the new version's endpoint and share) and counts
  each version's requests and failures (a 5xx answer, or none) in
  `amphora_proxy_upstream_responses_total`. Every 5s the controller reads those counts from every
  Ready proxy pod, over the proxy's plain-HTTP metrics listener (`-metrics-addr` on the proxy,
  `--proxy-metrics-port` on the manager, which then admits `spec.rollout`). If more than
  `maxErrorPercent` (default 5) of the new version's requests have failed since the rollout began, it
  is rolled back: traffic leaves it before it is removed, and the release counts as failed (retried,
  then paused after 3 failures). It **fails closed**: counts that cannot be read from every Ready
  proxy pod, or a new version that stops being ready, roll it back too. After a manager restart the
  current step starts over, because the counts are kept in memory.
- **Proxy** with connection deferral (requests for a model that exists but is not warm yet are held
  open rather than failed; a model that does not exist is an immediate `404`, and the number of
  parked requests is capped per model and overall, shedding load with `503` + `Retry-After`),
  namespace-qualified model keys (`X-Amphora-Model: <namespace>/<name>`), and routing only
  to deployments that have passed the gate.
- **Client identity at the proxy** (spec §5 Spoofing/Repudiation). With `-tls-cert`, `-tls-key` and
  `-tls-client-ca`, callers must present a certificate signed by that CA. The tenant is taken from
  the verified certificate's common name, not the `X-Amphora-Tenant` header, and a tenant may only
  reach models in its own namespace (`<tenant>/<name>`): another tenant's model, a spoofed tenant
  header, and a nonexistent model of another tenant all get the same `403`, and a caller with no
  certificate gets `401`. The serving certificate is re-read on change, so cert-manager rotation
  needs no restart. `/healthz` and `/metrics` stay reachable without a client certificate.
  Without `-tls-client-ca` the proxy logs that the tenant header is client-asserted.
- **Encrypted, authenticated transport to model pods** (opt-in, spec §5): with
  `--pod-tls-sidecar-image`, every serving pod carries a small TLS-terminating sidecar
  (`amphora-podtls`) that accepts only callers presenting a certificate from the cluster CA with an
  allow-listed identity (the proxy and the controller), then forwards to the model on loopback and
  streams responses unbuffered. The model image is untouched. The proxy and the controller's eval
  gate reach pods over mutual TLS, verifying a per-tenant serving certificate
  (`<namespace>.model.amphora.internal`) from the fixed-name Secret `amphora-model-tls` in each
  tenant namespace, which cert-manager issues (`config/podtls`). A namespace without that Secret
  fails closed: its pods stay in `ContainerCreating` instead of serving plaintext. Pair it with
  `config/podtls/tenant/model-pod-ingress-tls.yaml` so only the sidecar port is reachable.
- **Model-pod ingress policy**: `config/networkpolicy/model-pod-ingress.yaml` restricts connections
  to model pods to the `amphora-system` namespace, so a pod cannot bypass the proxy (and its
  identity checks, tagging and audit) by calling a model pod's IP directly. Apply it in every
  namespace that holds `ModelDeployment`s; it is not applied by the controller.
- **Model image signature verification** (opt-in, `--image-signing-public-key`): every model image
  must be pinned by digest (`image@sha256:...`; the webhook rejects anything else) and carry a
  Sigstore signature bundle, attached to that digest as cosign v3 writes it, that verifies against
  the configured public key. The controller checks this before any pod is created or hijacked, and
  it **fails closed**: an unpinned image or an invalid signature is `Rejected`, a missing signature or
  an unreachable registry leaves the deployment `Pending` (retried every 30s), and in every case a
  pod already running the deployment is deleted. The result is the `ImageVerified` condition and
  `amphora_controller_image_verifications_total`. A passing check is kept until the spec changes.
- **Model file signature verification** (opt-in, `--model-signing-public-key` and
  `--model-verifier-image`): a deployment may set `spec.modelFiles` (a PersistentVolumeClaim, the model
  directory in it and an [OpenSSF Model Signing](https://github.com/sigstore/model-transparency)
  signature made with `model_signing sign key`). Its pod gets an `amphora-modelverify` init container
  that checks the directory against the signature before the model server starts: every file must be
  listed with a matching SHA-256 and every listed file must exist; unsigned files, untrusted keys,
  symlinks the signature does not allow and unsupported formats are refused. The server mounts only
  the model directory, read-only, at `spec.modelFiles.mountPath` (default `/models`). Such a deployment
  always gets a newly created pod, never a PausePool pod, since a running pod cannot gain an init
  container. It **fails closed**: refused files make the deployment `Rejected`, its pod is deleted and a
  new pod re-checks them after 5 minutes; a check that cannot run (for example unreadable files) is
  retried by the kubelet and nothing starts meanwhile; `spec.modelFiles` without a configured key is
  refused by the webhook and rejected by the controller. The result is the `ModelFilesVerified`
  condition, `status.modelFilesDigest` (the signature's root digest) and
  `amphora_controller_model_file_verifications_total`. `spec.modelFiles` is immutable.
- **Pod gate** (opt-in per namespace): admission webhooks on pods, limited by their `namespaceSelector`
  to namespaces labelled `amphora.amphora.sh/gate=enforce`, so model servers Amphora does not run
  (a vLLM Deployment, KServe or OpenShift AI predictors) get the same checks:
  - **Images:** with `--image-signing-public-key`, every container image of the pod (init, regular and
    ephemeral containers, on create and whenever an image changes) must be pinned by digest and signed
    by the key. A passing image is not re-checked for 10 minutes.
  - **Location:** with the namespace annotation `amphora.amphora.sh/allowed-regions: "eu-west-1,..."`,
    every pod gets a required node affinity on `topology.kubernetes.io/region` (added to each of its
    existing required terms), and a pod that is not restricted to those regions, or is bound to a node
    outside them, is refused. An empty list allows no region.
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
    change on a running pod. Declaring model files requires `--model-signing-public-key` and
    `--model-verifier-image`; that image is not sent to image verification. With the namespace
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
- **Audit record** (opt-in, `--audit-signing-key` on the manager and the proxy): each process appends
  its decisions to its own hash-chained record. Entries are sealed into numbered segments, each signed
  with an Ed25519 key, so a changed, removed or reordered entry breaks verification. Entries hold
  metadata only, never request or response content. Segments go to an S3-compatible bucket with Object
  Lock (`--audit-s3-bucket`), each locked in compliance mode for `--audit-retention` (default one
  year); a component refuses to start against a bucket without Object Lock.
  - **Proxy:** one entry per request, allowed or refused: model, tenant (and whether it came from a
    verified certificate), method, path without the query string, client address, outcome and reason.
    A request is forwarded only once its entry is queued. Entries are written every 2s; if they have
    gone unwritten for `--audit-max-unwritten` (default 5 minutes) or the queue (`--audit-max-pending`)
    is full, new requests get `503` + `Retry-After` until the store is back. Refusals are never held
    back. `--audit-fail-open` serves those requests instead and counts them in
    `amphora_proxy_audit_unrecorded_requests_total`; `amphora_proxy_audit_degraded` is `1` while
    requests cannot be recorded.
  - **Controller:** every phase change of a deployment with its reason, image signature passes, model
    file verification passes and refusals (a promotion also names the verified model files' digest), and
    promotion approvals. A **promotion to `Serving` is written and confirmed before traffic may reach
    the pod**: while the store cannot be written, a pod that passed the eval gate stays `Warming`
    (condition `PromotionRecorded=False`, reason `AuditUnavailable`) and is retried every 10s. Models
    already serving keep serving, and decisions that stop traffic (rollback, eviction, rejection)
    never wait for the store.

  `amphora-audit verify` checks a record independently and reports any segment that was overwritten,
  marked deleted or not locked. Failures to queue an entry are counted in
  `amphora_controller_audit_record_failures_total` and `amphora_proxy_audit_record_failures_total`.

  `amphora-audit report` (same `-dir` or `-s3-*` flags and `-public-key` as `verify`) verifies the
  record and then reports what it shows, for everything or one `-namespace` or `-deployment`, over an
  optional `-since`/`-until` period: whether the record verified (chain by chain), every decision
  about each deployment in time order (versions promoted, with the checks they passed and the model
  files' digest; versions refused, rolled back or paused; traffic shares during a rollout; operator
  approvals), requests per model through the proxy (allowed, refused by reason, callers, and how many
  callers' tenant came from the header rather than a certificate) and the pod gate's decisions
  (counts, and every refusal in full). `-format markdown` (default) is for people, `-format json` for
  tools; `-o` writes to a file. A record that does not verify still gets a report, which says so on
  top and marks every decision read from a damaged chain *unverified*, and the command exits 1.
- **Model-pod egress policy**: `config/networkpolicy/model-pod-egress.yaml` blocks every outbound
  connection from model pods and idle pause-pool pods (DNS included), so a compromised or malicious
  model image cannot send data out or fetch more code. Serving, the eval gate and health probes
  are unaffected, because they all connect in. Apply it next to the ingress policy; a model server
  that must reach something at start-up needs an extra policy allowing exactly that destination.

## Known limitations

- **No real-GPU validation.** The e2e uses a stub model server and maps the `nvidia`
  RuntimeClass to `runc`. MIG, time-slicing, and vLLM behavior are untested.
- **GPU allocation is opt-in and unvalidated on real hardware.** `spec.resources` on `ModelDeployment`
  and `PausePool` is passed verbatim to the model container (for example `nvidia.com/gpu: 1`, or
  `nvidia.com/mig-1g.10gb: 1` with the mixed MIG strategy; use the name your GPU Operator exposes).
  Without it the pods request nothing, `gpuFraction` is placement policy only, and the admission
  webhook warns. Resources are immutable on a running pod, so a deployment hijacks a pool pod only
  when the resources are identical; otherwise it cold-creates. Set requests equal to limits (and
  cpu and memory) for Guaranteed QoS. A pod the kubelet rejects (resource unavailable) is kept 30s
  as evidence, shown as `Pending`/not Ready, then replaced; it does not trip the eval-gate breaker.
  Tested with a fake extended resource on envtest only; no real GPU or device plugin was involved.
- **A model is configured entirely by its image.** `ModelDeployment` exposes only `image` (plus
  tenancy, placement and gate settings): no command-line arguments, environment, volumes, resources
  or service account. A hijacked pod's container spec is immutable, so these cannot be injected at
  hijack time. A server such as vLLM therefore needs a derived image with its arguments and weights
  baked in. Private registries work only through `imagePullSecrets` on the tenant namespace's
  `default` ServiceAccount, which the pods use.
- **Residency depends on node labels and is narrow.** Nodes must carry
  `topology.kubernetes.io/region`; without it, region-constrained deployments stay `Pending`.
  Eviction when a deployment drifts out of region is abrupt (no drain), and only
  `ModelDeployment` placement is covered (not failover across clusters, which does not exist yet).
- **Scheduler state is in memory.** After a controller restart (or a new leader), the scheduler's
  placements are rebuilt from the cluster before the first placement decision: every running
  deployment is re-adopted at the node its pod actually occupies, validated against the same
  tenancy, region and capacity rules, and one that no longer fits is evicted and re-placed. The
  state itself is not persisted, so this relies on pod labels and node state being readable, and
  there is no handoff of scheduler state between replicas.
- **Quality checking is rule-based.** Canaries are matched by the rules above; embedding-similarity and
  judge-model matchers are not implemented. Canaries are sent one at a time to `/v1/completions`.
- **Pools are per-namespace by construction**, and statically sized. A Pod cannot move between
  namespaces, so a pause pod created for one tenant can never be hijacked for another; size
  `PausePool`s per tenant rather than expecting sharing. There is no predictive sizing.
- **Transport to model pods is plaintext unless the TLS sidecar is enabled** (it is opt-in and
  needs cert-manager and a per-namespace serving certificate). With it, identity is **per tenant
  namespace, not per pod**: a compromised pod holds its namespace's serving key and can impersonate
  that tenant's other pods (never another tenant's, and the proxy only routes a tenant's models to
  that tenant). It also adds a loopback hop and a small container per pod. The controller and
  scheduler share a process and proxy <-> controller goes through the Kubernetes API, so there is
  no further internal hop to secure.
- **Scale-to-zero and a proxy -> controller wakeup are not built, by design.** The proxy never
  calls the controller; it only watches `ModelDeployment` status. If scale-to-zero is added, a wakeup
  should be signalled through the Kubernetes API (for example a field or annotation the controller
  watches, written with a narrowly scoped RBAC rule) rather than a new network listener on the
  controller: the API server already provides mutual TLS, authentication and authorization, and a
  hand-built RPC channel would be a new spoofable endpoint ([#30](https://github.com/amphoralabs/amphora/issues/30)).
- **Image verification is key-based only.** One public key is trusted; keyless (certificate identity)
  signatures, several keys, and cosign's older `.sig` tag format are not supported. Only the model
  image is checked, not the pause image of pool pods or the TLS sidecar image. An image is checked
  when its spec generation is first seen, not again later, so revoking a key does not stop a deployment
  that already passed until its spec changes. Registry credentials come from the manager's Docker config
  (`DOCKER_CONFIG`), not from tenant `imagePullSecrets`.
- **Pod gate limits.** Whoever can change a namespace's labels and annotations can turn the gate off or
  widen its regions for that namespace: keep that to cluster administrators. Regions are checked when a
  pod is admitted; a node whose region label changes later does not evict pods already running on it
  (deployments Amphora runs are evicted and re-placed). The gate does not route their traffic through
  the proxy. For model files it checks what a pod declares and that nothing in the pod can change those
  files after the check; which files the server actually loads is its own configuration, and a volume
  that something outside the pod can write to (a shared claim, NFS) can change after the check.
- **Model file verification limits.** One ECDSA public key is trusted; signatures made with a
  certificate or keylessly (Sigstore), the `blake3` and sharded serializations, and the pre-1.0 format
  are refused. Files are checked once, when the pod starts: the volume is mounted read-only in the
  pod, but another workload that can write to the same volume could change files afterwards, so give
  only the publishing process write access. Serving pods are bound to a node directly (no scheduler),
  so the claim must already be bound and reachable from that node (for example a ReadOnlyMany or
  ReadWriteMany network volume); a `WaitForFirstConsumer` claim that is not yet bound never binds.
  The init container runs as UID 65532, so the files must be readable by it.
- **Audit record limits.** The signing key is a file each component reads (no KMS or HSM), and anyone
  holding it can sign new segments, though not change ones already locked in the bucket. A chain that
  ends without a `chain.stop` entry (crash, or the record could not be written before shutdown) may be
  missing its last entries, and verification says so. The proxy records its decision to forward a
  request, not the model's response or its status code. Queued entries are held in memory: size
  `--audit-max-pending` for your request rate (the default, 100,000 entries, covers 5 minutes at about
  330 requests per second). `--audit-dir` writes to a local directory with no protection against
  deletion; use it for testing only.
- **Client authentication is certificate-only** (no OIDC or API keys), and the tenant must equal
  the model's namespace. A single client certificate cannot span several tenants.
- cert-manager issuance of the webhook, PKI and per-tenant serving certificates is exercised
  only by `make test-deploy` against cert-manager v1.21.2 (pinned, fetched over the network); the
  main e2e mints its own certificates.
- The shipped install (`config/samples/podtls`: manager, proxy, webhook, PKI, TLS sidecar) is
  deployed and checked by `make test-deploy` (a separate CI job) on a single-node kind cluster
  with no real GPU. The tag-triggered release workflow (manager, proxy, podtls and modelverify images, signed,
  with SBOMs) has not been run yet.

## Install

> Early development: this is the path `make test-deploy` exercises on a single-node kind cluster with
> a stub model. It has been run against the published images of `v0.1.0-alpha.1` and
> `v0.1.0-alpha.2`, and the release workflow now repeats it after publishing every tag. It has not
> been run on real GPUs or a multi-node cluster. The current pre-release is `v0.1.0-alpha.2`.

**Prerequisites**
- Kubernetes 1.34 or newer (OpenShift 4.21 or newer). CI runs the controller tests against 1.34 and
  the kind e2e and deploy tests against the newest version kind ships.
- [cert-manager](https://cert-manager.io) (the webhook, and the optional TLS sidecar, get their
  certificates from it; tested with v1.21.2).
- GPU nodes labeled `amphora.amphora.sh/gpu-vram-mb=<MiB>` (and `amphora.amphora.sh/gpu-mig-capable=true`
  where MIG is available). Add the standard `topology.kubernetes.io/region` label if you use
  `allowedRegions`: nodes without it never match a region-constrained deployment.
- A `RuntimeClass` named `nvidia` (for example from the NVIDIA GPU Operator). Pods the controller
  creates request it.
- Optional but recommended: a CNI that enforces `NetworkPolicy`.

**1. Install the operator and proxy.** Reference the release you want (the images are published to
`ghcr.io/amphoralabs/amphora`, `amphora-proxy`, `amphora-podtls` and `amphora-modelverify`). Use `config/samples/podtls` for
mutual TLS to model pods, or `config/default` for plaintext:

```yaml
# kustomization.yaml
resources:
- https://github.com/amphoralabs/amphora//config/samples/podtls?ref=v0.1.0-alpha.2
images:
- {name: controller, newName: ghcr.io/amphoralabs/amphora, newTag: v0.1.0-alpha.2}
- {name: proxy, newName: ghcr.io/amphoralabs/amphora-proxy, newTag: v0.1.0-alpha.2}
patches:
- target: {kind: Deployment, labelSelector: control-plane=controller-manager}
  patch: |-
    - op: add
      path: /spec/template/spec/containers/0/args/-
      value: --pod-tls-sidecar-image=ghcr.io/amphoralabs/amphora-podtls:v0.1.0-alpha.2
```

`kubectl apply -k .`, then wait for `deployment/amphora-controller-manager` and `deployment/amphora-proxy`
in `amphora-system` to become Available.

**2. Prepare each tenant namespace.** With the TLS sidecar, pods mount a fixed-name Secret and stay
in `ContainerCreating` until it exists (first command). The network policies apply either way:

```bash
NS=team-a
sed "s/NAMESPACE/$NS/g" config/podtls/tenant/serving-certificate.yaml | kubectl apply -n "$NS" -f -
kubectl apply -n "$NS" -f config/podtls/tenant/model-pod-ingress-tls.yaml   # or config/networkpolicy/ without TLS
kubectl apply -n "$NS" -f config/networkpolicy/model-pod-egress.yaml        # with or without TLS
```

**3. Deploy a model.** Create a `ModelDeployment` in the tenant namespace, then send requests to the
`amphora-proxy` Service with `X-Amphora-Model: <namespace>/<name>`. For client authentication at the
proxy, give it `-tls-cert`, `-tls-key` and `-tls-client-ca`; the tenant is then taken from the client
certificate's common name.

**Optional: require signed model images.** Sign each model image by digest with cosign v3 and give the
manager the public key:

```bash
cosign generate-key-pair                      # once; keep cosign.key secret
cosign sign --key cosign.key registry.example/models/llm@sha256:<digest>
kubectl create configmap amphora-image-signing -n amphora-system --from-file=cosign.pub
```

Then add `--image-signing-public-key=/etc/amphora/signing/cosign.pub` to the manager's arguments and mount
the ConfigMap at `/etc/amphora/signing`. For a private registry, mount a Docker config Secret into the
manager and set `DOCKER_CONFIG` to its directory. From then on, `spec.image` must be pinned by digest.
Verification needs only the key and the registry: no transparency-log entry is required, so it also
works where the public Sigstore services are unreachable.

**Optional: require signed model files.** Sign the model directory with the OpenSSF tool and give the
manager the public key and the verifier image:

```bash
pip install model-signing
openssl ecparam -name prime256v1 -genkey -noout -out model.key     # keep model.key secret
openssl ec -in model.key -pubout -out model.pub
model_signing sign key models/llm --private_key model.key --signature models/llm.sig
kubectl create configmap amphora-model-signing -n amphora-system --from-file=model.pub
```

Add `--model-signing-public-key=/etc/amphora/model-signing/model.pub` and
`--model-verifier-image=ghcr.io/amphoralabs/amphora-modelverify:<version>` to the manager's arguments
and mount the ConfigMap at `/etc/amphora/model-signing`. Then put the directory and its signature on a
volume and name them in the deployment, pointing the server at the mount path:

```yaml
spec:
  modelFiles:
    persistentVolumeClaim: model-store
    path: models/llm
    signaturePath: models/llm.sig     # outside path
    mountPath: /models                # e.g. vllm serve /models
```

**Optional: keep an audit record.** Create a signing key and a bucket with Object Lock enabled (on AWS:
`aws s3api create-bucket --object-lock-enabled-for-bucket ...`), then give the manager the key:

```bash
amphora-audit keygen -out audit               # writes audit.key (secret) and audit.pub
kubectl create secret generic amphora-audit-key -n amphora-system --from-file=audit.key
```

Mount the Secret at `/etc/amphora/audit` in the manager and the proxy, and add
`--audit-signing-key=/etc/amphora/audit/audit.key` and `--audit-s3-bucket=<bucket>` (plus
`--audit-s3-endpoint`, `--audit-s3-region` and `--audit-s3-prefix` as needed) to both. Each process writes
its own chain, so the two can share the key and the bucket. Bucket credentials come from `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`
(for example from a Secret) or the pod's cloud identity. Both need `s3:PutObject`,
`s3:PutObjectRetention`, `s3:GetObject`, `s3:GetObjectVersion`, `s3:ListBucket`, `s3:ListBucketVersions` and
`s3:GetBucketObjectLockConfiguration` on the bucket; a verifier needs the read ones plus `s3:GetObjectRetention`.
Anyone with `audit.pub` and read access can check the record:

```bash
amphora-audit verify -s3-bucket <bucket> -s3-endpoint s3.amazonaws.com -public-key audit.pub
# what the record shows for one namespace over a quarter, after verifying it
amphora-audit report -s3-bucket <bucket> -s3-endpoint s3.amazonaws.com -public-key audit.pub \
  -namespace team-a -since 2026-01-01 -until 2026-04-01 -o team-a-q1.md
```

`make build-audit` builds `amphora-audit`.

### Verifying a release
Images are signed keyless with cosign and each release carries a CycloneDX SBOM per image:

```bash
cosign verify ghcr.io/amphoralabs/amphora:v0.1.0-alpha.2 \
  --certificate-identity-regexp 'https://github.com/amphoralabs/amphora/\.github/workflows/release\.yml@refs/tags/v.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Maintainers can check the release pipeline without publishing: **Actions -> Release -> Run workflow**
builds every image and its SBOM but never pushes, signs, or creates a release. Publishing happens
only when a `vX.Y.Z` tag is pushed.

## Try it

Requires Go (see `go.mod`) and, for the end-to-end suite, Docker.

```bash
make test        # unit + envtest (downloads Kubernetes control-plane binaries)
make test-e2e    # builds images, creates a throwaway kind cluster, runs the full path, deletes it
make lint        # golangci-lint
make kustomize-check   # config/default must build, with no dangling references
make test-deploy       # installs the shipped manifests with a real cert-manager (needs network)
make test-objectlock   # audit store tests against a throwaway MinIO server (needs Docker)
make build-audit       # the amphora-audit CLI (key generation, record verification, reports)
```

`make test-e2e` uses its own kubeconfig under `bin/` and refuses to run against any other
cluster. `make run` runs the controller locally with webhooks disabled (no local certificate).

## Why

Teams run models on their own infrastructure because their data, or their customers' data, may not
leave it. They still need the controls a managed service would give them: tenants kept apart on
shared GPUs, models kept in the right region, and no untested version reaching users. Amphora
enforces these inside the cluster, in the request path, and fails closed when it cannot decide.
See the Technical Specification for the threat model and the tenancy/isolation guarantees.

## Benchmarks

Technical Specification §3.4.1 requires publishing the concurrent cold-start
degradation factor `f(N)` — how much slower N simultaneous cold starts are per-stream vs. a single
one — not just a cherry-picked single-request number. The harness lives in
[`benchmark/coldstart`](benchmark/coldstart).

**Sandbox validation run** (real measurement, *not* the official Phase 1 publication — see caveat
below):

| N (concurrent cold starts) | median stream time | per-stream throughput | aggregate throughput | `f(N)` |
|---|---|---|---|---|
| 1  | 0.305 s | 3.28 GB/s | 3.28 GB/s | 1.00 |
| 4  | 0.997 s | 1.00 GB/s | 3.83 GB/s | 3.27 |
| 8  | 1.643 s | 0.61 GB/s | 4.36 GB/s | 5.39 |
| 16 | 4.047 s | 0.25 GB/s | 3.90 GB/s | 13.27 |

Read this as: going from 1 to 16 concurrent cold starts makes each individual model load
**~13x slower**, even though aggregate NVMe throughput barely moves — the classic signature of
queue-depth saturation, which is exactly the non-linear effect §3.4.1 requires benchmarking
instead of assuming away.

⚠️ **This ran on a shared development sandbox** (single NVMe-backed volume, no GPU, no isolation
from other tenants of the same host) — not the dedicated reference hardware the spec requires for
a third-party-reproducible publication, and it measures the storage-layer term only (no GPU/VRAM
copy or pod-hijack scheduling latency, since that code doesn't exist yet). It's real data, not a
projection, but it's a lower bound on the full number, not the final one. See
[`benchmark/coldstart/README.md`](benchmark/coldstart/README.md) for full methodology and how to
run it yourself.

### Proxy overhead

Technical Specification §6 sets a warm-path routing target of **p99 < 15ms**. `make bench-proxy`
measures the latency the proxy *adds* (a request through the proxy minus the same request sent
straight to the upstream, at the same concurrency, over keep-alive loopback connections):

| Scenario | Clients | Added p50 | Added p99 |
|---|---|---|---|
| Plain HTTP | 4 / 16 | ~45 / ~100 µs | ~0.3 / ~0.4-0.7 ms |
| Client mTLS at the proxy (tenant from the certificate) | 4 / 16 | ~50 / ~95 µs | ~0.3 / ~0.45 ms |
| Mutual TLS to the upstream (the TLS-sidecar path) | 4 / 16 | ~45 / ~85 µs | ~0.3 / ~0.4 ms |

⚠️ These are single 20,000-request runs on a shared 22-core development machine where the load
generator, proxy and upstream all share the CPU, so treat them as an order of magnitude, not a
guarantee (the p99 varies between runs: plain HTTP at 16 clients was 0.4-0.7 ms across six). They
exclude the sidecar's own loopback hop, model time, and any real network between nodes. They are
nonetheless two orders of magnitude inside the target.

With the audit record on (every request recorded, flushed to a local directory in the background;
`BenchmarkWarmPathAudit`), the added latency stayed within run-to-run noise of the same run without it
(p50 0-30 µs higher at 4 and 16 clients).

Measuring this found a real defect: Go's default transport keeps only 2 idle connections per
host, so with more than 2 concurrent requests per model the proxy opened a new upstream connection
for 20-46% of requests (a full mutual-TLS handshake each on the sidecar path). The proxy now keeps
a properly sized pool, and a regression test pins the reuse.

## Roadmap

- [x] **Phase 1** — Operator/CRD skeleton, proxy PoC (#4), concurrent cold-start benchmarking (#5)
- [x] **Phase 2** — Multi-tenant packing (software path complete; hardware-unvalidated):
  - [x] Packing Scheduler with tenancy-class enforcement (#6) and reconciler wiring (#7)
  - [x] Pause-pod pool (#13), hijack (#14), and cold-create fallback (#15)
  - [x] Admission webhooks for tenancy (#21; [#9](https://github.com/amphoralabs/amphora/issues/9))
  - [x] Residency enforcement against the node region label (#23)
  - [x] Client identity and mTLS at the proxy, plus model-pod ingress policy
        ([#10](https://github.com/amphoralabs/amphora/issues/10))
  - [x] Encrypted, authenticated proxy -> pod and controller -> pod transport (TLS sidecar,
        [#29](https://github.com/amphoralabs/amphora/issues/29))
- [ ] **Phase 3** — Audit trail (WORM), eval/regression gate, multi-cluster orchestrator
  - [x] Eval gate: fail-closed health probe (#16), exact-match canaries (#19), normalized, contains,
    regex, numeric and JSON matching with an optional pass threshold
  - [x] Tamper-evident audit record of every proxy and controller decision, on S3 Object Lock
        (#55, #56, #57, #58), and an activity report generated from the verified record
  - [x] Safe replacement of a serving model's changed spec (#66) and gradual rollout with automatic
        rollback on failed requests
  - [ ] Other matchers (embedding similarity, judge model), multi-cluster
- [ ] **Phase 4** — Cost-aware routing, predictive pre-warming, security review, GA hardening
- [ ] **Not yet scheduled** — container configuration (args, env, volumes) for serving pods, real-GPU validation of resource requests, storage/streaming
      layer (NVMe → VRAM), real-GPU reference-hardware benchmark, scale-to-zero and proxy → controller
      wakeup

Looking for something to pick up? Browse issues labeled
[`good first issue`](https://github.com/amphoralabs/amphora/labels/good%20first%20issue) or
[`help wanted`](https://github.com/amphoralabs/amphora/labels/help%20wanted).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Security issues: see [SECURITY.md](SECURITY.md), do not
open a public issue.

## License

[Apache-2.0](LICENSE)
