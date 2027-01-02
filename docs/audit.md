# Audit record

Every request the proxy allows or refuses, every decision the controller makes and every pod gate decision can go into a tamper-evident record, which anyone with the public key can verify, report on and export as an inventory of what ran.

## What is recorded

Turned on with `--audit-signing-key` on the manager and the proxy. Each process appends
its decisions to its own hash-chained record. Entries are sealed into numbered segments, each signed
with an Ed25519 key, so a changed, removed or reordered entry breaks verification. Entries hold
metadata only, never request or response content. Segments go to an S3-compatible bucket with Object
Lock (`--audit-s3-bucket`, compliance mode) or to an Azure Blob Storage container with version-level
immutability (`--audit-azure-container-url`, locked policy), each locked for `--audit-retention` (default one
year); a component refuses to start against a bucket or container without that protection. Nobody can delete
locked entries, or the bucket or container, before their retention ends: for a trial, set a short one (for
example `--audit-retention=24h`).
- **Proxy:** one entry per request, allowed or refused: model, tenant (and whether it came from a
  verified certificate), method, path without the query string, client address, outcome and reason.
  A request is forwarded only once its entry is queued. Entries are written every 2s; if they have
  gone unwritten for `--audit-max-unwritten` (default 5 minutes) or the queue is full (100,000 entries, `--audit-max-pending`,
  or an estimated 128 MiB, `--audit-max-pending-mib`, which large entries reach first), new requests get `503` + `Retry-After` until the store is back. Refusals are never held
  back. `--audit-fail-open` serves those requests instead and counts them in
  `amphora_proxy_audit_unrecorded_requests_total`; `amphora_proxy_audit_degraded` is `1` while
  requests cannot be recorded.
- **Controller:** every phase change of a deployment with its reason, image signature passes, model
  file verification passes (with the files' digest, who signed them and, when the operator allows
  remote code, how many Python files the folder held) and refusals (a promotion also
  names the verified model files' digest, the node and the node's region),
  release decisions (a new version that failed, each change of its share of traffic during a rollout,
  and the moment a new version takes all requests and the old one stops serving), promotion approvals
  (with the Kubernetes account that gave them) and the deletion of a deployment. A **promotion to `Serving` is written and confirmed before traffic may reach
  the pod**: while the store cannot be written, a pod that passed the eval gate stays `Warming`
  (condition `PromotionRecorded=False`, reason `AuditUnavailable`) and is retried every 10s. A store
  that stops answering counts as unavailable: confirming a promotion gives up after 10s, even while a
  background write is still waiting, and background writes give up after 30s. Models
  already serving keep serving, and decisions that stop traffic (rollback, eviction, rejection)
  never wait for the store. The controller's other entries, and the pod gate's below, are written every 2s.
- **Pod gate:** every pod admission decision in an enforced namespace, and each run of a gated pod's
  model file check. Kubernetes retries what was refused (a ReplicaSet creates the pod again with a
  back-off, the kubelet re-runs a failed check), and every attempt is an entry, so one refused change
  usually appears several times.

The controller's decisions about a `ModelDeployment` also appear as Kubernetes Events on it, whether
or not the audit record is on: `kubectl describe modeldeployment <name>` or `kubectl get events`
shows reasons such as `Promoted`, `PromotionWithheld`, `RolledBack`, `PromotionPaused`, `Rejected`,
`ModelFilesRefused`, `ReleaseFailed`, `RolloutStep`, `Released` and `Deleted` (refusals and failures as `Warning`). Events are
for following what happens, not evidence: Kubernetes keeps them for about an hour by default and may
drop them, and anyone who can edit Events in the namespace can change them. With the record on, a
`Promoted` Event is emitted only once the promotion is on record. Pod gate decisions are in the audit
record only.

## Verifying and reporting

`amphora-audit verify` checks a record independently and reports any segment that was overwritten,
marked deleted or not locked. Failures to queue an entry are counted in
`amphora_controller_audit_record_failures_total` and `amphora_proxy_audit_record_failures_total`.

