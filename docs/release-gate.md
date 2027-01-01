# Release gate

A model version takes traffic only after it passes the eval gate, and a version that fails, or starts failing real requests, is rolled back while the previous version keeps serving. Everything here fails closed.

## Eval gate

Before a version takes traffic, its pod must be Ready and pass a health probe within
`timeoutMillis`, and, if `enabled: true` and `canaryConfigMapRef` are set, answer its canary prompts
(`/v1/completions`, temperature 0) within `canaryTimeoutMillis` (default 10s; set
`servedModelName` if the server registers the model under a name other than the deployment's).
Prompts are sent as they are, without the model's chat template, so the gate does not test the template
([limits](limitations.md)).
The health probe's default limit is 150 ms, enough for vLLM. SGLang generates a token for each health request and
takes about a second: set `timeoutMillis` higher for it, for example `5000`.
Canaries and checkers run only with `evalGate.enabled: true`. Without it only the health probe runs: `kubectl apply` prints a warning, and
`QualityVerified` stays `False`.
The ConfigMap's `canaries.json` is an array of canaries (all must pass) or
`{"min_passing": N, "canaries": [...]}`. Each canary has a `prompt`, optional `max_tokens`, and a
`match` (answers are whitespace-trimmed first):
- `exact` (default): equals `expected`, or one of `any_of`;
- `normalized`: equal after lower-casing, collapsing whitespace and dropping surrounding quotes and
  trailing punctuation (`any_of` allowed);
- `contains`: the normalized answer contains the normalized `expected` (or one of `any_of`);
- `regex`: the whole answer matches the RE2 pattern in `expected`;
- `number`: the answer is a number within `tolerance` of `expected` (trailing punctuation such as
  `42,` is ignored);
- `json`: the answer (optionally in a ```` ``` ```` fence) is JSON containing `expected_json`: every
  expected field present and matching, arrays equal element by element, numbers within `tolerance`.

A canary set that cannot be checked as written (unknown match, invalid pattern, `min_passing` out of
range) fails the gate. A canary the pod cannot answer (error status, bad reply, deadline) fails the
gate whatever `min_passing` allows; only wrong answers count against it.
`QualityVerified` reports how many canaries passed.

## Checkers: your own tests

The operator registers checker services with the manager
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

## When a version fails the gate

The gate **fails closed**: a failed pod is deleted, the next attempt waits 10s after a first failure and 20s
after a second (`status.lastEvalFailureTime` records the last one), and after 3 consecutive failures
promotion pauses until an operator approves. Without canaries
or a checker, only the health probe runs and `QualityVerified` stays `False`.

To approve, set an annotation; the controller removes it when it uses the approval, and tries again:

```bash
kubectl annotate modeldeployment <name> -n <namespace> amphora.amphora.sh/approve-promotion=true
```

The admission webhook writes the account that set it to `amphora.amphora.sh/promotion-approved-by`, and the
audit record and its report name that account. Nobody can write another name there: the webhook replaces it, and
a request that still carries a different one is refused. If the spec changes while an approval waits, the
account that changed it becomes the approver. The account is the one the Kubernetes API server
authenticated: with a GitOps tool that is the tool's service account, and the person is in its Git history.
An approval already waiting when you upgrade from v0.1.0-beta.1 or earlier was not checked this way: remove it
and approve again.

## Replacing a serving model

A change to the spec of a `Serving` deployment (new image,
server settings, gate settings, resources) is never applied to the pod in service. The controller places a new pod
(`<name>-serve-<generation>`, labelled `amphora.amphora.sh/role: candidate`, shown in
`status.candidatePod`) beside the serving one, verifies its image and model files, and runs the full
eval gate on it while the old version keeps serving. Only when it passes, and its promotion is
recorded, does `status.endpoint` switch to it in one update, and the label
`amphora.amphora.sh/serving: "true"` (for routing by pod label, such as an inference gateway's pool)
moves to it from the old pod (the new pod gets it before the old one loses it, so a pool that selects it
is not empty in between; [with agentgateway](limitations.md) a few requests can still fail); the old pod is then deleted, and keeps
running for 25 seconds more so that requests it is answering can finish; an answer that takes longer
may be cut off, and pods that came from a pause pool or were created by an earlier Amphora version have no such wait:
requests that reach them while traffic moves may fail too. If the new version fails, it is removed
and the old one keeps serving (condition `Released=False`, reason `ReleaseFailed`), and it is
retried after 10s, then after 20s; after 3 failures the release pauses until an operator approves, and a newer spec
gets fresh attempts. A newer spec during a release replaces the candidate. A new pod is always
created, never taken from a pause pool, and both pods need room at once: without it the release
waits (`ReleaseBlocked`) and the old version keeps serving. A residency change is not a release: an
out-of-region pod is still removed at once.
If the serving pod itself restarts during an update, the current spec replaces it
([details](install.md#when-a-machine-stops)).

## Gradual rollout

With `spec.rollout`, a new version that passed the gate, and whose promotion is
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
proxy pod, or a new version that stops being ready or restarts at another address, roll it back
too. After a manager restart the current step starts over, because the counts are kept in memory. With `--pod-tls-gateway-clients`
(inference gateways call model pods), the counts come from the new version's TLS sidecar instead,
which sees the proxy's and the gateways' requests alike; see
[Behind an inference gateway](security-controls.md#behind-an-inference-gateway-opt-in). The new
version carries the label `amphora.amphora.sh/serving: "next"` while it is rolled out, and gets its first
requests about 5s after the label is set (until then `status.rollout.weight` is 0), to give a
gateway time to learn of the pod.
