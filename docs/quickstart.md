# Quick start on a test cluster

Install Amphora on a test cluster with one NVIDIA GPU, put a small vLLM model behind it, and send it a
request. This uses the defaults: no signing keys and no audit bucket. That is fine
for a test and not for production; [the install guide](install.md) adds each of them. Step 6 turns on client certificates.

> Beta ([known limitations](limitations.md)). Use a cluster you can throw away. To try it on a laptop
> with no GPU instead: [try it locally](try-it-locally.md).

**You need:** a Kubernetes 1.34 or newer cluster you can admin, with a node that has an NVIDIA GPU and
a `RuntimeClass` named `nvidia` (the NVIDIA GPU Operator creates both the runtime and the
`nvidia.com/gpu` resource); `kubectl`, `helm` and `curl`. The model server downloads its weights from
Hugging Face, so model pods need outbound access to it.

## 1. Install cert-manager and Amphora

```bash
kubectl apply -f https://github.com/cert-manager/cert-manager/releases/download/v1.21.3/cert-manager.yaml
kubectl wait --for=condition=Available deployment --all -n cert-manager --timeout=300s

helm install amphora oci://ghcr.io/amphoralabs/charts/amphora --version 0.1.0-beta.2 \
  -n amphora-system --create-namespace --wait
```

## 2. Tell Amphora about the GPU node

Amphora places models by GPU memory, read from a node label in MiB:

```bash
NODE=<your GPU node>
kubectl label node "$NODE" amphora.amphora.sh/gpu-vram-mb=<MiB>
```

`nvidia-smi --query-gpu=memory.total --format=csv,noheader,nounits` on the node prints that
number for each GPU; with several GPUs, use the sum.

## 3. Prepare a tenant namespace

Each team or customer gets a namespace. Model pods there get a TLS certificate, and only Amphora may
reach them:

```bash
NS=team-a
kubectl create namespace "$NS"
for f in serving-certificate.yaml model-pod-ingress-tls.yaml; do
  curl -fsSL "https://raw.githubusercontent.com/amphoralabs/amphora/v0.1.0-beta.2/config/podtls/tenant/$f" |
    sed "s/NAMESPACE/$NS/g" | kubectl apply -n "$NS" -f -
done
kubectl wait --for=condition=Ready certificate/amphora-model-tls -n "$NS" --timeout=120s
```

## 4. Deploy a model behind the release gate

The model goes live only if it answers its test prompts correctly:

```bash
kubectl apply -n "$NS" -f - <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata: {name: llm-canaries}
data:
  canaries.json: |
    [{"prompt": "2+2=", "max_tokens": 1, "match": "number", "expected": "4"},
     {"prompt": "The capital of France is", "max_tokens": 4, "match": "contains", "expected": "Paris"}]
---
apiVersion: amphora.amphora.sh/v1beta1
kind: ModelDeployment
metadata: {name: llm}
spec:
  image: vllm/vllm-openai:v0.34.0
  tenancyClass: SingleTenant
  args: [--model, Qwen/Qwen2.5-0.5B-Instruct, --served-model-name, llm, --max-model-len, "2048"]
  resources: {limits: {nvidia.com/gpu: "1"}}
  volumes: [{name: shm, mountPath: /dev/shm, emptyDir: {medium: Memory, sizeLimit: 2Gi}}]
  evalGate: {enabled: true, canaryConfigMapRef: llm-canaries, canaryTimeoutMillis: 60000}
EOF
kubectl wait --for=jsonpath='{.status.phase}'=Serving modeldeployment/llm -n "$NS" --timeout=15m
```

