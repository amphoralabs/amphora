# Try it locally

See Amphora refuse unsafe specs, hold back a bad release and keep models in their region, on your
laptop, with no GPU. It takes about 20 minutes, most of it reading.

`make demo` creates a throwaway [kind](https://kind.sigs.k8s.io) cluster, installs cert-manager and a
published Amphora release exactly as [the install guide](install.md) describes (with mutual TLS to model
pods), and builds a small stand-in model server that answers `2+2=` with `4`. The cluster pretends to
have one 80 GB GPU in region `eu-west-1`; Kubernetes' `nvidia` runtime is mapped to the normal one.

**You need:** Docker with about 4 GB of memory free, `kubectl`, `git`, `curl` and `make`, and network
access to pull images. No Go: `make demo` (or `hack/demo.sh up` without make) downloads `kind` into `bin/`
and checks it against its published checksum; set `KIND=` to use your own.

![The demo below, shortened](images/demo.gif)

```bash
git clone https://github.com/amphoralabs/amphora && cd amphora
make demo                                  # 2-5 minutes; ends with "ready"
export KUBECONFIG=$PWD/bin/demo-kubeconfig # the demo cluster's own kubeconfig
```

The demo only ever talks to its own cluster (`kind-amphora-demo`) and refuses any other context.

## 1. Unsafe specs are refused at the door

A `RegulatedMultiTenant` model must say which hardware-isolated GPU slice it gets and which regions it
may run in. Try one that says neither:

```bash
kubectl apply -f - <<'EOF'
apiVersion: amphora.amphora.sh/v1beta1
kind: ModelDeployment
metadata: {name: risky, namespace: team-a}
spec:
  image: amphora-stubmodel:demo
  tenancyClass: RegulatedMultiTenant
EOF
```

The admission webhook refuses it and says why:

```
admission webhook "vmodeldeployment.kb.io" denied the request: spec.gpuFraction is required for RegulatedMultiTenant: it is MIG-only
spec.allowedRegions is required for RegulatedMultiTenant: it must declare where it may run
```

## 2. A model goes live only after passing its test

Give the model a canary: a prompt and the answer it must give. Then deploy it:

```bash
kubectl apply -f - <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata: {name: llm-canaries, namespace: team-a}
data:
  canaries.json: '[{"prompt": "2+2=", "match": "number", "expected": "4"}]'
---
apiVersion: amphora.amphora.sh/v1beta1
kind: ModelDeployment
metadata: {name: llm, namespace: team-a}
spec:
  image: amphora-stubmodel:demo
  tenancyClass: SingleTenant
  allowedRegions: [eu-west-1]
  evalGate:
    enabled: true
    canaryConfigMapRef: llm-canaries
EOF
kubectl wait --for=jsonpath='{.status.phase}'=Serving modeldeployment/llm -n team-a --timeout=180s
kubectl get modeldeployment -n team-a
```

`Serving` means the pod started, answered its health probe and gave the right answer. Its conditions
say so (`QualityVerified=True (CanaryPassed)`):

```bash
kubectl get modeldeployment llm -n team-a \
  -o jsonpath='{range .status.conditions[*]}{.type}={.status} ({.reason}): {.message}{"\n"}{end}'
```

Requests go through the proxy, which routes by the `X-Amphora-Model` header. Open a second terminal
for the port-forward (any free local port will do):

```bash
kubectl port-forward -n amphora-system svc/amphora-proxy 18080:8080
```

```bash
curl -H 'X-Amphora-Model: team-a/llm' http://localhost:18080/    # model=llm
curl -H 'X-Amphora-Model: team-a/nope' http://localhost:18080/   # 404 unknown model
```

The proxy reaches the model pod over mutual TLS (`kubectl get pods -n team-a` shows two containers per
pod: the model and its `amphora-tls` sidecar). In this demo the caller names its own tenant; with a
client CA configured, callers prove who they are with a certificate
([security controls](security-controls.md)).

## 3. A bad release is held back; the current version keeps serving

Release a new version that answers `2+2=` with `5` (the stand-in server does that when
`STUB_WRONG_ANSWERS` is set):

```bash
kubectl patch modeldeployment llm -n team-a --type merge \
  -p '{"spec":{"env":[{"name":"STUB_WRONG_ANSWERS","value":"1"}]}}'
kubectl get pods -n team-a -w     # a candidate pod llm-serve-2 starts beside llm-serve, then goes; Ctrl-C
```

The new version starts beside the serving one and must pass the same test. It fails, is removed, is
tried again (10s, then 20s later), and after three failures in a row the release pauses:

```bash
kubectl get modeldeployment llm -n team-a \
  -o jsonpath='{range .status.conditions[*]}{.type}={.status} ({.reason}): {.message}{"\n"}{end}{"serving: "}{.status.activePod}{"\n"}'
# Released=False (ReleasePaused): the new version failed 3 times in a row; ...
# serving: llm-serve
curl -H 'X-Amphora-Model: team-a/llm' http://localhost:18080/    # still model=llm, from the old version
```

Users never saw the bad version. Release a fixed one and it goes through:

```bash
kubectl patch modeldeployment llm -n team-a --type merge \
  -p '{"spec":{"env":[{"name":"STUB_WRONG_ANSWERS","value":""}]}}'
sleep 20; kubectl get modeldeployment llm -n team-a -o jsonpath='{.status.activePod}{"\n"}'   # llm-serve-3
```

With `spec.rollout`, a new version that passes its test takes traffic step by step and is rolled back
automatically if its requests start failing: see [the release gate](release-gate.md).

## 4. Models run only where they are allowed

Deploy a model that may run only in `us-east-1`. The only node is in `eu-west-1`, so it waits:

```bash
kubectl apply -f - <<'EOF'
apiVersion: amphora.amphora.sh/v1beta1
kind: ModelDeployment
metadata: {name: us-only, namespace: team-a}
spec:
  image: amphora-stubmodel:demo
  tenancyClass: SingleTenant
  allowedRegions: [us-east-1]
EOF
kubectl get modeldeployment -n team-a    # llm Serving, us-only Pending
```

Now move the node to `us-east-1`, as if it had been relabelled or replaced:

```bash
kubectl label node --all --overwrite topology.kubernetes.io/region=us-east-1
sleep 30; kubectl get modeldeployment -n team-a    # llm Pending (out of region, stopped), us-only Serving
```

`llm` was stopped the moment its node left its allowed region, and `us-only` took its place. A node
without a region label never matches: unlabelled means "not allowed".

Why a model is waiting is on its status: the `Reason` column of `kubectl get modeldeployment`
(`NoNodeFits`, `Evicted`, `PodFailed`, `ImageNotVerified`, `Warming`) and the full message on the
`Ready` condition:

```bash
kubectl get modeldeployment llm -n team-a \
  -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}{"\n"}'
# ... no GPU node fits (1 known): 1 outside the allowed regions [eu-west-1] (node regions: us-east-1)
```

Releases up to v0.1.0-alpha.5 do not have the `Ready` condition yet; there the reason is in the
controller's log:

```bash
kubectl logs -n amphora-system deploy/amphora-controller-manager --tail=50 | grep -E 'evicting|not scheduled'
```

## Clean up

Stop the port-forward (Ctrl-C), then:

```bash
make demo-down
```

## Not in this demo

- **Signed images and model files** need your signing keys: [install](install.md)
  and [security controls](security-controls.md).
- **The audit record** needs a signing key and an S3 bucket with Object Lock or an Azure Blob container with
  version-level immutability: [audit record](audit.md).
- **Caller certificates, network policies and the pod gate** for model servers Amphora does not run:
  [security controls](security-controls.md).
- **A real GPU and model server:** [validation on a real GPU](gpu-validation.md) and
  [test/gpu](../test/gpu/README.md), which runs the release, region, caller, model file, pod gate and audit checks with
  vLLM on rented GPU machines.
