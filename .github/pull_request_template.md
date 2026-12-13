## What does this PR do?

<!-- Concise description of the change. -->

## Related Technical Specification section(s)

<!-- e.g. "Implements §3.2.1 Eval Gate" or "Deviates from §4 because..." -->

## Type of change

- [ ] Bug fix
- [ ] New feature
- [ ] Breaking change (CRD field removal/rename, RBAC scope change, etc.)
- [ ] Docs/process only

<!-- Release notes are grouped by label: add one of enhancement, bug, documentation, testing, ci,
dependencies (plus security-relevant where it applies), or release for release preparation. -->

## Checklist

- [ ] `make lint` and `make test` pass locally
- [ ] If this is a security-relevant change (see CONTRIBUTING.md), it has the
      `security-relevant` label, a test showing it fails closed, and the section below filled in
- [ ] No secrets/credentials committed

## Threat-model check (security-relevant changes only)

<!-- Delete this section if the change is not security-relevant. -->

- **What could go wrong:** <!-- e.g. a tenant reaches another tenant's model; an untested model is promoted -->
- **Why it fails closed:** <!-- what happens on error, timeout, or missing data -->
- **Test that proves it:** <!-- test name -->
