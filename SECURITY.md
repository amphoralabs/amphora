# Security Policy

Amphora is a Kubernetes control plane with cluster-admin-adjacent RBAC scope, multi-tenant
GPU packing, and compliance-audit responsibilities. Security reports are treated as high priority.

## Supported Versions

Until the first `v1beta1` release, only the latest `main` / most recent tagged `v0.x` release
receives security fixes. Once `v1beta1` ships, the last two minor versions (n-2) will be supported.

## Reporting a Vulnerability

**Do not open a public GitHub issue for security vulnerabilities.**

Report privately via GitHub's
[private vulnerability reporting](https://github.com/amphoralabs/amphora/security/advisories/new)
on this repository. This opens a draft security advisory that only you and the maintainers can see.
If you cannot use it, open a public issue that asks for a private contact and contains no details
of the problem.

Please include:
- Affected component (proxy, controller, packing scheduler, admission webhook, TLS sidecar,
  model verifier, audit record or `amphora-audit`) and the release or commit
- Reproduction steps or PoC
- Impact assessment, especially for anything touching tenancy isolation (see the tenancy classes in
  [docs/security-controls.md](docs/security-controls.md)) or audit-record integrity
- Whether you know of it being exploited

## How a report is handled

1. **Acknowledge:** within 3 business days, in the advisory.
2. **Triage:** within 7 business days we confirm (or rule out) the issue, list the affected releases
   and give it a severity, scored with CVSS v3.1. These count as at least **High**: crossing a tenant
   boundary, getting a workload past a check that should refuse it (unsigned image or model file,
   blocked egress, wrong tenant, wrong location, failed eval gate), and changing or removing audit
   entries without verification noticing.
3. **Fix:** worked on in the private advisory (with a private fork where needed), with a regression
   test. Targets from triage: **Critical** 7 days, **High** 30 days, **Medium** and **Low** the next
   release or 90 days, whichever is sooner. If a target will be missed we tell the reporter why and
   give a new date.
4. **Release and disclose:** the fix ships in a new tagged release. At the same time we publish the
   GitHub security advisory with a CVE (requested through GitHub), the affected and fixed versions,
   the upgrade steps and any workaround, and link it from the release notes.

**Exploited vulnerabilities come first.** If we learn that a vulnerability is being exploited, it
goes ahead of all other work, and we publish an advisory with a workaround as soon as we have one,
without waiting for the full fix.

**Vulnerabilities in dependencies.** CI runs `govulncheck` on every change. When a vulnerable
dependency is reachable from Amphora's code, we treat it as a vulnerability in Amphora and handle it
the same way. Each release attaches a CycloneDX SBOM for every image and for `amphora-audit`, so you
can check what a release contains.

## Scope

In scope: the Amphora proxy, controller, packing scheduler, admission webhooks, TLS sidecar, model
verifier, the audit record and `amphora-audit`, the shipped manifests under `config/`, and the
published container images and release binaries. Out of scope: vulnerabilities in upstream
dependencies (vLLM, Kubernetes itself, NVIDIA drivers) that Amphora's use does not expose; please
report those upstream, though we welcome a heads-up if Amphora's usage of them is affected.

## Disclosure

We follow coordinated disclosure. We ask reporters to keep the issue private until the advisory is
published, and we aim to publish within 90 days of the report; a different date can be agreed in
the advisory. We credit reporters (unless anonymity is requested) in the advisory and the release
notes.
