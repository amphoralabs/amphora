# Audit record

Every request the proxy allows or refuses, every decision the controller makes and every pod gate decision can go into a tamper-evident record, which anyone with the public key can verify and report on.

## What is recorded

Turned on with `--audit-signing-key` on the manager and the proxy. Each process appends
its decisions to its own hash-chained record. Entries are sealed into numbered segments, each signed
with an Ed25519 key, so a changed, removed or reordered entry breaks verification. Entries hold
metadata only, never request or response content. Segments go to an S3-compatible bucket with Object
Lock (`--audit-s3-bucket`), each locked in compliance mode for `--audit-retention` (default one
year); a component refuses to start against a bucket without Object Lock. Nobody can delete locked
entries, or the bucket, before their retention ends: for a trial, set a short one (for example
`--audit-retention=24h`).
- **Proxy:** one entry per request, allowed or refused: model, tenant (and whether it came from a
  verified certificate), method, path without the query string, client address, outcome and reason.
  A request is forwarded only once its entry is queued. Entries are written every 2s; if they have
  gone unwritten for `--audit-max-unwritten` (default 5 minutes) or the queue (`--audit-max-pending`)
  is full, new requests get `503` + `Retry-After` until the store is back. Refusals are never held
  back. `--audit-fail-open` serves those requests instead and counts them in
  `amphora_proxy_audit_unrecorded_requests_total`; `amphora_proxy_audit_degraded` is `1` while
  requests cannot be recorded.
- **Controller:** every phase change of a deployment with its reason, image signature passes, model
  file verification passes and refusals (a promotion also names the verified model files' digest),
  release decisions (a new version that failed, each change of its share of traffic during a rollout)
  and promotion approvals. A **promotion to `Serving` is written and confirmed before traffic may reach
  the pod**: while the store cannot be written, a pod that passed the eval gate stays `Warming`
  (condition `PromotionRecorded=False`, reason `AuditUnavailable`) and is retried every 10s. A store
  that stops answering counts as unavailable: confirming a promotion gives up after 10s, even while a
  background write is still waiting, and background writes give up after 30s. Models
  already serving keep serving, and decisions that stop traffic (rollback, eviction, rejection)
  never wait for the store.
- **Pod gate:** every pod admission decision in an enforced namespace, and each run of a gated pod's
  model file check.

## Verifying and reporting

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

## Setting it up

Create a signing key and a bucket with Object Lock enabled (on AWS:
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
