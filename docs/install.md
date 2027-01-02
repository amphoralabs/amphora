# Install

> Beta: try it on a non-critical cluster first ([known limitations](limitations.md)). This is the path `make test-deploy` exercises on a
> single-node kind cluster with a stub model, and that `test/gpu/` installs with vLLM on k3s (one or two GPU nodes) and on Azure
> Kubernetes Service (up to three): [which GPUs and setups](gpu-validation.md#scope). It has not been run on more than three GPU nodes.

To try it on a laptop first, without a GPU: [try it locally](try-it-locally.md). For the shortest install on a
test cluster with one GPU: [quick start](quickstart.md). To remove it again:
[uninstall](uninstall.md).

**Prerequisites**
- Kubernetes 1.34 or newer (on OpenShift that is 4.21 or newer; see [On OpenShift](#on-openshift) for
  what was tested). CI runs the controller tests against 1.34 and the kind e2e and deploy tests against the
  newest version kind ships.
- [cert-manager](https://cert-manager.io) (the webhook, and the optional TLS sidecar, get their
  certificates from it; tested with v1.21.2 and v1.21.3).
- GPU nodes labeled `amphora.amphora.sh/gpu-vram-mb=<MiB>` (and `amphora.amphora.sh/gpu-mig-capable=true`
  where MIG is available). The number of slices needs no label: the scheduler reads how many
  `nvidia.com/mig-*` resources the node offers. On a node with several GPUs the memory is that of all of them
  together (correct the label before you upgrade if it holds the memory of one), and their number is read from
  `nvidia.com/gpu.count`, which the NVIDIA GPU Operator sets, or from `amphora.amphora.sh/gpu-count=<number>`,
  which wins. With neither, a node counts as having one GPU. Where MIG is on with the MIG strategy `single`,
  only Amphora's label is read, because NVIDIA's then counts slices. Add the standard
  `topology.kubernetes.io/region` label if you use `allowedRegions`: nodes without it never match a
  region-constrained deployment.
- A `RuntimeClass` named `nvidia` (for example from the NVIDIA GPU Operator). Pods the controller
  creates request it.
- Optional but recommended: a CNI that enforces `NetworkPolicy`.

**1. Install the operator and proxy.** Reference the release you want (the images are published to
`ghcr.io/amphoralabs/amphora-manager`, `amphora-proxy`, `amphora-podtls` and `amphora-modelverify`). Use `config/samples/podtls` for
mutual TLS to model pods, or `config/default` for plaintext:

```yaml
# kustomization.yaml
resources:
- https://github.com/amphoralabs/amphora//config/samples/podtls?ref=v0.1.0-beta.2
images:
- {name: controller, newName: ghcr.io/amphoralabs/amphora-manager, newTag: v0.1.0-beta.2}
- {name: proxy, newName: ghcr.io/amphoralabs/amphora-proxy, newTag: v0.1.0-beta.2}
patches:
- target: {kind: Deployment, labelSelector: control-plane=controller-manager}
  patch: |-
    - op: add
      path: /spec/template/spec/containers/0/args/-
      value: --pod-tls-sidecar-image=ghcr.io/amphoralabs/amphora-podtls:v0.1.0-beta.2
```

The sample already sets `--pod-tls-sidecar-image` to a placeholder (`amphora-podtls:latest`, which is
not published); the patch appends the release's image, and the manager uses the last one, so the
manager's arguments list the flag twice. Keep the patch: without a valid image, serving pods cannot
pull their TLS sidecar and never start. When upgrading, change the sidecar image's tag together with
the manager's: the manager passes the sidecar flags of its own release, and an older sidecar image
exits on a flag it does not know, so new serving pods would not start.

`kubectl apply -k .`, then wait for `deployment/amphora-controller-manager` and `deployment/amphora-proxy`
in `amphora-system` to become Available.

With Helm instead: the chart in `charts/amphora` installs the same objects as `config/samples/podtls`
(its [README](../charts/amphora/README.md) lists the values; it is also listed on
[Artifact Hub](https://artifacthub.io/packages/helm/amphora/amphora)). Each release publishes it to ghcr.io:
`helm install amphora oci://ghcr.io/amphoralabs/charts/amphora --version 0.1.0-beta.2 -n amphora-system --create-namespace`.

Both run two replicas, spread across nodes where the cluster has more than one, each with a
PodDisruptionBudget that keeps one running during a node drain. The manager replicas elect a leader:
only the leader reconciles, while both serve the admission webhooks. If the leader's pod stops, the
other replica takes over. On a single-node cluster both replicas share the node, so a node failure
still stops them.

In a cluster without internet, follow [Install without internet](offline-install.md) as well.

To upgrade, apply the new release the same way (the new `ref` and image tags; on AKS, the first upgrade from
v0.1.0-beta.2 or earlier needs one more option, see [On AKS](#on-aks)); to undo it, see
[Going back to the previous release](#going-back-to-the-previous-release). Running models keep
their pods and keep serving: CI upgrades the latest release to every change under traffic
(`make test-upgrade`) and checks the model pod is not restarted. A proxy that is told to stop reports
not ready and keeps serving for `-shutdown-delay` (default 5s) before it closes, so that new
connections stop reaching it first; CI restarts the proxy under traffic and requires every request to
succeed. Proxies of v0.1.0-alpha.12 and earlier stop at once, so while they are
replaced during an upgrade from those releases a few requests can get no response.

Releases up to v0.1.0-alpha.14 published the manager image as `ghcr.io/amphoralabs/amphora`; later
releases publish it as `ghcr.io/amphoralabs/amphora-manager`. When upgrading from one of those releases,
change the controller image's `newName` as well as its tag. The Helm chart sets it for you.

The resources are `amphora.amphora.sh/v1beta1`. `v1alpha1` has the same fields and is still served, so
existing manifests and objects keep working, but the API server returns a deprecation warning for it:
change `apiVersion` in your manifests to `v1beta1`. Objects created as `v1alpha1` are read back as
`v1beta1` with nothing to migrate. The validating webhooks moved to new paths with this change, so
while the manager pods are replaced during an upgrade from v0.1.0-alpha.12 or earlier, creating or
changing a `ModelDeployment` or `PausePool` can be refused (the webhooks fail closed); running models
are not affected.

The webhook that records who approved a paused promotion is newer than v0.1.0-beta.1. While the manager
pods are replaced during an upgrade from that release or an earlier one, creating or changing a
`ModelDeployment` can be refused in the same way; running models are not affected.

**2. Prepare each tenant namespace.** With the TLS sidecar, pods mount a fixed-name Secret and stay
in `ContainerCreating` until it exists (first command). The network policies apply either way.
The `config/` paths here and in the later steps are in a checkout of the release
(`git clone --branch v0.1.0-beta.2 https://github.com/amphoralabs/amphora`):

```bash
NS=team-a
sed "s/NAMESPACE/$NS/g" config/podtls/tenant/serving-certificate.yaml | kubectl apply -n "$NS" -f -
kubectl apply -n "$NS" -f config/podtls/tenant/model-pod-ingress-tls.yaml   # or config/networkpolicy/ without TLS
kubectl apply -n "$NS" -f config/networkpolicy/model-pod-egress.yaml        # with or without TLS
```

**3. Deploy a model.** Create a `ModelDeployment` in the tenant namespace, then send requests to the
`amphora-proxy` Service with `X-Amphora-Model: <namespace>/<name>`. Until you turn on caller identity
(next step), any caller that can reach the Service can use any model.

**4. Identify callers.** The proxy can require a client certificate from every caller and let it reach
only the models in the namespace the certificate names. With Helm, run
`helm upgrade --install amphora oci://ghcr.io/amphoralabs/charts/amphora --version 0.1.0-beta.2 -n amphora-system --create-namespace --reset-then-reuse-values --set proxy.callerCertificates.enabled=true`
(Helm 3.14 or newer). With kustomize, change `config/samples/podtls` to `config/samples/podtls-callers`
under `resources` in step 1's kustomization, and keep the images and the patch.
This adds a CA for callers (the `amphora-callers` issuer in
`amphora-system`), issues the proxy a serving certificate, and switches the `amphora-proxy` Service from
http to https on the same port, so change your clients at the same time.

Then issue one certificate per tenant, as the cluster administrator. Its common name is the tenant
namespace:

```bash
NS=team-a
sed "s/NAMESPACE/$NS/g" config/callers/caller-certificate.yaml | kubectl apply -n amphora-system -f -
kubectl wait --for=condition=Ready "certificate/amphora-caller-$NS" -n amphora-system --timeout=60s
umask 077                                       # the files below are for you only
for f in tls.crt tls.key ca.crt; do
  kubectl get secret "amphora-caller-$NS" -n amphora-system -o "go-template={{index .data \"$f\" | base64decode}}" > "$f"
done
```

Give the three files to that tenant only: whoever holds `tls.key` can call that tenant's models. From
inside the cluster:

```bash
curl --cert tls.crt --key tls.key --cacert ca.crt -H 'X-Amphora-Model: team-a/llm' \
  https://amphora-proxy.amphora-system.svc:8080/v1/models
```

Without a certificate the answer is `401`, and for another tenant's model `403`. cert-manager renews the
certificate in the Secret (it lasts 90 days by default), but not the copies you handed out: replace them
before they expire. There is no revocation list: to shut out a leaked key sooner, replace the CA, which
ends every caller's certificate, and hand out new ones:

```bash
kubectl delete secret amphora-caller-ca -n amphora-system
until kubectl get secret amphora-caller-ca -n amphora-system; do sleep 1; done
kubectl delete secret amphora-proxy-serving amphora-caller-team-a -n amphora-system   # and every other tenant's
until kubectl get secret amphora-proxy-serving -n amphora-system; do sleep 1; done
old=$(kubectl get pods -n amphora-system -l app.kubernetes.io/component=proxy -o name)
kubectl rollout restart deployment/amphora-proxy -n amphora-system
echo "$old" | xargs kubectl wait --for=delete -n amphora-system --timeout=5m
```

The old certificates work until the last command returns: a proxy that is told to stop keeps serving for a
few seconds.

To use certificates from your own CA instead, give the proxy `-tls-cert`, `-tls-key` and
`-tls-client-ca`, and set `scheme: HTTPS` on its liveness and readiness probes, as
`config/callers/proxy-patch.yaml` does.

To let callers sign in with your OpenID Connect provider as well, also add to the proxy, with one patch
in the kustomization of step 1 (tokens are only accepted over https, so keep the setting above; the
tenant claim must hold the caller's tenant namespace; how tokens are checked is in
[OpenID Connect tokens](security-controls.md#openid-connect-tokens-opt-in)):

```yaml
- target: {kind: Deployment, labelSelector: app.kubernetes.io/component=proxy}
  patch: |-
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --oidc-issuer=https://idp.example.com/realms/ai}
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --oidc-audience=amphora}
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --oidc-tenant-claim=amphora_tenant}
```

Callers then send `Authorization: Bearer <token>`. The proxy must be able to reach the issuer over
https (add `--oidc-ca` for a private CA).

**Optional: behind an inference gateway.** To keep an Envoy-based inference gateway in front instead
of the `amphora-proxy` Service, Amphora answers the gateway's external authorization checks and the
gateway routes to the pods that passed the release checks; how it works and what the gateway must do
is in [Behind an inference gateway](security-controls.md#behind-an-inference-gateway-opt-in). The
manifests below are for Istio or agentgateway as the gateway (tested by `make test-gateway` with Istio
1.32.2 and by `make test-gateway GATEWAY=agentgateway` with agentgateway v1.8.1, both with Gateway API
v1.7.0 and Gateway API Inference Extension v1.6.2 on a single-node kind cluster):

1. In step 1, use `config/samples/gateway` instead of `config/samples/podtls`. It adds
   `amphora-gatekeeper` (the proxy image in `-ext-authz` mode, over mutual TLS) to `amphora-system`,
   and gives the manager `--pod-tls-gateway-clients=amphora-gateway`.
2. Set up the gateway (the common name of a caller's client certificate is its tenant namespace).

   With **Istio**:
   - Install it with the settings in `config/gateway/istio/mesh-config.yaml`, which register
     `amphora-gatekeeper` as an external authorization provider that fails closed, for example
     `istioctl install -f config/gateway/istio/mesh-config.yaml`.
   - Create a Gateway with `gatewayClassName: istio`, an HTTPS listener that verifies your callers'
     client certificates (`gateway.istio.io/tls-terminate-mode: MUTUAL`) and the annotation
     `proxy.istio.io/config: '{"gatewayTopology":{"forwardClientCertDetails":"SANITIZE_SET"}}'`. In
     the Gateway's namespace:

     ```bash
     sed 's/GATEWAY_NAME/<gateway>/g' config/gateway/istio/gateway-namespace.yaml | kubectl apply -n <gateway-namespace> -f -
     ```

     This issues the gateway's client certificate (`amphora-gateway`, from `amphora-ca`), lets the
     gateway read it, and sends every request through the check.

   With **agentgateway** (installed with its `inferenceExtension.enabled=true` Helm value):
   - In the Gateway's namespace and in `amphora-system`:

     ```bash
     sed 's/GATEWAY_NAME/<gateway>/g' config/gateway/agentgateway/gateway-namespace.yaml | kubectl apply -n <gateway-namespace> -f -
     sed 's/GATEWAY_NAMESPACE/<gateway-namespace>/g' config/gateway/agentgateway/system.yaml | kubectl apply -n amphora-system -f -
     ```

     This issues the gateway's client certificate (`amphora-gateway`, from `amphora-ca`), mounts it
     into the gateway pod (parameters `amphora-gateway`), sends every request through the check before
     a route is chosen, and lets that check call `amphora-gatekeeper`.
   - Create a Gateway with `gatewayClassName: agentgateway` that uses those parameters
     (`spec.infrastructure.parametersRef`) and verifies your callers' client certificates
     (`spec.tls.frontend.default.validation` with `mode: AllowValidOnly` and your callers' CA bundle);
     the head of `gateway-namespace.yaml` shows the fields.
3. In each tenant namespace, after step 2 of the install, with `<gateway>` being `istio` or
   `agentgateway`:

   ```bash
   sed -e 's/GATEWAY_NAMESPACE/<gateway-namespace>/g' -e "s/NAMESPACE/$NS/g" config/gateway/<gateway>/tenant.yaml | kubectl apply -n "$NS" -f -
   ```

   This makes the gateway call model pods over mutual TLS, checking that they present the tenant's
   certificate, and lets the gateway's namespace reach their sidecar port.
4. For each deployment, create an `InferencePool` that selects `amphora.amphora.sh/hijacked-by: <name>`
   and `amphora.amphora.sh/serving: "true"` on target port `8443`, with its endpoint picker, and an
   `HTTPRoute` from the Gateway to it. For gradual rollouts, add a second pool on
   `amphora.amphora.sh/serving: "next"` and a route rule that sends `X-Amphora-Version: next` to it
   ([example](security-controls.md#behind-an-inference-gateway-opt-in)). `test/gateway/testdata/`
   has a complete example.
5. Optional: to let callers without a client certificate sign in with your OpenID Connect provider,
   give `amphora-gatekeeper` the `--oidc-*` flags of step 4 (with the target
   `labelSelector: app.kubernetes.io/component=gatekeeper`), add to the Gateway a second HTTPS listener
   that does not ask for a client certificate (Istio: without the `MUTUAL` option; agentgateway: an entry
   for its port under `spec.tls.frontend.perPort` with no `validation`), and remove the token in each
   tenant route rule so model servers never receive it:

   ```yaml
   filters: [{type: RequestHeaderModifier, requestHeaderModifier: {remove: [Authorization]}}]
   ```

   `test/gateway/testdata/` has an example, with Dex as the provider.

**Optional: require signed model images.** Sign each model image by digest with cosign v3.1 or newer
(tested with v3.1.6) and give the manager the public key:

```bash
cosign generate-key-pair                                  # once; keep cosign.key secret
cosign signing-config create --out signing-config.json    # once: no transparency log
cosign sign --key cosign.key --signing-config signing-config.json registry.example/models/llm@sha256:<digest>
kubectl create configmap amphora-image-signing -n amphora-system --from-file=cosign.pub
```

Verification needs only the key and the registry, not a transparency-log entry, so it also works where
the public Sigstore services are unreachable. Without `--signing-config`, cosign also records each
signature in the public Rekor log.

Then give the manager the flag and mount the ConfigMap, with one more patch in the kustomization of
step 1:

```yaml
- target: {kind: Deployment, labelSelector: control-plane=controller-manager}
  patch: |-
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --image-signing-public-key=/etc/amphora/signing/cosign.pub}
    - {op: add, path: /spec/template/spec/containers/0/volumeMounts/-, value: {name: image-signing, mountPath: /etc/amphora/signing, readOnly: true}}
    - {op: add, path: /spec/template/spec/volumes/-, value: {name: image-signing, configMap: {name: amphora-image-signing}}}
```

Keep the `/-`: an `add` to `volumeMounts` or `volumes` without it replaces the list and drops the
webhook's certificate. For a private registry, mount a Docker config Secret into the manager the same
way and set `DOCKER_CONFIG` to its directory. From then on, `spec.image` must be pinned by digest.

Images signed keylessly (`cosign sign registry.example/models/llm@sha256:<digest>` with no key, for
example in a CI workflow) need no key of yours: trust the signer's identity instead of, or beside, the
key. Put the Sigstore trusted root, which `cosign initialize` writes to
`~/.sigstore/root/tuf-repo-cdn.sigstore.dev/targets/trusted_root.json`, in the same ConfigMap
(`--from-file=trusted_root.json`) and give the manager these arguments in the patch above,
whose volume and volume mount stay. Without a key of your own, leave `cosign.pub` out of the ConfigMap
and `--image-signing-public-key` out of the patch:

```yaml
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --image-signing-oidc-issuer=https://token.actions.githubusercontent.com}
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --image-signing-identity=https://github.com/example/images/.github/workflows/sign.yml@refs/heads/main}
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --image-signing-trusted-root=/etc/amphora/signing/trusted_root.json}
```

(`--image-signing-identity-regexp` matches several identities; anchor it with `^` and `$`.) The
manager reads the trusted root when it starts: when Sigstore rotates its keys, update the file in the
ConfigMap and restart the manager
(`kubectl rollout restart deployment/amphora-controller-manager -n amphora-system`), or new signatures
stop verifying.

**Optional: require signed model files.** Sign the model directory with the OpenSSF tool and give the
manager the public key and the verifier image:

```bash
pip install model-signing certifi pyOpenSSL     # model-signing 1.1.1 needs both but does not install them
openssl ecparam -name prime256v1 -genkey -noout -out model.key     # keep model.key secret
openssl ec -in model.key -pubout -out model.pub
model_signing sign key models/llm --private_key model.key --signature models/llm.sig
kubectl create configmap amphora-model-signing -n amphora-system --from-file=model.pub
```

Give the manager the key and the verifier image the same way:

```yaml
- target: {kind: Deployment, labelSelector: control-plane=controller-manager}
  patch: |-
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --model-signing-public-key=/etc/amphora/model-signing/model.pub}
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --model-verifier-image=ghcr.io/amphoralabs/amphora-modelverify:v0.1.0-beta.2}
    - {op: add, path: /spec/template/spec/containers/0/volumeMounts/-, value: {name: model-signing, mountPath: /etc/amphora/model-signing, readOnly: true}}
    - {op: add, path: /spec/template/spec/volumes/-, value: {name: model-signing, configMap: {name: amphora-model-signing}}}
```

Models signed with a certificate or keylessly need no key of yours; trust their signer instead,
alone or alongside a key. For models from NVIDIA NGC, which NVIDIA signs with a certificate, trust
NVIDIA's model signing root and fetch each model's signature next to its files:

```bash
curl -fsS https://api.ngc.nvidia.com/v2/catalog/models/public-key -o nvidia-model-signing-root.pem
ngc registry model download-version-signature nvidia/tao/dashcamnet:pruned_onnx_v1.0.5 --dest signatures
kubectl create configmap amphora-model-signing -n amphora-system --from-file=nvidia-model-signing-root.pem
```

and give the manager `--model-signing-certificate-roots=/etc/amphora/model-signing/nvidia-model-signing-root.pem`
in place of (or beside) `--model-signing-public-key`. For keyless signatures
(`model_signing sign sigstore`), give the signer's identity and its OIDC issuer, and the Sigstore trusted
root, which `cosign initialize` writes to `~/.sigstore/root/tuf-repo-cdn.sigstore.dev/targets/trusted_root.json`:

```yaml
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --model-signing-oidc-issuer=https://token.actions.githubusercontent.com}
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --model-signing-identity=https://github.com/example/models/.github/workflows/sign.yml@refs/heads/main}
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --model-signing-trusted-root=/etc/amphora/model-signing/trusted_root.json}
```

(`--model-signing-identity-regexp` matches several identities.) Sigstore rotates its keys: refresh the
trusted root when it does, or new signatures stop verifying. A signature is accepted when any trusted
signer verifies it, and the audit record names which one did.

Then put the directory and its signature on a volume and name them in the deployment, pointing the
server at the mount path:

```yaml
spec:
  modelFiles:
    persistentVolumeClaim: model-store
    path: models/llm
    signaturePath: models/llm.sig     # outside path
    mountPath: /models                # e.g. vllm serve /models
```

Sign only what the server needs to load. A model folder holding Python files (custom modeling code
a server runs with `--trust-remote-code`) is refused, and so is one holding pickle-format weights
(`.bin`, `.pt`, `.pth`, `.pkl`, `.pickle`, `.ckpt`, or recognisable pickle content under another
name, see [limitations](limitations.md)) beside
`.safetensors` ones: delete the pickle copies before signing. A file named `.safetensors` that does not start
as a safetensors file does is refused too. With verified model files, Amphora also refuses settings that turn on remote code. For a
model that needs its own code, the cluster operator can give the manager `--allow-model-remote-code`,
which allows both for every deployment and notes in the audit record how many Python files each
verified folder held. When upgrading, update the `amphora-modelverify` image together with the manager:
an earlier verifier image does not know the flag the manager then passes to it.

**Optional: put a model server you already run behind the gate.** For a vLLM Deployment or KServe
predictor that Amphora does not create, the [pod gate](security-controls.md#pod-gate-for-model-servers-amphora-does-not-run-opt-in)
checks every pod of a namespace you label. Turn on signed images, and signed model files if you use
them, as above; then mark the namespace and block its outbound connections (below). The gate checks what
runs, not who reaches it: behind a gateway in gateway mode, such servers are only partly protected
from another tenant's approved requests (see [limitations](limitations.md)). In releases after
v0.1.0-beta.2 a namespace with a `control-plane` label or `kubernetes.azure.com/managedby=aks` never gets
the stamp that the last command waits for, on any cluster ([why](#on-aks)): remove that label first.

```bash
NS=team-a
kubectl label namespace "$NS" amphora.amphora.sh/gate=enforce
kubectl annotate namespace "$NS" amphora.amphora.sh/allowed-regions=eu-west-1       # optional
kubectl annotate namespace "$NS" amphora.amphora.sh/require-model-files=true        # optional
kubectl apply -n "$NS" -f config/networkpolicy/gated-namespace-egress.yaml
# Wait until the manager has stamped the namespace before creating servers in it.
until kubectl get namespace "$NS" -o jsonpath='{.metadata.annotations.amphora\.amphora\.sh/gated-since}' | grep -q .; do sleep 1; done
```

Pods created before that stamp (`amphora.amphora.sh/gated-since`), including ones running when the
namespace was labelled, may not have been checked: re-create them.

In gateway mode, declare the model names an llm-d `InferencePool` serves so that the check can approve
them (a KServe `LLMInferenceService` pool declares its own):

```bash
kubectl annotate inferencepool -n "$NS" qwen amphora.amphora.sh/models=Qwen/Qwen2.5-0.5B-Instruct
kubectl get configmap -n amphora-system amphora-external-models -o jsonpath='{.data.models\.json}'
```

The ConfigMap shows, for each declared name, whether it can be served and why not.

Pin and sign every image of the server, and declare its model files with annotations on the pod
template (not on the Deployment itself); paths are relative to the volume's root:

```yaml
  template:
    metadata:
      annotations:
        amphora.amphora.sh/model-volume: models
        amphora.amphora.sh/model-path: models/llm
        amphora.amphora.sh/model-signature: models/llm.sig
    spec:
      containers:
      - name: server
        image: registry.example/models/llm@sha256:<digest>
        volumeMounts: [{name: models, mountPath: /models, subPath: models/llm, readOnly: true}]
      volumes: [{name: models, persistentVolumeClaim: {claimName: model-store}}]
```

The gate checks a pod when it is created, so pods that were already running when you labelled the
namespace keep running unchecked until you restart them (`kubectl rollout restart deployment/<name> -n "$NS"`).
A refused pod is never created: a Deployment with the default rolling update keeps its old pods, and
the reason is in its events (`kubectl get events -n "$NS" --field-selector reason=FailedCreate`). A pod
whose model files do not match their signature stays in `Init:Error`, and
`kubectl logs <pod> -c amphora-modelverify` names the changed files.

**Optional: keep an audit record.** See [the audit record](audit.md#setting-it-up).

## On OpenShift

Tested by hand, in two setups:

- **With a GPU**, on 2027-01-01: a build of `main`, installed with Helm, on OpenShift 4.22.27 on Azure (three control-plane nodes and one node with an
  NVIDIA A100), with vLLM and the NVIDIA GPU Operator from OpenShift's software catalog, time-sliced and with MIG. [What was checked](gpu-validation.md#openshift-run-2027-01-01).
- **Without a GPU**, on 2026-12-31: v0.1.0-beta.2 on OpenShift 4.22.14 (OpenShift Local, one node), installed with kustomize and with
  Helm. The checks used a stub model server and, in place of the GPU Operator's, a `RuntimeClass` named `nvidia` that runs `crun`; vLLM (its CPU build, with
  Qwen2.5-0.5B) was run separately. Signed model files, the pod gate and vLLM were checked with the kustomize install only.

Both installs followed the steps above, without changes for OpenShift. Not tested: OpenShift AI, Azure Red Hat OpenShift and other managed OpenShift services, other OpenShift versions, several GPU nodes, and signed
model files or the pod gate with a GPU.

Everything ran under OpenShift's default `restricted-v2` security context constraint: the manager, the proxy and the model pods. These worked without a GPU:
releasing a new version while requests kept being answered, signed model files (a changed file was refused), regions, the network policies, the pod gate
for an ordinary Deployment that Amphora did not create, and uninstalling. Two things differ from other clusters:

**`PausePool` needs one more permission with v0.1.0-beta.2 and earlier.** OpenShift refuses the pool's pods with `cannot set blockOwnerDeletion`, and the
pool stays empty; deployments still start, without the faster start. Grant it:

```bash
kubectl create clusterrole amphora-pausepool-finalizers --verb=update --resource=pausepools.amphora.amphora.sh/finalizers
kubectl create clusterrolebinding amphora-pausepool-finalizers --clusterrole=amphora-pausepool-finalizers \
  --serviceaccount=amphora-system:amphora-controller-manager
```

The permission was added after v0.1.0-beta.2. Remove these two objects when you upgrade or uninstall:
`kubectl delete clusterrole,clusterrolebinding amphora-pausepool-finalizers`.

**vLLM needs a writable home folder.** OpenShift runs containers under a random user ID whose home is `/`, which it may not write to. With more
shared memory, which it needs on any cluster, the stock CPU image of vLLM v0.36.0 starts there and reports healthy, but stops at the first
request (`Permission denied: '/.triton'`). The GPU image of vLLM v0.34.0 does not start at all (`Permission denied: '/.cache'`). Set `HOME` as well:

```yaml
spec:
  env: [{name: HOME, value: /tmp}]
  volumes: [{name: shm, mountPath: /dev/shm, emptyDir: {medium: Memory, sizeLimit: 2Gi}}]
```

Turn on the [release gate](release-gate.md) with a canary prompt: without one, the CPU server without `HOME` was put into service and failed at its first
request; with one, it never received traffic.

**Upgrading** from v0.1.0-beta.2 to a build of `main` was tested there on 2027-01-01, with Helm and with kustomize, as described above, without options
specific to OpenShift (only the image names changed), with a stub model server. The running model kept its pod, every request was answered (one every 200 ms), and a `PausePool` that had stayed empty
filled by itself. Not tested: going back to v0.1.0-beta.2.

## On AKS

Tested on 2027-01-01 with v0.1.0-beta.2 on Azure Kubernetes Service 1.36.6 with NVIDIA A100 nodes and Cilium network policies: the
[GPU validation suite](gpu-validation.md#aks-run-2027-01-01) (kustomize install), the [uninstall guide](uninstall.md) and the
[quick start](quickstart.md) (Helm). AKS differs in two ways.

**AKS changes webhooks, and v0.1.0-beta.2 and earlier let it.** AKS makes the webhooks that Amphora installs skip its own
namespaces. Releases after v0.1.0-beta.2 carry the label `admissions.enforcer/disabled: "true"` on both webhook
configurations, which tells AKS to leave them alone. With v0.1.0-beta.2 on AKS:

- Every `helm upgrade`, a changed setting included, stops with `conflict with "admissionsenforcer"` unless you add
  `--force-conflicts` each time (Helm 4, tested with 4.3.3; Helm 3 was not tested). `helm rollback` was not tested there.
- In a namespace labelled `control-plane=true` or `kubernetes.azure.com/managedby=aks` the API server does not call
  Amphora's webhooks: an invalid `ModelDeployment` is accepted, and the pod gate does not check pods, even with
  `amphora.amphora.sh/gate=enforce`, although Amphora counts them as checked. Do not put these labels on a namespace that
  runs models. If one had such a label, remove it and re-create the pods that were created while it was there: upgrading
  does not find them once the label is gone. (Tested with the first label; the second is in the same rule.)

**The first upgrade from v0.1.0-beta.2 or earlier to a later release** has to take the webhooks back from AKS, once:

- With Helm, add `--force-conflicts` to that `helm upgrade`. Later upgrades do not need it. (Tested on AKS 1.36.6 on 2027-01-01
  with the chart and manager built from source; on a fresh install AKS left the webhooks alone.)
- With kustomize, apply that release once with `kubectl apply --server-side --force-conflicts -k .`. A plain `kubectl apply`
  reports success but leaves AKS's change in place. (`--server-side --force-conflicts` was tested on AKS 1.36.6 on
  2027-01-02, under traffic and with images built from source; the plain apply in kind, with AKS's change made by hand.)

Then check that AKS's change is gone; this prints nothing:

```bash
kubectl get mutatingwebhookconfiguration/amphora-mutating-webhook-configuration \
  validatingwebhookconfiguration/amphora-validating-webhook-configuration -o yaml | grep kubernetes.azure.com/managedby
```

**Pods in namespaces with AKS's labels never count as checked** in releases after v0.1.0-beta.2. While a namespace has a
`control-plane` label (any value) or `kubernetes.azure.com/managedby=aks`, Amphora does not stamp it as gated, and behind an
inference gateway it refuses requests for model servers there that Amphora did not create (reason `NamespaceHasCloudLabels`), on every cluster, not
only on AKS. After you remove the label, re-create the pods.

AKS sets the nodes' region label itself and refuses to change it.

## Going back to the previous release

Tested by hand in kind with a stub model server, from v0.1.0-beta.2 back to v0.1.0-beta.1 and forward again (CI does not repeat it). The
running model kept its pod and answered every request, one every 200 ms. After the switch, creating a model and releasing a new version
worked on the older release.

**With kustomize:** apply the older release's manifests again (its `ref` and all its image tags, the sidecar's included).

**With Helm 4** (tested with 4.3.3), add `--server-side=false`. Helm 3 does not have this option, and going back with it was not tested:

```bash
helm history amphora -n amphora-system
helm rollback amphora <revision> -n amphora-system --server-side=false
```

Without that option, going back from v0.1.0-beta.2 to v0.1.0-beta.1 stops halfway with `server-side apply failed` for
`amphora-mutating-webhook-configuration`. The older manager and proxy then run and models keep answering, but every new or changed
`ModelDeployment` is refused, because a webhook that the older release does not serve stays registered. Repeating the rollback with the option
reports success but does not repair it. Upgrade to v0.1.0-beta.2 again: changes are then accepted
again. Going back with the option after such a repair was not tested.

Right after a switch in either direction, the first change to a `ModelDeployment` can be refused or time out while the old manager pods stop:
repeat it. In the test it was accepted within 12 seconds. The test used no setting that the older release does not know: remove such
settings first. Going back to a release that only knows `v1alpha1` is [not supported](limitations.md).

## When a machine stops

**Planned (maintenance, a restart): run
`kubectl drain <node> --ignore-daemonsets --delete-emptydir-data` first.** The proxy on that machine finishes
requests that end within about 15 seconds (`-shutdown-delay` plus `-shutdown-timeout`), while new connections go to
the other one: in a test in kind with short requests, 0 of 3,480 failed. Longer answers may be cut off, by the proxy
or because their model moves. A model
on the machine starts again on another node that fits it and does not answer until it is ready there; if no
node fits, it waits as `Pending`. Draining also cordons the node: until `kubectl uncordon <node>` it gets no new
model, release or PausePool pods, while what already runs on a node that is only cordoned keeps running.

**A restart without draining:** if the machine is back before Kubernetes gives its pods up (see below), the
models start again on it, but their pods get new addresses. Amphora withdraws a model's old address, runs the
eval gate again and publishes the new one when it passes, so the model answers again after it has loaded and
been checked. Until a manager runs again and has seen the restart, the old address stays published. If another
pod has been given it since, requests for the model go to that pod; with the [TLS
sidecar](security-controls.md), the proxy refuses a pod of another tenant. Behind an [inference
gateway](security-controls.md#behind-an-inference-gateway-opt-in), the pod also keeps its serving label until
then, so the gateway can send it requests before it has been checked again. If an update was waiting, under way
or had failed, the restarted model is still the old version: it is replaced by the current spec, which must pass
the gate and then takes all traffic at once. Earlier failures still count: after three in a row the model is
`PromotionPaused` and does not answer until you [approve it](release-gate.md). Releases up to v0.1.0-beta.1
could keep the old address when the managers restarted together with the model (a cluster of one machine), with
the same risk, and the model did not answer until its pod was replaced.

**Unplanned (a crash, a lost network):** Kubernetes needs about 50 seconds to notice.

- *A proxy ran there.* Until then, about half of the new connections still go to it and get no answer, and a
  connection that hangs does not recover by itself. Give clients a short connection timeout (for example 2
  seconds) and let them retry. In a test in kind, 20 clients without either were all waiting within 4 seconds;
  20 that did both had 4 failures in 1,147 requests.
- *A model ran there.* Requests to it fail with 502, within 25 seconds in a test in kind (not
  measured in gateway mode, where the gateway holds these connections, not the proxy). Once Kubernetes
  has noticed, new requests wait for the model for the proxy's `-deferral-timeout` and then get 503. Kubernetes gives
  the pod up after five more minutes, and the model then starts on another node that fits it: in a test in
  kind it answered again after 6 minutes, with a stand-in model that starts in seconds. To move it sooner,
  once the node is `NotReady`, delete its pod yourself: `kubectl delete pod <pod> -n <namespace> --wait=false`.

These times were measured with one proxy on the machine that failed and one elsewhere, or one model there and
the proxy elsewhere, without a cloud load balancer in front, and depend on the cluster's settings.

## Verifying a release
Images are signed keyless with cosign and each release carries a CycloneDX SBOM per image. The
`amphora-audit` binaries come with a keyless-signed checksums file ([checking them](audit.md#setting-it-up)).

To check an image, with cosign v3.1 or newer:

```bash
cosign verify ghcr.io/amphoralabs/amphora-manager:v0.1.0-beta.2 \
  --certificate-identity-regexp 'https://github.com/amphoralabs/amphora/\.github/workflows/release\.yml@refs/tags/v.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Images of releases up to v0.1.0-beta.1 need `--new-bundle-format=false`: they are signed in cosign's older
format, and without the flag cosign v3 checks only the build provenance where a release has one, not the
image signature. Leave the flag out, as above, for images of later releases and for the chart.

Each image and each `amphora-audit` binary also has signed SLSA build provenance: which workflow,
commit and tag built that exact digest. Check it with the GitHub CLI (releases up to v0.1.0-alpha.11
have none):

```bash
V=<version>
gh attestation verify oci://ghcr.io/amphoralabs/amphora-manager:$V --repo amphoralabs/amphora \
  --signer-workflow amphoralabs/amphora/.github/workflows/release.yml --source-ref refs/tags/$V
```

The other images (`amphora-proxy`, `amphora-podtls`, `amphora-modelverify`) are checked the same way.
For releases up to v0.1.0-alpha.14, check the manager image as `ghcr.io/amphoralabs/amphora`.

The Helm chart is signed and attested the same way, from v0.1.0-alpha.13 on. Its version has no
leading `v`:

```bash
cosign verify ghcr.io/amphoralabs/charts/amphora:0.1.0-beta.2 \
  --certificate-identity-regexp 'https://github.com/amphoralabs/amphora/\.github/workflows/release\.yml@refs/tags/v.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
gh attestation verify oci://ghcr.io/amphoralabs/charts/amphora:0.1.0-beta.2 --repo amphoralabs/amphora \
  --signer-workflow amphoralabs/amphora/.github/workflows/release.yml --source-ref refs/tags/v0.1.0-beta.2
```

Maintainers can check the release pipeline without publishing: **Actions -> Release -> Run workflow**
builds every image and its SBOM but never pushes, signs, attests, or creates a release. Publishing happens
only when a `vX.Y.Z` tag is pushed.
