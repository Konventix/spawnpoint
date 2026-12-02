# Contributing to Spawnpoint

Thanks for your interest. Bug reports, questions, documentation fixes and code are all welcome.

## Where things happen

- **Issues and discussions:** here on GitHub.
- **Code:** the canonical repository is on the maintainer's own GitLab, and this repository mirrors
  its `main` branch and release tags. Open pull requests here as usual. A maintainer reviews them
  here, applies accepted changes upstream with your authorship kept, and the change comes back
  through the mirror. Your pull request is then closed with a link to the commit instead of being
  merged on GitHub.
- **Security problems:** never in a public issue, see [SECURITY.md](SECURITY.md).

## Contributor License Agreement

Spawnpoint is licensed under the AGPL-3.0-or-later, and its copyright is held by a single author so
that dual licensing remains possible (the same model as Konventix). We therefore need a signed
Contributor License Agreement (CLA) before we can accept a code contribution. You keep the
copyright to your contribution; the CLA grants the project the rights it needs to distribute it
under the AGPL and under other licenses.

We send you the CLA when you open your first pull request. Small fixes such as typos do not need a
CLA. If you plan something larger, open an issue first so we can agree on the approach before you
invest the time.

## Development setup

Requirements: Go (the toolchain pinned in `go.mod` is downloaded automatically), Docker, `helm` and
`kubectl`. Everything else (controller-gen, envtest, golangci-lint, kind, kubebuilder, kubeconform,
oapi-codegen) is installed into `bin/` at pinned versions on first use. No target touches
`~/.kube`; cluster targets use `bin/kind.kubeconfig`.

```sh
make test          # manifests, generate, fmt, vet, unit + envtest tests (must pass before every commit)
make lint          # golangci-lint, including the logcheck plugin
make chart-test    # helm lint, render + kubeconform, values schema, test/chart
make kind-up       # local cluster: Agones, csi-hostpath + snapshots, MetalLB, a tainted game node
make kind-deploy   # the chart end to end in kind (build -> template -> lease through the Service)
make kind-down
```

`make help` lists the more specific smoke tests (`kind-build-smoke`, `kind-template-smoke`,
`kind-lease-smoke`, `kind-api-smoke`, `kind-token-smoke`, `kind-ui-smoke`). Run the ones that cover
the code you changed.

## How the code is built

Read the relevant section of the design spec, [`Spawnpoint_SPEC.md`](Spawnpoint_SPEC.md), before
changing behaviour. It is written in German; [docs/architecture.md](docs/architecture.md) is the
English overview. Proposals and discussions in English are fine.

The rules every change follows (spec §16):

1. **Spec first.** A change to a CRD or the REST API starts in the spec or in
   `api/openapi/*.yaml`, then the code follows.
2. **Never hand-edit generated files.** After changing API types or the OpenAPI spec run
   `make manifests generate`. Generated: `api/v1alpha1/zz_generated.deepcopy.go`, `config/crd`,
   `config/rbac`, `internal/api/gen`, `internal/api/internalgen`, and the copies in
   `charts/spawnpoint/files/{crds,rbac}`. CI fails on any diff after regeneration.
3. **Reconcile is idempotent.** Running it twice in a row changes nothing.
4. **No state in memory.** Everything that must survive a restart lives in the CR status.
5. **Status only through the status subresource;** handle conflicts with patch or retry.
6. **Wait with `RequeueAfter`, never `sleep`.** TTLs live in `status.expiresAt`, not in timers.
7. **Clean up with finalizers;** child resources carry owner references.
8. **Minimal RBAC markers.** The chart's Roles are generated from them; never write RBAC rules or
   CRD schemas into a template.
9. **Use the pinned Agones and Kubernetes APIs** (from the Go module cache), not memory.
10. **No credentials in logs, events, status fields, annotations or labels.** That includes RCON
    passwords, GSLTs, the Steam key and the webhook secret.
11. **Develop against kind,** never against a production cluster.
12. **The Steam Web API key never leaves the controller.**

More conventions (kubebuilder layout, scaffold markers, the two-namespace RBAC split, observability
rules such as "every alert needs a runbook section") are in [CLAUDE.md](CLAUDE.md) and
[AGENTS.md](AGENTS.md). Much of Spawnpoint was written with AI coding agents, and those files are
their instructions. They apply to humans just as well. If you use an AI tool yourself, you are still
responsible for every line you submit.

## Pull requests

- One topic per pull request; keep refactorings separate from behaviour changes.
- Commit messages follow [Conventional Commits](https://www.conventionalcommits.org/) with a scope,
  as in the history: `feat(controller): ...`, `fix(api): ...`, `docs: ...`, `test(chart): ...`.
  The body explains why.
- New Go files start with the license header from `hack/boilerplate.go.txt`.
- Add or update tests: envtest for reconcilers, table tests for state machines, fakes for Steam and
  Agones. For REST changes, update the OpenAPI spec and the contract tests.
- `make test`, `make lint` and `make chart-test` must pass. CI runs them on every pull request.
- Update the docs your change affects (`docs/`, chart values comments, the spec).

## Reporting bugs

Use the bug report template. The most useful information:

- Spawnpoint version (image tag), Agones, Kubernetes, CSI driver and LoadBalancer versions;
- the affected objects: `kubectl -n <game namespace> get stpl,gb,sl,ssa -o wide` and
  `kubectl describe` of the one that misbehaves (conditions and events);
- controller and api logs around the time (they are JSON, and they never contain secrets, so they
  are safe to share; please check anyway before posting).
