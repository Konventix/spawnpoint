<!--
Thanks for contributing! The canonical repository is on GitLab; accepted pull requests are applied
there and come back through the mirror (see CONTRIBUTING.md). Larger changes need a signed CLA.
-->

## What and why

## How it was tested

- [ ] `make test`
- [ ] `make lint`
- [ ] `make chart-test` (chart or RBAC changes)
- [ ] kind smoke tests for the affected controller or API (`make help` lists them)

## Checklist

- [ ] CRD or REST API changes are in the spec / `api/openapi/*.yaml` first, and `make manifests generate` was run
- [ ] No credentials (RCON, GSLT, Steam key, webhook secret) in logs, events, status, annotations or labels
- [ ] Docs updated (`docs/`, chart values comments)
