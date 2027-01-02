# Known limitations

What Amphora does not do, or does only partly, today.

- **No independent security review yet.** Nobody outside the project has reviewed its design or code for security.
  Amphora is in beta: try it on a non-critical cluster first.
- **Validated on at most three GPU nodes, and at most two GPUs in a node.** The [GPU validation suite](../test/gpu/README.md)
  has passed with vLLM ([results](gpu-validation.md)) on:
  - k3s with one NVIDIA L4, time-sliced into four shares: the ten general checks and the pod gate check;
  - k3s with one NVIDIA RTX PRO 6000, split into four `1g.24gb-me` MIG slices: the general checks and the four MIG checks;
  - k3s on two nodes with one time-sliced L4 each: the general, pod gate and three two-node checks;
  - k3s on two nodes with one NVIDIA A100 80 GB each, split into seven `1g.10gb` MIG slices: all twenty checks `c01`-`c20`;
  - k3s on one node with two A100: the five checks for several GPUs (`c21`-`c25`), with the general, pod gate and MIG checks;
  - Azure Kubernetes Service: the general and pod gate checks on one A100 node, time-sliced and split into seven `1g.10gb` MIG
    slices (without moving a node out of its region, which AKS does not allow), the four MIG checks there, and the three checks
    for three nodes (`c26`-`c28`) on three time-sliced nodes.

  On OpenShift a [shorter set of checks](gpu-validation.md#openshift-run-2027-01-01) passed on one A100, not the suite. Not
  validated: MIG on several nodes of a managed Kubernetes service, other managed Kubernetes services, more than three GPU nodes, more than two GPUs
  in a node, several nodes with several GPUs each, and other GPUs. The H100 is split into slices the same way as the
  A100, but Amphora has not been run on one. Other model servers and models have had at most a short test outside the
  suite. The CI e2e uses a stub model server and maps the `nvidia` RuntimeClass to `runc`.
- **CI tests some parts without a cluster only.** It runs each of the five checks on a cluster, but not every variant. These
  have automated tests without a cluster:
  - keyless container image signatures (signatures made with a key are tested on a cluster);
  - model files signed with a certificate (also covered by the GPU validation suite) or keylessly;
  - the refusal of model folders and settings that run code;
  - OpenID Connect tokens at the proxy (at a gateway, CI tests them on a cluster), also run by hand on a GPU cluster;
  - the audit record in Azure Blob Storage, also run by hand on a GPU cluster.

  The GPU validation suite leaves out container image signatures and the policies that block outbound traffic. CI tests
  both on kind; both were also tried by hand on AKS with a GPU, and the policies on OpenShift.
- **In v0.1.0-beta.2 and earlier, a model whose GPU count is a plain number never starts.** Write it in quotes:
  `nvidia.com/gpu: "1"`, not `nvidia.com/gpu: 1`. Releases after v0.1.0-beta.2 accept both.
- **On AKS, v0.1.0-beta.2 and earlier need `--force-conflicts` for every Helm 4 upgrade, and do not check namespaces with
  AKS's own labels.** The first upgrade to a later release needs one extra option. In later
  releases, model servers that Amphora did not create are never approved behind an inference gateway in a namespace with a
  `control-plane` label or `kubernetes.azure.com/managedby=aks`, on any cluster. See [On AKS](install.md#on-aks).
- **One deployment is one pod on one machine.** Amphora does not run several copies of a model under one name:
  two deployments of the same model have two names, and requests are not shared between them. It also cannot
  split a model across machines. Spreading one model over two whole GPUs of one machine has been tested with
  vLLM (`nvidia.com/gpu: "2"` and `--tensor-parallel-size 2`; `c22` in the GPU validation suite). A new version
  gets a second pod while it is checked and rolled out.
- **GPU allocation is opt-in.** `spec.resources` on `ModelDeployment`
  and `PausePool` is passed verbatim to the model container (for example `nvidia.com/gpu: "1"`, or
  `nvidia.com/mig-1g.10gb: "1"` with the mixed MIG strategy; use the name your GPU Operator exposes).
  Without it the pods request nothing, `gpuFraction` is placement policy only, and the admission
  webhook warns. Resources are immutable on a running pod, so a deployment hijacks a pool pod only
  when the resources are identical; otherwise it cold-creates. Set requests equal to limits (and
  cpu and memory) for Guaranteed QoS. A pod the kubelet rejects (resource unavailable) is kept 30s
  as evidence, shown as `Pending`/not Ready, then replaced; it does not trip the eval-gate breaker.
  For MIG slices (`nvidia.com/mig-*`) the scheduler counts what each node offers and what running pods
  hold, so a model waits as `Pending`, or goes to another node, when a node has none left.
  On a node with one GPU, `nvidia.com/gpu` (the whole GPU or time-sliced shares) is not counted: for
  capacity, only GPU memory is checked. On a node with several it is counted.
- **Several GPUs in one node: Amphora does not know which one a model got.** Kubernetes picks the GPU, and
  only for a model that asks for one in `spec.resources`: do so on these nodes. MIG slices are counted by
  name. For every model Amphora counts 8 GiB of GPU memory, whatever its real size (or the size of the MIG
  profile, if `gpuFraction` names one). It does not place a model that asks for no MIG slice on a node where
  no single GPU has that much left, nor one that asks for more `nvidia.com/gpu` than are free there. But
  time-sliced models can end up together on another GPU than it reckoned with, and time-slicing does not limit
  a model's memory. For the same reason the tenant sharing rules apply to the whole node: no other model that
  Amphora places shares a node with a `SingleTenant` model, on any of its GPUs. The GPUs of a node are taken
  to be of equal size.
- **Model server settings are limited, and cost the fast start.** `spec.args`, `spec.env` and
  `spec.volumes` (claims, ConfigMaps, Secrets and emptyDir only; no hostPath) configure a stock
  server image, but no command override or service account. A deployment that sets any of them
  always gets a newly created pod, never a PausePool pod, because a running pod's container cannot
  gain them. Private registries work only through `imagePullSecrets` on the tenant namespace's
  `default` ServiceAccount, which the pods use.
- **Residency depends on node labels and is narrow.** Nodes must carry
  `topology.kubernetes.io/region`; without it, region-constrained deployments stay `Pending`.
  Eviction when a deployment drifts out of region is abrupt (no drain), and only
  `ModelDeployment` placement is covered (there is no failover across clusters).
- **Scheduler state is in memory.** After a controller restart (or a new leader), the scheduler's
  placements are rebuilt from the cluster before the first placement decision: every running
  deployment is re-adopted at the node its pod actually occupies, validated against the same
  tenancy, region and capacity rules, and one that no longer fits is evicted and re-placed. The
  state itself is not persisted, so this relies on pod labels and node state being readable, and
  there is no handoff of scheduler state between replicas: the replica that becomes leader rebuilds
  it the same way. A GPU node that is deleted, or loses its
  `amphora.amphora.sh/gpu-vram-mb` label, leaves the scheduler at once: deployments on it are evicted
  (no drain) and re-placed elsewhere, or stay `Pending`. A malformed label keeps the node's last
  valid capacity.
- **Upgrades are tested from the latest release only**: skipping releases is not tested. CI upgrades a kustomize
  install, not a Helm release; upgrading with Helm was tested by hand ([OpenShift](install.md#on-openshift), [AKS](install.md#on-aks)). [Going back to the previous
  release](install.md#going-back-to-the-previous-release) was tested by hand once, from v0.1.0-beta.2 to v0.1.0-beta.1; with
  Helm 4 it needs `--server-side=false`. The resource definitions are stored as
  `v1beta1`; `v1alpha1` has the same fields, is still served and is deprecated. There is no conversion
  webhook: the two versions have identical fields. Downgrading to a release that
  only knows `v1alpha1` is not supported once objects are stored as `v1beta1`.
- **OpenShift was tested by hand only**: on one node without a GPU, and once with one NVIDIA A100 node ([what was tested](install.md#on-openshift)). CI uses kind;
  the GPU validation suite ran on k3s and AKS.
- **Installing without internet was tested by hand once**, without a GPU ([what was tested](offline-install.md#what-was-tested)).
- **Long-running behaviour is checked in kind with a stub model server only.** `make test-soak` (weekly
  in CI, 2 hours) sends requests through the proxy every 200ms while the model is released again every
  15 minutes, and fails on any failed request, a restarted manager or proxy pod, or manager or proxy
  memory that keeps growing. Its cluster has two nodes; up to 20 more deployments (as many as the
  node's CPU has room for) and a pause pool on the second one are released with the model. It does not use a real model server or a GPU.
- **Undoing an update that waits for room does not cancel it.** Amphora compares version numbers, not contents,
  so the restored settings count as one more update: the deployment stays `ReleaseBlocked`, and the pod is
  replaced once there is room. The running version keeps serving meanwhile.
- **An old version finishes answers for 25 seconds only.** After a release moves traffic, the old pod keeps
  running that long (it also holds its GPU share until then), and longer answers may be cut off. A new version
  that is rolled back, and a pod removed because its node left the allowed regions, stop at once. So does a pod
  that came from a PausePool (a deployment's first pod, or the replacement for one that was lost): when a release
  replaces it, requests that it is answering, or that reach it while traffic moves, may fail. A release itself
  always creates a new pod, never one from a PausePool. Deleting a
  deployment whose pod was newly created takes the 25 seconds too. Until the pod has gone, the sharing rules still count it, so
  another tenant's model may wait as `Pending`. On a node with one GPU, a model that is allowed to share the node may
  be placed before the old pod has freed its whole GPU or time-sliced share (only MIG slices are counted there): the
  node then rejects its pod, and Amphora retries.
- **Quality checking is rule-based.** Canaries are matched by [fixed rules](release-gate.md#eval-gate); embedding-similarity and
  judge-model matchers are not implemented. Canaries are sent one at a time to `/v1/completions`.
- **The eval gate does not test the chat template.** Canary prompts and checker cases go to
  `/v1/completions` as plain text, without the model's chat template. A wrong or tampered template, which
  changes only the answers to chat requests (such as `/v1/chat/completions`), passes the gate. Verified
  model files (`spec.modelFiles`) catch a template changed between signing and the pod's start, but not one
  that was already bad when it was signed, or one the server takes from its arguments or image.
- **Pools are per-namespace by construction**, and statically sized. A Pod cannot move between
  namespaces, so a pause pod created for one tenant can never be hijacked for another; size
  `PausePool`s per tenant rather than expecting sharing. There is no predictive sizing.
- **A machine that disappears costs minutes for the models on it.** There is one pod per deployment, so
  nothing else answers meanwhile. Kubernetes takes about 50 seconds to notice and, by default, five more minutes to
  give the pod up; Amphora waits for that, because Kubernetes holds back when many nodes stop reporting at
  once and the models may still be running. The model then has to load on another node. The old pod stays listed as
  `Terminating` until the machine is back or its Node is deleted, and counts for the sharing rules on that node
  until then. If the machine only lost its network, the old pod may keep running there, without traffic. If a proxy
  ran on the machine, clients need a connection timeout and retries ([details](install.md#when-a-machine-stops)).
- **A node that has just joined can fail a model's eval gate.** Until the cluster routes the node's pod
  network (briefly, after a node joins or rejoins), the eval gate cannot reach a model pod there. The
  attempts after a failure wait 10s and then 20s, so an outage that ends before the third attempt does not pause
  the deployment; a longer one makes three failures in a row and pauses its promotion until it is approved
  (`amphora.amphora.sh/approve-promotion`).
- **An approval names an account, but needs no second person.** Approving a paused promotion takes the same
  Kubernetes permission as changing the deployment (`update` or `patch` on `modeldeployments`), so the account
  that made a change can also approve it. The record names who approved, not who changed the spec: the
  Kubernetes API server's audit log, if you turn it on, shows that. Only a paused promotion asks for an
  approval; a version that passes its checks goes live without one.
- **Transport to model pods is plaintext unless the TLS sidecar is enabled** (it is opt-in and
  needs cert-manager and a per-namespace serving certificate). With it, identity is **per tenant
  namespace, not per pod**: a compromised pod holds its namespace's serving key and can impersonate
  that tenant's other pods (never another tenant's, and the proxy only routes a tenant's models to
  that tenant). The sidecar checks a proxied request's namespace, not which of the namespace's
  models it names. Pool pods created before the sidecar had this check keep the old sidecar until they
  are replaced. It also adds a loopback hop and a small container per pod. The controller and
  scheduler share a process and proxy <-> controller goes through the Kubernetes API, so there is
  no further internal hop to secure.
- **Gateway mode (`-ext-authz`) checks access only.** Behind an inference gateway the gateway does the
  routing: there is no connection deferral (a model that is not serving is `403`), a gradual rollout
  reaches the new version only through a route rule on `X-Amphora-Version` and a second pool (without
  them it gets nothing and is judged on what its sidecar counted, so set `minRequests`), and the audit record has the decision to
  let a request through, not where it went. The serving label keeps only a gateway that selects on it away from
  unchecked pods: anyone allowed to edit pods in the tenant's namespace can set it too. Without
  the TLS sidecar and `--pod-tls-gateway-clients`, nothing stops the gateway from sending an approved
  request to another tenant's pod. Model servers Amphora does not run behind the same gateway (such as
  KServe or llm-d) have no sidecar either. Their models are approved only from an `InferencePool` in the
  tenant's own gated namespace whose pods all went through the pod gate (see `security-controls.md`); the
  manager looks for pools only when the `InferencePool` CRD (`inference.networking.k8s.io/v1`) exists as it
  starts, so restart it after installing that CRD. The check refuses a path that names another tenant (it lets
  through only `/`, `/v1/...`, `/<tenant>/...` and `/publishers/<tenant>/...`, so a gateway whose routes
  use any other path prefix gets `403`) and a request whose `X-Gateway-Model-Name` or
  `X-Gateway-Base-Model-Name` names a model the tenant may not use, but it approves a request by its
  body's `model`, its path and those two headers, not by the route the gateway then picks: where a route
  picks its backend by any other header the client can set, one tenant's approved request can reach
  another tenant's server. A gateway that does not pass those two headers to the check (the shipped
  configurations pass both) leaves routes on them open in the same way. A request on the tenant's own
  KServe path reaches that server when the body names any serving model of the tenant, and the audit
  record names that model, not the server. Pool pods created before `--pod-tls-gateway-clients` was set
  keep their old sidecar until they are replaced. With agentgateway, a few requests can get `503`
  ("no backends available") at the moment a new version takes over: its endpoint picker can name the new
  pod just before agentgateway knows it. In two tests in
  kind, with requests sent without a pause during three releases, that was 10 of 34,854 and 40 of 38,804
  requests; a retry policy in agentgateway did not prevent it, so let clients
  retry. Istio had none. The automated tests (`make test-gateway`) cover gateway mode
  with Istio 1.32 and agentgateway 1.8 and a stub model on a single-node kind cluster. With Istio, the
  seven checks it had at the time, adapted to vLLM, also passed once by hand on one NVIDIA A100
  ([GPU validation](gpu-validation.md)). That run was before
  [#205](https://github.com/amphoralabs/amphora/pull/205) and
  [#225](https://github.com/amphoralabs/amphora/pull/225), which changed how a release switches traffic, were
  merged; the check added since, that every request is answered while a new version takes over, has not run
  on a GPU with Istio. The version meant to fail was still a stand-in server, and whether the model server receives the
  caller's token was not checked. With agentgateway, access by certificate and by token and two releases under traffic passed once
  with vLLM on one A100 ([AKS run](gpu-validation.md#second-aks-run-2027-01-02)): all 1,230 requests were answered, at a far lower rate than
  in kind. Other gateways are untested.
- **No scale-to-zero.** A deployed model keeps its pod (and GPU) until it is deleted. The proxy never
  calls the controller; it only watches `ModelDeployment` status, so there is no wakeup channel to
  attack ([#30](https://github.com/amphoralabs/amphora/issues/30)).
- **Image verification trusts at most one public key and one keyless identity** (or identity pattern).
  Several keys, signatures made with other certificates, and cosign's older `.sig` tag format are not
  supported. The Sigstore trusted root is a file: it is not refreshed automatically. Only the
  first 16 Sigstore bundles attached to a digest are read, attestations included. Only the model
  image is checked, not the pause image of pool pods or the TLS sidecar image. An image is checked
  when its spec generation is first seen, not again later, so revoking a key does not stop a deployment
  that already passed until its spec changes. Registry credentials come from the manager's Docker config
  (`DOCKER_CONFIG`), not from tenant `imagePullSecrets`.
- **Pod gate limits.** Whoever can change a namespace's labels and annotations can turn the gate off or
  widen its regions for that namespace: keep that to cluster administrators. Pods running when the
  namespace was labelled were not checked: only pods created at or after its `gated-since` stamp were
  (re-create the others), and a label removed and added again before the manager notices keeps the old
  stamp. Regions are checked when a
  pod is admitted; a node whose region label changes later does not evict pods already running on it
  (deployments Amphora runs are evicted and re-placed). The gate does not route their traffic through
  the proxy. For model files it checks what a pod declares and that nothing in the pod can change those
  files after the check; which files the server actually loads is its own configuration, and a volume
  that something outside the pod can write to (a shared claim, NFS) can change after the check.
- **Model file verification limits.** At most one public key, one set of CA certificates and one
  keyless identity (or identity pattern) are trusted. Certificate signatures are not checked for
  revocation and have no transparency log (as in the reference tool), so a leaked signing key stays
  trusted until its CA is removed from `--model-signing-certificate-roots`. The Sigstore trusted root is a
  file: it is not refreshed automatically. Signing keys and certificates must be ECDSA. `allow_symlinks`
  written as the string `"false"` (as NGC does) is read as false, where the reference tool allows
  symlinks. The `blake3` and sharded serializations and the pre-1.0 format are refused. Files are checked once, when the pod starts: the volume is mounted read-only in the
  pod, but another workload that can write to the same volume could change files afterwards, so give
  only the publishing process write access. Serving pods are bound to a node directly (no scheduler),
  so the claim must already be bound and reachable from that node (for example a ReadOnlyMany or
  ReadWriteMany network volume); a `WaitForFirstConsumer` claim that is not yet bound never binds.
  The init container runs as UID 65532, so the files must be readable by it.
- **Weights loaded from outside a volume are not checked.** Model file verification covers files in a
  volume. When model files are declared, Amphora refuses object storage addresses (`s3://`, `gs://`,
  `az://` and similar) in `spec.args`, inline `spec.env` values and the command, args and inline env
  of a gated pod's containers, so a streaming loader such as vLLM's `--load-format runai_streamer`
  cannot be pointed past the verified files. It does not see addresses read from a ConfigMap, a
  Secret or a file, a model hub name, or a deployment without declared model files. The egress
  policies (`model-pod-egress.yaml`, `gated-namespace-egress.yaml`) block those connections when a
  CNI enforces them; opening egress for model pods opens this path too. Point the server at the
  verified mount path (`spec.modelFiles.mountPath`).
- **Not every file that can run code is recognised.** The model file check knows Python files by their
  extension, and pickle files by extension or by content (one that starts with the protocol marker,
  as Python writes since protocol 2, and PyTorch's zip format). A pickle without that marker or inside a
  tar archive, under a name that does not suggest pickle (`.safetensors` included, if it is made to start
  as such a file does), is not caught, nor are other formats whose parser can be made to run code (Keras, for example):
  only signing protects those files. A harmless file with a pickle extension (an OpenVINO `.bin`, for
  example) is refused beside safetensors, because its content cannot prove that it is not a pickle. Remote-code settings are found in `spec.args`, inline `spec.env` values and a gated pod's
  command, args and inline env, not in values read from a ConfigMap, a Secret or a file; without Python
  files in the folder such a setting finds no local code to run, and the egress policies block fetching
  it. `--allow-model-remote-code` applies to the whole cluster, not to one deployment.
- **Audit record limits.** The signing key is a file each component reads (no KMS or HSM), and anyone
  holding it can sign new segments, though not change ones already locked in the bucket or container. A chain that
  ends without a `chain.stop` entry (crash, or the record could not be written before shutdown) may be
  missing its last entries, and verification says so. The proxy records its decision to forward a
  request, not the model's response or its status code. Queued entries are held in memory: size
  `--audit-max-pending` for your request rate (the default, up to 100,000 entries, covers 5 minutes at about
  330 requests per second; fewer when entries are large) and `--audit-max-pending-mib` (default 128) with it, well below the proxy's memory limit. The
  default does not protect the manager, whose own limit is 128 MiB: set the flag lower there. **In
  v0.1.0-beta.2 and earlier the queue has no size limit:** under heavy traffic while the store was down, a proxy with its default
  256 MiB could run out of memory before it refused requests, and the entries in its queue were lost, for requests it had
  already forwarded. There, raising the proxy's memory limit may help; we have not tested it. `--audit-dir` writes to a local directory with no protection against
  deletion; use it for testing only.
- **A proxy serves at most 2,000 requests at the same time** (`-max-connections`, for its default memory limit of 512 MiB), in gateway
  mode too. Further requests get `503` with `Retry-After`, recorded as `overloaded`. While more than 2,000 client connections
  are open, each is closed after its next answer; beyond 2,100, callers wait to be accepted. **Callers that have not identified
  themselves take up connections too:** one that holds all 2,100 keeps others waiting and the proxy's readiness check from getting
  through, but does not get the proxy restarted (the liveness check has its own port, 8082). Limit who can reach the proxy. For more, add replicas, or raise `-max-connections` and the memory limit together. `make test-stress` loads the proxy's image
  beyond this; it does not cover HTTP/2, caller tokens, TLS to the model pods, gateway mode, a real network, or huge headers
  while the audit queue is full. In v0.1.0-beta.2 and earlier
  there is no such limit: about 2,000 callers at once made a proxy with its default memory limit run out of memory and restart, and a
  caller that had not identified itself could do the same with very large request headers. Headers may now take 64 KiB; larger ones
  get `431`.
- **In v0.1.0-beta.2 and earlier, an answer to a caller using HTTP/1.1 could now and then be cut off right after it began**, when the
  model server started to answer the moment it had the request. The caller saw a broken connection, not a complete answer.
- **Client authentication is a client certificate or an OpenID Connect token** (no API keys), and the
  tenant must equal the model's namespace. A single certificate or token cannot span several tenants:
  the tenant claim must be one string (a list of groups or roles is not read). In gateway mode the
  model server receives the token unless the tenant's route removes the `Authorization` header. Tokens
  from one issuer are accepted; a revoked token stays valid until it expires (no introspection). Tested
  against an in-process OpenID Connect provider and, in gateway mode (`make test-gateway`), against Dex
  v2.46.1 with ID tokens from its password grant; other identity products are untested.
  There is no revocation list for client certificates: shutting out a leaked key before it expires means
  replacing the callers' CA, which ends every caller's certificate ([install, step 4](install.md)).
- **Inventory limits.** `amphora-audit inventory` shows only what the record holds. A record written by
  v0.1.0-alpha.13 or earlier has no region, no deletions and no completed releases: there, a version
  counts as replaced when its successor is promoted, and a deleted deployment as still serving. The record
  has no entry when a pod the pod gate let in stops, so such pods have no end time. During a gradual
  rollout the proxy does not record which version served a request, so both versions list the tenants
  of that time.
- cert-manager issuance of the webhook, PKI and per-tenant serving certificates is exercised
  by `make test-deploy` against cert-manager v1.21.2 (pinned, fetched over the network) and by the
  GPU validation suite against v1.21.3; the main e2e mints its own certificates.
- The shipped install (`config/samples/podtls`: manager, proxy, webhook, PKI, TLS sidecar) is
  deployed and checked by `make test-deploy` (a separate CI job) on a single-node kind cluster
  with no real GPU. Every tagged release repeats that install against its published images. The GPU
  validation suite installs the same manifests, with test settings, on k3s and AKS with a real GPU.
  Gateway mode (`config/samples/gateway`, `config/gateway/istio` and `config/gateway/agentgateway`) is
  deployed and checked the same way by `make test-gateway` (another CI job, once with Istio and once with
  agentgateway as the gateway); releases do not repeat it.
