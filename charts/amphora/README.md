# Amphora Helm chart

Installs the Amphora operator (manager) and proxy with TLS to model pods: the same objects as
`config/samples/podtls` (see [install](../../docs/install.md)). The templates are generated from that
overlay by `make chart`, and CI (`make chart-check`) fails if the chart installs anything else.

Needs cert-manager in the `cert-manager` namespace, as the kustomize install does.

Each release publishes the chart to ghcr.io (listed on
[Artifact Hub](https://artifacthub.io/packages/helm/amphora/amphora)), signed like the images
([verifying a release](../../docs/install.md#verifying-a-release)):

```bash
helm install amphora oci://ghcr.io/amphoralabs/charts/amphora --version 0.1.0-alpha.14 \
  -n amphora-system --create-namespace
```

From a checkout, `helm install amphora ./charts/amphora -n amphora-system --create-namespace` installs the
same chart.

## Values

| Value | Default | What it sets |
|---|---|---|
| `manager.image.repository` / `.tag` | `ghcr.io/amphoralabs/amphora` / the chart's `appVersion` | manager image |
| `manager.replicas` | `2` | manager replicas (one leader reconciles; all serve the webhooks) |
| `manager.resources` | as in `config/manager` | manager container resources |
| `manager.extraArgs` | `[]` | flags appended to the manager's (for example `--image-signing-public-key=...`) |
| `proxy.image.repository` / `.tag` | `ghcr.io/amphoralabs/amphora-proxy` / `appVersion` | proxy image |
| `proxy.replicas` | `2` | proxy replicas |
| `proxy.resources` | as in `config/proxy` | proxy container resources |
| `proxy.extraArgs` | `[]` | flags appended to the proxy's |
| `podTLS.sidecarImage.repository` / `.tag` | `ghcr.io/amphoralabs/amphora-podtls` / `appVersion` | TLS sidecar image the manager adds to model pods |

Everything else is fixed, as in the kustomize install: cluster-wide objects (resource definitions,
cluster roles, webhooks, cert-manager issuers) have fixed names, so install the chart once per cluster.
The resource definitions are kept when the release is uninstalled, so `helm uninstall` never deletes
every tenant's deployments; [uninstall](../../docs/uninstall.md) removes them afterwards.

Plaintext model-pod traffic (`config/default`) and gateway mode (`config/samples/gateway`) are installed
with kustomize only.
