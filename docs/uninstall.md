# Uninstall

This removes Amphora from a cluster and leaves nothing of it behind. The order matters: run the steps
as written. If Amphora was already partly removed, go to [if something is stuck](#if-something-is-stuck).

Removing Amphora stops what it enforces. Models deployed with a `ModelDeployment` are deleted with it
(step 1). Model servers in namespaces under the pod gate keep running, but nothing checks new pods there
any more, and nothing blocks their outbound connections once step 4 removes the network policies.

## 1. Delete the deployments while Amphora is still running

```bash
kubectl delete modeldeployments,pausepools --all -A --timeout=5m
```

Each `ModelDeployment` carries a finalizer that the running controller removes once it has released the
deployment's place on its GPU. Its pods and the pools' idle pods are then deleted by Kubernetes. Do
this first: if the controller is gone, the deletion waits forever.

## 2. Take namespaces out of the pod gate

```bash
kubectl label namespace -l amphora.amphora.sh/gate amphora.amphora.sh/gate-
```

The running manager then removes the namespace's `amphora.amphora.sh/gated-since` annotation. If it is
already gone, remove it by hand: `kubectl annotate namespace <name> amphora.amphora.sh/gated-since-`.

Pods that are already running are not changed. Pods the gate let in keep the model-file check it
added, which still works without Amphora (the verifier image is public and the key is inside the pod).
To drop that check as well, restart them (for example `kubectl rollout restart deployment/<name>`).

## 3. Remove the operator and proxy

From the folder you installed from (see [install](install.md)):

```bash
kubectl delete -k . --ignore-not-found --timeout=5m
```

If you no longer have that folder, delete what the release installs, using the version you installed
(`config/default` instead of `config/samples/podtls` if you installed without TLS):

```bash
kubectl delete -k "https://github.com/amphoralabs/amphora//config/samples/podtls?ref=v0.1.0-beta.1" \
  --ignore-not-found --timeout=5m
```

If you installed with Helm (the chart in `charts/amphora`), uninstall the release, then delete what the
chart keeps on purpose: the resource definitions (so that uninstalling never deletes every tenant's
deployments) and the namespace:

```bash
helm uninstall amphora -n amphora-system --wait --timeout 5m
kubectl delete crd modeldeployments.amphora.amphora.sh pausepools.amphora.amphora.sh --ignore-not-found
kubectl delete namespace amphora-system --ignore-not-found --timeout=5m
```

Either way, this removes the `amphora-system` namespace (with the manager, the proxy, their
certificates and any signing-key or audit-key Secrets and ConfigMaps you created there), the custom
resource definitions, the admission webhooks, the cluster roles and the cert-manager issuers.

## 4. Clean up the tenant namespaces and the cluster

```bash
# network policies from config/networkpolicy and config/podtls/tenant (all carry this label)
kubectl delete networkpolicy -A -l app.kubernetes.io/name=amphora

# the per-namespace serving certificate used with the TLS sidecar
kubectl get certificate -A --field-selector metadata.name=amphora-model-tls \
  -o jsonpath='{range .items[*]}{.metadata.namespace}{"\n"}{end}' |
  while read -r ns; do kubectl delete certificate,secret amphora-model-tls -n "$ns"; done

# the private key of Amphora's internal CA, which cert-manager keeps after its Certificate is deleted
kubectl delete secret amphora-pod-ca -n cert-manager --ignore-not-found

# the GPU labels you added for Amphora
kubectl label node --all amphora.amphora.sh/gpu-vram-mb- amphora.amphora.sh/gpu-count- amphora.amphora.sh/gpu-mig-capable-
```

The `gated-namespace-egress` policy blocks every outbound connection of every pod in its namespace, so
do not skip the first command. Anything else you added yourself (canary ConfigMaps, the `nvidia`
RuntimeClass, cert-manager, `topology.kubernetes.io/region` labels) belongs to you: remove it only if
nothing else uses it.

## 5. Check that nothing is left

```bash
for k in crd clusterrole clusterrolebinding clusterissuer validatingwebhookconfiguration \
         mutatingwebhookconfiguration namespace; do
  kubectl get "$k" -o name | grep amphora
done
kubectl get secrets,configmaps,certificates,networkpolicies,pods -A | grep amphora
kubectl get nodes,namespaces --show-labels | grep -o 'amphora\.amphora\.sh/[^,]*'
```

No output means Amphora is gone (apart from names of your own that happen to contain "amphora").

## The audit record

The audit bucket or container is not touched. Its entries are locked (S3 compliance mode, or a locked
Azure Blob immutability policy): nobody, including the account's administrators, can delete them until
their retention ends (`--audit-retention`, one year by default), and the bucket or container cannot be
deleted before that. Keep `audit.pub` to verify or report on
the record later. For a trial, set a short retention when you install (for example
`--audit-retention=24h`) so it can be removed soon after.

## If something is stuck

If the operator was removed before step 1, `ModelDeployment`s cannot finish deleting: they keep the
finalizer `modeldeployment.amphora.amphora.sh/scheduler-release`, their model pods keep running, and
the `modeldeployments` resource definition (and any namespace you delete that holds one) stays `Terminating`.
Remove the finalizers, then run step 3 again and continue with step 4:

```bash
kubectl get modeldeployments -A -o jsonpath='{range .items[*]}{.metadata.namespace} {.metadata.name}{"\n"}{end}' |
  while read -r ns name; do
    kubectl patch modeldeployment "$name" -n "$ns" --type=merge -p '{"metadata":{"finalizers":null}}'
  done
```

Only do this once the controller is gone: it skips the controller's own cleanup, which no longer
matters then. If creating pods fails with an error that names an `amphora` webhook, the webhook
configurations outlived the manager; remove them:

```bash
kubectl delete mutatingwebhookconfiguration amphora-mutating-webhook-configuration --ignore-not-found
kubectl delete validatingwebhookconfiguration amphora-validating-webhook-configuration --ignore-not-found
```