`amphora-audit report` (same `-dir`, `-s3-*` or `-azure-*` flags and `-public-key` as `verify`) verifies the
record and then reports what it shows, for everything or one `-namespace` or `-deployment`, over an
optional `-since`/`-until` period: whether the record verified (chain by chain), every decision
about each deployment in time order (versions promoted, with the checks they passed and the model
files' digest; versions refused, rolled back or paused; traffic shares during a rollout; operator
approvals and who gave them), requests per model through the proxy (allowed, refused by reason, callers,
and how many callers' tenant came from the header rather than a certificate) and the pod gate's decisions
(counts, and every refusal in full). `-format markdown` (default) is for people, `-format json` for
tools; `-o` writes to a file. A record that does not verify still gets a report, which says so on
top and marks every decision read from a damaged chain *unverified*, and the command exits 1.

## Inventory of what ran

`amphora-audit inventory` (same flags as `report`, without `-format`) verifies the record and then
lists what actually ran as a [CycloneDX](https://cyclonedx.org) 1.6 ML-BOM (JSON):

- one `machine-learning-model` component for each period a version of a `ModelDeployment` served,
  from its promotion until a newer version took all requests, its release failed, it stopped serving
  (rolled back, evicted, out of region) or the deployment was deleted. It names the deployment and
  generation, and has the pod, node, region, packing mode, tenancy class, the verified model files'
  digest and signer, when it served (`amphora:live:from`, `amphora:live:until`, `amphora:live:endedBy`)
  and every tenant allowed to call the deployment in that time, as `amphora:*` properties;
- one `machine-learning-model` component for each model server pod the pod gate let in, with its
  owner, node, verified model files' digest and signer and when it was admitted;
- one `container` component for each image they ran (a digest-pinned image carries its SHA-256
  digest), and a dependency from each model on its images.

With `-since`/`-until`, a version is listed when it served at any time in the period, and its tenants
are those allowed in the period. Each model names the record entry it came from
(`amphora:record:entry`, `<chain>/<seq>`). An inventory from a record that does not verify says so in
its metadata (`amphora:record:verified` is `false`), marks what came from a damaged chain
(`amphora:record:unverified`), and the command exits 1.

## Setting it up

Download `amphora-audit` from the release you run (Linux and macOS, amd64 and arm64), and check it with
cosign v3.1 or newer against the signed checksums:

```bash
V=<version>; P=linux_amd64                    # or linux_arm64, darwin_amd64, darwin_arm64
base=https://github.com/amphoralabs/amphora/releases/download/$V
curl -fsSLO "$base/amphora-audit_${V}_$P" -O "$base/amphora-audit_${V}_checksums.txt" \
  -O "$base/amphora-audit_${V}_checksums.txt.sigstore.json"
cosign verify-blob "amphora-audit_${V}_checksums.txt" --bundle "amphora-audit_${V}_checksums.txt.sigstore.json" \
  --certificate-identity-regexp 'https://github.com/amphoralabs/amphora/\.github/workflows/release\.yml@refs/tags/v.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --ignore-missing -c "amphora-audit_${V}_checksums.txt"   # macOS: shasum -a 256 --ignore-missing -c
mkdir -p bin && install -m 0755 "amphora-audit_${V}_$P" bin/amphora-audit
```

The binary's SLSA build provenance can be checked too (releases up to v0.1.0-alpha.11 have none):
`gh attestation verify "amphora-audit_${V}_$P" --repo amphoralabs/amphora --signer-workflow amphoralabs/amphora/.github/workflows/release.yml --source-ref refs/tags/$V`.

Releases up to v0.1.0-alpha.6 carry no binaries: build it from a clone of the tag instead
(`git clone --branch <version> https://github.com/amphoralabs/amphora && cd amphora && make build-audit`, needs Go).

Create a signing key and a bucket with Object Lock enabled (on AWS, or any S3-compatible store with
`--endpoint-url`: `aws s3api create-bucket --bucket <bucket> --object-lock-enabled-for-bucket`), then
store the key and the bucket credentials as Secrets:

```bash
bin/amphora-audit keygen -out audit           # writes audit.key (secret) and audit.pub
kubectl create secret generic amphora-audit-key -n amphora-system --from-file=audit.key
kubectl create secret generic amphora-audit-s3 -n amphora-system \
  --from-literal=AWS_ACCESS_KEY_ID=<id> --from-literal=AWS_SECRET_ACCESS_KEY=<secret>
```

Give both the manager and the proxy the flags, the credentials and the key, with one patch each in the
kustomization of [install step 1](install.md) (each process writes its own chain, so the two share the
key and the bucket):

```yaml
- target: {kind: Deployment, labelSelector: control-plane=controller-manager}   # then the same patch again
  patch: |-                                                                     # with app.kubernetes.io/component=proxy
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --audit-signing-key=/etc/amphora/audit/audit.key}
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --audit-s3-bucket=<bucket>}
    - {op: add, path: /spec/template/spec/containers/0/envFrom, value: [{secretRef: {name: amphora-audit-s3}}]}
    - {op: add, path: /spec/template/spec/containers/0/volumeMounts/-, value: {name: audit-key, mountPath: /etc/amphora/audit, readOnly: true}}
    - {op: add, path: /spec/template/spec/volumes/-, value: {name: audit-key, secret: {secretName: amphora-audit-key}}}
```

Add `--audit-s3-endpoint`, `--audit-s3-region` and `--audit-s3-prefix` as needed, and `--audit-retention`
for a trial. `--audit-s3-insecure` (`-s3-insecure` for `amphora-audit`) uses plain http, for a test
store such as an in-cluster MinIO only. Instead of the credentials Secret, the pods' cloud identity
works too. The manager and the proxy need `s3:PutObject`, `s3:PutObjectRetention`, `s3:GetObject`, `s3:GetObjectVersion`, `s3:ListBucket`, `s3:ListBucketVersions` and
`s3:GetBucketObjectLockConfiguration` on the bucket; a verifier needs the read ones plus `s3:GetObjectRetention`.

Anyone with `audit.pub` and read access can check the record:

```bash
amphora-audit verify -s3-bucket <bucket> -s3-endpoint s3.amazonaws.com -public-key audit.pub
# what the record shows for one namespace over a quarter, after verifying it
amphora-audit report -s3-bucket <bucket> -s3-endpoint s3.amazonaws.com -public-key audit.pub \
  -namespace team-a -since 2026-01-01 -until 2026-04-01 -o team-a-q1.md
# what ran in that quarter, as a CycloneDX ML-BOM
amphora-audit inventory -s3-bucket <bucket> -s3-endpoint s3.amazonaws.com -public-key audit.pub \
  -since 2026-01-01 -until 2026-04-01 -o q1-inventory.cdx.json
```

### Azure Blob Storage instead of S3

Create a storage account with blob versioning, and in it a container with version-level immutability (it cannot be
added to an account with a hierarchical namespace):

```bash
az storage account create -g <group> -n <account> --kind StorageV2 --min-tls-version TLS1_2 \
  --allow-blob-public-access false --allow-shared-key-access false
az storage account blob-service-properties update -g <group> -n <account> --enable-versioning true
az storage container-rm create -g <group> --storage-account <account> -n <container> --enable-vlw true
```

In the patches above, replace the bucket flag with
`--audit-azure-container-url=https://<account>.blob.core.windows.net/<container>` (and `--audit-azure-prefix` if you
want one), and leave out the credentials Secret when the pods have an Azure identity. Amphora signs in the way Azure's
SDK does: the `AZURE_*` environment variables, workload identity or managed identity. It takes no account key, and
refuses a URL with a SAS token.

The built-in role "Storage Blob Data Contributor" is **not** enough, because it may not lock what it writes. The
manager and the proxy need a custom role with the action `containers/read` and the data actions `blobs/read`,
`blobs/write`, `blobs/add/action` and `blobs/immutableStorage/runAsSuperUser/action`
(`Microsoft.Storage/storageAccounts/blobServices/containers` and below). Despite its name the last one cannot remove
or shorten a locked policy. A verifier needs "Storage Blob Data Reader" only:

```bash
amphora-audit verify -azure-container-url https://<account>.blob.core.windows.net/<container> -public-key audit.pub
```