All steps were run on Azure Kubernetes Service with an NVIDIA A100 and the published v0.1.0-beta.2
([result](gpu-validation.md#aks-run-2027-01-01)), and steps 1 to 5 also on one k3s machine with an A100, with the chart and images built from source
([result](gpu-validation.md#a100-mig-run-2026-12-29)). The first start pulls the vLLM image and the weights, which takes a
while. The first test prompt asks for one token only: on the A100 the model once added a ` -` as the second one, and
`number` accepts nothing but the number. `kubectl get modeldeployment -n
"$NS"` shows the phase and, if it stops, the reason. A model that gives a wrong answer is deleted and
never serves.

## 5. Send it a request

Requests go through the Amphora proxy, which picks the model from the `X-Amphora-Model` header. In a
second terminal:

```bash
kubectl port-forward -n amphora-system svc/amphora-proxy 18080:8080
```

Then:

```bash
curl -s http://localhost:18080/v1/completions -H 'X-Amphora-Model: team-a/llm' \
  -H 'Content-Type: application/json' -d '{"model": "llm", "prompt": "2+2=", "max_tokens": 2}'
curl -s -o /dev/null -w '%{http_code}\n' http://localhost:18080/v1/completions \
  -H 'X-Amphora-Model: team-a/nope'   # 404: no such model
```

So far the proxy believes the namespace in the header, so anyone who can reach it can use any model. The
next step changes that.

## 6. Let only known callers in

Turn on client certificates and issue one for `team-a` (needs Helm 3.14 or newer; on AKS, v0.1.0-beta.2 also needs
`--force-conflicts` here, see [On AKS](install.md#on-aks)):

```bash
helm upgrade amphora oci://ghcr.io/amphoralabs/charts/amphora --version 0.1.0-beta.2 \
  -n amphora-system --reset-then-reuse-values --set proxy.callerCertificates.enabled=true --wait

curl -fsSL https://raw.githubusercontent.com/amphoralabs/amphora/v0.1.0-beta.2/config/callers/caller-certificate.yaml |
  sed "s/NAMESPACE/$NS/g" | kubectl apply -n amphora-system -f -
kubectl wait --for=condition=Ready "certificate/amphora-caller-$NS" -n amphora-system --timeout=60s
for f in tls.crt tls.key ca.crt; do
  (umask 077; kubectl get secret "amphora-caller-$NS" -n amphora-system \
    -o "go-template={{index .data \"$f\" | base64decode}}" > "$f")
done
```

The proxy now speaks https and its pods were replaced, so start the port-forward in the second terminal
again. Then ask with and without the certificate:

```bash
curl -s --cert tls.crt --key tls.key --cacert ca.crt https://localhost:18080/v1/completions \
  -H 'X-Amphora-Model: team-a/llm' -H 'Content-Type: application/json' \
  -d '{"model": "llm", "prompt": "2+2=", "max_tokens": 2}'
curl -s -o /dev/null -w '%{http_code}\n' --cacert ca.crt https://localhost:18080/v1/completions \
  -H 'X-Amphora-Model: team-a/llm'   # 401: no certificate
```

The certificate's name is the namespace: its holder reaches only `team-a`'s models and gets `403` for any
other. Renewal, a leaked key, and OpenID Connect tokens: [install, step 4](install.md).

## What next

- Block the model's outbound traffic and serve signed weights from a volume instead of downloading them:
  [install, step 2](install.md) and [security controls](security-controls.md).
- Keep models in a region, release a new version, roll out gradually: the [walk-through](try-it-locally.md)
  shows each on a laptop; the same specs work here.
- Record every decision in S3 Object Lock or Azure Blob immutable storage and verify it: [audit](audit.md).
- What is not validated yet: [limitations](limitations.md).

## Remove it

```bash
kubectl delete modeldeployment llm -n "$NS"   # first, while Amphora still runs
helm uninstall amphora -n amphora-system
kubectl delete certificate,secret "amphora-caller-$NS" -n amphora-system   # from step 6
rm tls.crt tls.key ca.crt
kubectl delete namespace "$NS"
```

The resource definitions and the `amphora-system` namespace, with the callers' certificate authority in it,
stay after `helm uninstall`; [uninstall](uninstall.md) removes the rest.
