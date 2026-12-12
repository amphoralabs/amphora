# Install

> Early development, not production-ready. This is the path `make test-deploy` exercises on a
> single-node kind cluster with a stub model, and that `test/gpu/` installs on a single-node k3s cluster
> with one NVIDIA L4 and vLLM. It has not been run on a multi-node cluster or with MIG.
> The newest pre-release, `v0.1.0-alpha.3`, predates most of what these docs describe (signed images
> and model files, the audit record, the pod gate, checkers, safe replacement and gradual rollout).
> Until the next pre-release, build the images from `main` with the `Dockerfile*` files in the repository root
> to use them.

**Prerequisites**
- Kubernetes 1.34 or newer (OpenShift 4.21 or newer). CI runs the controller tests against 1.34 and
  the kind e2e and deploy tests against the newest version kind ships.
- [cert-manager](https://cert-manager.io) (the webhook, and the optional TLS sidecar, get their
  certificates from it; tested with v1.21.2 and v1.21.3).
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
- https://github.com/amphoralabs/amphora//config/samples/podtls?ref=v0.1.0-alpha.3
images:
- {name: controller, newName: ghcr.io/amphoralabs/amphora, newTag: v0.1.0-alpha.3}
- {name: proxy, newName: ghcr.io/amphoralabs/amphora-proxy, newTag: v0.1.0-alpha.3}
patches:
- target: {kind: Deployment, labelSelector: control-plane=controller-manager}
  patch: |-
    - op: add
      path: /spec/template/spec/containers/0/args/-
      value: --pod-tls-sidecar-image=ghcr.io/amphoralabs/amphora-podtls:v0.1.0-alpha.3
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

**Optional: keep an audit record.** See [the audit record](audit.md#setting-it-up).

## Verifying a release
Images are signed keyless with cosign and each release carries a CycloneDX SBOM per image:

```bash
cosign verify ghcr.io/amphoralabs/amphora:v0.1.0-alpha.3 \
  --certificate-identity-regexp 'https://github.com/amphoralabs/amphora/\.github/workflows/release\.yml@refs/tags/v.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Maintainers can check the release pipeline without publishing: **Actions -> Release -> Run workflow**
builds every image and its SBOM but never pushes, signs, or creates a release. Publishing happens
only when a `vX.Y.Z` tag is pushed.
