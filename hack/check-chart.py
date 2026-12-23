#!/usr/bin/env python3
"""Fail if the Helm chart does not install exactly what config/samples/podtls does.

Usage: check-chart.py KUSTOMIZE_RENDER HELM_DEFAULT_RENDER CALLERS_RENDER HELM_CALLERS_RENDER \\
           HELM_CUSTOM_RENDER APP_VERSION

KUSTOMIZE_RENDER is `kustomize build config/samples/podtls`. HELM_DEFAULT_RENDER is
`helm template` with default values in namespace amphora-system: it must equal the kustomize
render object for object, apart from what the chart changes on purpose (no Namespace object,
CRDs kept on uninstall, the published images, managed-by Helm). HELM_CALLERS_RENDER, the same with
proxy.callerCertificates.enabled=true, must equal CALLERS_RENDER, the render of
config/samples/podtls-callers, in the same way. HELM_CUSTOM_RENDER is
`helm template` in namespace other-ns with every value set (see the Makefile's chart-check):
nothing may still name amphora-system, and each value must reach its field.
"""
import sys

import yaml

NAMESPACE = "amphora-system"
SIDECAR_FLAG = "--pod-tls-sidecar-image="


def load(path):
    with open(path) as f:
        return [d for d in yaml.safe_load_all(f) if d]


def key(d):
    return (d["kind"], d["metadata"].get("namespace", ""), d["metadata"]["name"])


def container(docs, name):
    for d in docs:
        if d["kind"] == "Deployment" and d["metadata"]["name"] == name:
            return d, d["spec"]["template"]["spec"]["containers"][0]
    sys.exit(f"check-chart: no Deployment {name}")


def expected_from_kustomize(docs, app_version):
    out = {}
    for d in docs:
        if d["kind"] == "Namespace" and d["metadata"]["name"] == NAMESPACE:
            continue
        if d["kind"] == "CustomResourceDefinition":
            d["metadata"].setdefault("annotations", {})["helm.sh/resource-policy"] = "keep"
        labels = d["metadata"].get("labels", {})
        if labels.get("app.kubernetes.io/managed-by") == "kustomize":
            labels["app.kubernetes.io/managed-by"] = "Helm"
        out[key(d)] = d
    for name, repo in (("amphora-controller-manager", "ghcr.io/amphoralabs/amphora-manager"),
                       ("amphora-proxy", "ghcr.io/amphoralabs/amphora-proxy")):
        _, c = container(out.values(), name)
        c["image"] = f"{repo}:{app_version}"
        c["args"] = [SIDECAR_FLAG + f"ghcr.io/amphoralabs/amphora-podtls:{app_version}"
                     if a.startswith(SIDECAR_FLAG) else a for a in c.get("args", [])]
    return out


def main():
    kustomize, helm_default, callers, helm_callers, helm_custom, app_version = sys.argv[1:7]
    problems = []

    for overlay, rendered, chart_name in (
            ("config/samples/podtls", (kustomize, helm_default), "chart"),
            ("config/samples/podtls-callers", (callers, helm_callers), "chart with caller certificates")):
        want = expected_from_kustomize(load(rendered[0]), app_version)
        got = {key(d): d for d in load(rendered[1])}
        for k in sorted(want.keys() - got.keys()):
            problems.append(f"{chart_name} lacks {k}")
        for k in sorted(got.keys() - want.keys()):
            problems.append(f"{chart_name} adds {k}")
        for k in sorted(want.keys() & got.keys()):
            if want[k] != got[k]:
                problems.append(f"{chart_name} renders {k} differently from {overlay}")

    # Artifact Hub scans the images listed in Chart.yaml: they must be the ones the chart installs.
    with open("charts/amphora/Chart.yaml") as f:
        chart = yaml.safe_load(f)
    listed = {i["image"] for i in yaml.safe_load(chart.get("annotations", {}).get("artifacthub.io/images", "[]"))}
    installed = {f"ghcr.io/amphoralabs/{name}:{app_version}"
                 for name in ("amphora-manager", "amphora-proxy", "amphora-podtls")}
    if listed != installed:
        problems.append(f"Chart.yaml artifacthub.io/images lists {sorted(listed)}, the chart installs {sorted(installed)}")

    with open(helm_custom) as f:
        raw = f.read()
    if NAMESPACE in raw:
        problems.append(f"a render in another namespace still names {NAMESPACE}")
    custom = load(helm_custom)
    checks = {
        "amphora-controller-manager": ("registry.example/manager:t1", 3, "--manager-extra=1"),
        "amphora-proxy": ("registry.example/proxy:t2", 4, "-proxy-extra=1"),
    }
    for name, (image, replicas, extra) in checks.items():
        d, c = container(custom, name)
        if c["image"] != image:
            problems.append(f"{name}: image {c['image']}, want {image}")
        if d["spec"]["replicas"] != replicas:
            problems.append(f"{name}: replicas {d['spec']['replicas']}, want {replicas}")
        if c.get("args", [])[-1:] != [extra]:
            problems.append(f"{name}: extra argument {extra} is not last in {c.get('args')}")
        if c["resources"].get("limits", {}).get("memory") != "1Gi":  # helm merges the rest from the defaults
            problems.append(f"{name}: resources {c['resources']} not taken from values")
    _, c = container(custom, "amphora-controller-manager")
    if SIDECAR_FLAG + "registry.example/podtls:t3" not in c["args"]:
        problems.append("manager: the sidecar image value is not passed to --pod-tls-sidecar-image")

    if problems:
        print("\n".join(problems), file=sys.stderr)
        sys.exit(1)


if __name__ == "__main__":
    main()
