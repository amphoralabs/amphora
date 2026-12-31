# Install without internet

Amphora itself needs no internet connection: images come from your registry, signatures are checked against keys in the
cluster, and the audit record goes to a store you choose. This page is what to add to the [install steps](install.md) when the cluster cannot reach
any public address.

The steps were tested once by hand on 2026-12-31 with v0.1.0-beta.2: a single-node kind cluster that could reach no public address and
resolve no public name, a private registry with its own CA and a login, a MinIO store, and a stub model server without a GPU.
CI does not repeat this test.

## 1. Collect the files on a connected machine

| What | From |
|---|---|
| Amphora's images: `amphora-manager`, `amphora-proxy`, `amphora-podtls` and, for signed model files, `amphora-modelverify` | `ghcr.io/amphoralabs/<name>:v0.1.0-beta.2` |
| The release's source, which has the manifests | `https://github.com/amphoralabs/amphora/archive/refs/tags/v0.1.0-beta.2.tar.gz` |
| The `amphora-audit` command, if you keep an audit record | the [release page](https://github.com/amphoralabs/amphora/releases/tag/v0.1.0-beta.2) |
| cert-manager's manifest and its images (controller, webhook, cainjector) | [cert-manager](https://cert-manager.io/docs/installation/) |
| Your model server's image, the model files, and the NVIDIA GPU Operator with its images | their publishers |

[Check the signatures](install.md#verifying-a-release) here, before you copy: that needs the internet. Copy the images in a way that keeps their
digests, for example with [crane](https://github.com/google/go-containerregistry/tree/main/cmd/crane), so that you can compare them afterwards:

```bash
V=v0.1.0-beta.2
crane pull --format=oci ghcr.io/amphoralabs/amphora-manager:$V amphora-manager        # connected: a folder to carry over
crane push amphora-manager registry.example/amphora/amphora-manager:$V                # inside: into your registry
crane digest registry.example/amphora/amphora-manager:$V                              # the same digest as on ghcr.io
```

## 2. Install from your registry

Install cert-manager with its images taken from your registry. Then unpack Amphora's source, and in an `install` folder inside it, point the
kustomization of [install step 1](install.md) at the folder next to it instead of GitHub:

```yaml
# kustomization.yaml
resources: [../config/samples/podtls]
images:
- {name: controller, newName: registry.example/amphora/amphora-manager, newTag: v0.1.0-beta.2}
- {name: proxy, newName: registry.example/amphora/amphora-proxy, newTag: v0.1.0-beta.2}
patches:
- target: {kind: Deployment, labelSelector: control-plane=controller-manager}
  patch: |-
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --pod-tls-sidecar-image=registry.example/amphora/amphora-podtls:v0.1.0-beta.2}
```

With signed model files, `--model-verifier-image` must name your registry too. Commands that read files from the release
(`config/...`) work from the unpacked source.

Create the namespace first, because the next steps put a Secret and a ConfigMap in it: `kubectl create namespace amphora-system`.

**If the registry needs a login,** create the Secret, and add the Secret to both Deployments, with one patch for
`control-plane=controller-manager` and the same one for `app.kubernetes.io/component=proxy`:

```bash
kubectl create secret docker-registry registry-login -n amphora-system --docker-server=registry.example \
  --docker-username=<user> --docker-password=<password>
```

```yaml
    - {op: add, path: /spec/template/spec/imagePullSecrets, value: [{name: registry-login}]}
```

Model pods, with their TLS sidecar and model file check, use the `default` ServiceAccount of the tenant namespace: create the same Secret
there and run `kubectl patch serviceaccount default -n <namespace> -p '{"imagePullSecrets":[{"name":"registry-login"}]}'`.

**If the registry or the audit store has a certificate from your own CA,** the machines must trust it to pull images (a setting of
the container runtime). The manager must trust it too when you require signed images, because it reads the signatures from the registry, and both the manager and the proxy
when they write an audit record. Put the CA in a ConfigMap (`kubectl create configmap company-ca -n amphora-system --from-file=ca.crt`) and add to those
Deployments:

```yaml
    - {op: add, path: /spec/template/spec/containers/0/env, value: [{name: SSL_CERT_FILE, value: /etc/company-ca/ca.crt}]}
    - {op: add, path: /spec/template/spec/containers/0/volumeMounts/-, value: {name: company-ca, mountPath: /etc/company-ca, readOnly: true}}
    - {op: add, path: /spec/template/spec/volumes/-, value: {name: company-ca, configMap: {name: company-ca}}}
```

The public CAs in the image stay trusted beside yours. A machine that runs `amphora-audit verify` against such a store needs
`SSL_CERT_FILE` too.

**Signed images in a registry with a login:** the manager also needs the login itself, to read the signatures. Add these to the manager's
patch, after the ones above (`env/-` adds to the list that the `SSL_CERT_FILE` line creates; without that line, create it with
`path: .../env` and a list in the same way):

```yaml
    - {op: add, path: /spec/template/spec/containers/0/env/-, value: {name: DOCKER_CONFIG, value: /etc/registry-login}}
    - {op: add, path: /spec/template/spec/containers/0/volumeMounts/-, value: {name: registry-login, mountPath: /etc/registry-login, readOnly: true}}
    - {op: add, path: /spec/template/spec/volumes/-, value: {name: registry-login, secret: {secretName: registry-login, items: [{key: .dockerconfigjson, path: config.json}]}}}
```

The Helm chart has no values for these patches (`imagePullSecrets`, environment variables, extra volumes), so use kustomize when you need them.

## 3. Sign and check without internet

- **Images:** `cosign sign` with a key and a signing configuration without a transparency log, as in [signed model images](install.md),
  needs only your registry.
- **Model files:** `model_signing sign key` needs no network at all.
- **Audit record:** any S3-compatible store with Object Lock on your network works (`--audit-s3-endpoint`), and
  `amphora-audit verify` needs only that store and the public key.
- **Keyless signatures** are also checked offline, against the trusted root file you provide, but signing keylessly needs Sigstore's
  services, and you have to bring in a new trusted root when Sigstore rotates its keys.
- **OpenID Connect tokens:** the proxy must reach the issuer, so it has to be one on your network.

## What was tested

Everything above except the GPU Operator, keyless signatures, OpenID Connect and the Helm chart. While Amphora was installed and used,
no packet to a public address left the node or its pods, and no pod looked up a public name. A signed image with signed model files served requests; an image without a signature did not start; a
folder with one changed file was refused. `amphora-audit verify` confirmed the record.
