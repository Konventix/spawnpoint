# Spawnpoint: guide for contributors and coding agents

Spawnpoint is a Kubernetes operator (Go, kubebuilder) that leases Counter-Strike 2 game servers on
top of Agones. This file is the working guide for humans and AI coding agents alike; `CLAUDE.md`
only points here. The behaviour is specified in [`Spawnpoint_SPEC.md`](Spawnpoint_SPEC.md) (German)
and the OpenAPI documents in `api/openapi/`. Read the relevant part before changing behaviour.

## Layout

```
cmd/                      one binary, roles via --role: controller (default), api, ui, and the pod
                          helpers (rcon-init, sidecar, token-claim, ...)
api/v1alpha1/             CRD types (GameBuild, ServerTemplate, ServerLease, SteamServerAccount)
api/openapi/              REST API contracts (spawnpoint.yaml public, internal.yaml for pods)
internal/controller/      reconcilers
internal/api, internal/ui REST facade and read-only status page
config/                   kustomize bases: CRDs, RBAC, samples
charts/spawnpoint/        hand-written Helm chart (see docs/deployment.md)
hack/                     kind scripts and smoke tests
test/chart, test/e2e      chart tests and e2e tests
docs/                     user and operator documentation (English; the spec is German)
```

Go module: `github.com/konventix/spawnpoint`. API group `spawnpoint.sxcs.de`, version `v1alpha1`;
the group name and the node label `sxcs.de/workload` are historical and stable: do not rename them,
existing clusters depend on them.

## Never hand-edit generated files

| Generated file | Regenerate with |
| --- | --- |
| `api/v1alpha1/zz_generated.*.go` | `make generate` |
| `config/crd/bases/*`, `config/rbac/role.yaml`, `config/rbac/{api,ui}/role.yaml` | `make manifests` |
| `charts/spawnpoint/files/crds`, `charts/spawnpoint/files/rbac` | `make manifests` (ends with `make chart-sync`) |
| `internal/api/gen`, `internal/api/internalgen` | `make generate-api` (from `api/openapi/*.yaml`) |
| `PROJECT` | the kubebuilder CLI |

Keep the `// +kubebuilder:scaffold:*` markers. Never write RBAC rules or CRD schemas into a Helm
template: they come from the markers (`internal/**/rbac.go`, `*_controller.go`). Keep RBAC markers
minimal. `files/dashboards/*.json` and the rest of the chart are hand-written.

## Commands

```sh
make test          # manifests, generate, fmt, vet, envtest unit tests; must pass before every commit
make lint          # golangci-lint (make lint-fix applies fixes)
make chart-test    # helm lint, helm template | kubeconform, values schema, test/chart; needs helm
make kind-up       # local kind cluster with Agones, snapshots, MetalLB and a tainted game node
make kind-smoke kind-build-smoke kind-template-smoke kind-lease-smoke kind-api-smoke kind-token-smoke
make kind-deploy   # install the Helm chart into kind (then kind-ui-smoke); make kind-undeploy removes it
make test-e2e      # e2e against the kind cluster
make kind-down
```

Tool versions are pinned in the `Makefile` and `go.mod`; use `bin/kubebuilder` (`make kubebuilder`)
instead of a global install. The kind targets use `bin/kind.kubeconfig` and never touch your
default kubeconfig. Run e2e tests and smoke tests only against that kind cluster, never against a
real one. Report success only once `make test` and `make lint` pass.

## Conventions

1. Spec first: change CRDs or the API in the spec or the OpenAPI document, then in code; then run
   `make manifests generate` (and `make generate-api` for OpenAPI changes).
2. Reconcile is idempotent: running it twice in a row changes nothing. No state in memory; what must
   survive lives in the CR status, written only through the status subresource (patch, or retry on
   conflict).
3. Wait with `RequeueAfter`, never `sleep`. TTLs are `status.expiresAt`, not timers.
4. Clean up with finalizers; child resources carry owner references.
5. Use Agones and kubebuilder APIs from the pinned versions and their shipped CRD YAMLs (module
   cache), not from memory.
6. Secrets: no credentials in logs, events, labels, annotations or status. The Steam Web API key
   never leaves the controller; game server login tokens never appear in logs, status or events.
   RCON passwords travel from the sidecar to the api's internal endpoint
   (`POST /internal/v1/rcon-password`), which writes an immutable Secret owned by the GameServer;
   the lease controller copies it into `<lease>-credentials`.
7. The ui role never reads Secrets (it has no RBAC for them).
8. Two namespaces: the release namespace holds Spawnpoint itself (Deployments, Services, Ingresses,
   NetworkPolicies, monitoring, leader election Lease, the Secrets it reads); the game namespace
   (chart value `gameNamespace`, the `--namespace` of every role) holds the custom resources and
   everything the controller manages. The chart binds Roles in the game namespace to the
   ServiceAccounts in the release namespace.
9. Pin images by tag or digest, never `:latest`.
10. Logging: JSON to stdout; Kubernetes message style (capital first letter, no trailing period,
    past tense for failures, name the object type, balanced key-value pairs).
11. Every alert in the chart needs a `### <AlertName>` runbook section in `docs/operations.md`
    (`test/chart` checks it), and every `spawnpoint_*` metric used by a rule or dashboard must exist
    in `internal/`.
12. Update the public docs (`README.md`, `docs/`) in the same change when behaviour, requirements or
    chart values change. Every Go file starts with the header in `hack/boilerplate.go.txt`
    (AGPL-3.0-or-later).

## Environment facts that shape the code

- No hostPorts: each GameServer gets its own `LoadBalancer` Service (fixed ports 27015 UDP/TCP and
  27020 UDP for CSTV), created by the controller. The player-facing address is that Service IP, not
  `GameServer.status.address`.
- Game server pods run in the game namespace with the nodeSelector and toleration
  `sxcs.de/workload=gameserver`. Pods that mount a game volume, build jobs included, must tolerate
  that taint.
- Game files come from a `VolumeSnapshot` of a golden PVC, cloned per server through a generic
  ephemeral volume. kind's hostpath volumes are node-local, so the kind StorageClasses only allow the
  game node.
- The Agones allocator service is not required: allocate via `GameServerAllocation` through the
  Kubernetes API.
- The image pull secret, if any, must exist in both namespaces (`imagePullSecrets` for the chart's
  pods, `--image-pull-secrets` for the pods the controller creates).

## CI

- `.github/workflows/ci.yml`: lint, `make test`, `make chart-test` on every push and pull request.
- `.github/workflows/release.yml`: publishes the container image and the Helm chart to GHCR
  (`docs/installation.md`).
- `.gitlab-ci.yml`: the maintainer's own pipeline for the same checks plus an internal image build.
  Its settings are specific to that installation and not needed to contribute.
