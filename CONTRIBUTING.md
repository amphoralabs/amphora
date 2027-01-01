# Contributing to Amphora

Thanks for your interest in contributing. Amphora is in beta: expect changes between releases, with
upgrade notes in each release's notes.

## Getting Started

1. Fork and clone the repo. Issues labelled
   [good first issue](https://github.com/amphoralabs/amphora/labels/good%20first%20issue) are small and
   self-contained; questions go to [Discussions](https://github.com/amphoralabs/amphora/discussions).
2. You need Go (the version in `go.mod`), Docker, `kubectl` and `make`. No GPU: the tests and the kind clusters
   below use a stand-in model server. `make` downloads the other tools (kind, kustomize, golangci-lint,
   envtest) into `bin/`.
3. Run `make lint` and `make test` before opening a PR, and `make test-race` when you change concurrent
   code (CI runs all three). For changes to the install path, webhooks,
   manifests or pod behaviour, also run `make test-e2e` or `make test-deploy` (each creates its own kind
   cluster). `make help` lists every target.

## Pull Requests

- One logical change per PR. Keep unrelated refactors out.
- All PRs require passing CI before review: lint, unit tests (also with the race detector), shellcheck, a
  vulnerability scan, the manifest, chart and audit store checks, and the end-to-end, install, upgrade and gateway tests on kind.
- Say in the PR description which documented behaviour the change implements or changes, and
  update the docs that describe it in the same PR.
- **Security-relevant changes** need the extra safeguards below. These are changes to:
  tenancy/isolation enforcement, the admission webhook, authentication or
  authorization on the request path, RBAC scope, rollback or eval-gate fail-closed behaviour, and
  the audit record.

### Security-relevant changes

Amphora has one maintainer today, and GitHub does not let an author approve their own pull request,
so a second-reviewer requirement cannot be met. Until there are at least two maintainers, a
security-relevant pull request instead must:

1. fill in the **Threat-model check** section of the pull request template (what an attacker or a
   failure could do, and why the change fails closed);
2. include a test that shows the fail-closed behaviour (for example: the request is denied, the pod
   is not promoted, the deployment is evicted);
3. pass every CI job, including the kind e2e and the deploy test;
4. carry the `security-relevant` label, which lists it under **Security-relevant changes** in the
   release notes so users can review it.

An external security review is required before `v1.0.0`. Once a second maintainer is listed in
`CODEOWNERS`, their review becomes required for security-relevant changes, in addition to the steps
above.

## Commit Messages

Use a short imperative summary line, e.g. `controller: add tenancyClass admission validation`.

## Reporting Bugs / Requesting Features

Use GitHub Issues. For anything security-sensitive, follow [SECURITY.md](SECURITY.md) instead —
do not open a public issue.

## Code of Conduct

Be respectful and constructive. Maintainers may close issues/PRs that are abusive or off-topic.

## Cutting a release (maintainers)

1. Make sure `main` is green, then check the pipeline without publishing: **Actions -> Release ->
   Run workflow**. A manual run only builds the images and their SBOMs; it never pushes, signs,
   or touches a release.
2. Push a `vX.Y.Z` tag (a tag with a hyphen, such as `v0.1.0-alpha.1`, is published as a
   pre-release). The workflow pushes `amphora-manager`, `amphora-proxy`, `amphora-podtls` and `amphora-modelverify` to ghcr.io,
   signs each keylessly, **verifies its own signature with the command [docs/install.md](docs/install.md#verifying-a-release) documents**,
   and attaches one CycloneDX SBOM per image to the GitHub release. It also signs and verifies the `amphora-audit` binaries (signed
   checksums, with an SBOM) and the Helm chart, adds build provenance to all of them, and then installs the published release on kind, with kustomize and with Helm.
3. **The first release of a new package, by hand:** GHCR creates every new package *private*, and there
   is no API to change that, so the release's smoke tests cannot pull it. An organization owner must open each new package (Packages -> the package -> Package
   settings -> Change visibility) and make it public. Then confirm an anonymous pull works, with no
   credentials in your Docker config: `docker manifest inspect ghcr.io/amphoralabs/amphora-manager:<tag>`, then re-run the failed
   smoke jobs.

