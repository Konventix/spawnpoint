# Spawnpoint

Spawnpoint leases CS2 game servers to Konventix like a cloud provider, on top of Agones in the
SXLAN RKE2 cluster. The source of truth is `Spawnpoint_SPEC.md` (German). Read the relevant section
before changing anything. Kubebuilder conventions (layout, generated files, scaffold markers) are in
`AGENTS.md` and apply here too.

- Go module: `github.com/konventix/spawnpoint` (canonical repository on the operator's GitLab, public mirror at https://github.com/Konventix/spawnpoint)
- API group: `spawnpoint.sxcs.de`, version `v1alpha1`
- Pinned: Go toolchain in `go.mod`, tool versions in `Makefile`, Agones 1.61.0, Kubernetes 1.35
  (envtest and kind node image). Use `bin/kubebuilder` (`make kubebuilder`), not a global install.
- Prototype manifests the design is based on: `../prototype/` (outside this repo).
- Public docs (English, for people running Spawnpoint elsewhere): `README.md`, `docs/architecture.md`,
  `docs/requirements.md`, `docs/installation.md`, `docs/examples/`. Update them in the same change when
  behaviour, requirements or chart values change. License AGPL-3.0-or-later; every Go file starts with
  the header in `hack/boilerplate.go.txt`.
- One binary, roles via `--role` (spec §3): `controller` (default), `api` (REST facade, spec §7), `ui`
  (read-only status page, spec §13.1, `docs/ui.md`), plus pod helpers (`rcon-init`, `sidecar`,
  `token-claim`, ...). Also generated, never hand-edited: `internal/api/gen` and
  `internal/api/internalgen` (`make generate-api`), `config/rbac/api/role.yaml` and
  `config/rbac/ui/role.yaml` (RBAC of the api and ui roles from the markers in `internal/api/rbac.go`
  and `internal/ui/rbac.go`, `make manifests`). The ui never reads Secrets (no RBAC for them).
- Helm chart `charts/spawnpoint/` (hand-written, `docs/deployment.md`). `charts/spawnpoint/files/crds`
  and `files/rbac` are generated: `make manifests` ends with `make chart-sync`, which copies the CRDs
  and the generated RBAC rules (controller, api, ui) into them. `files/dashboards/*.json` (Grafana) is hand-written.
- Observability (spec §13): `monitoring.*` in the chart (`templates/monitoring/`: VMServiceScrapes,
  VMRule with `team: spawnpoint`, GrafanaDashboards), metrics, alerts with runbooks and LogsQL in
  `docs/operations.md`. A new alert needs a `### <AlertName>` section there (test/chart checks it);
  every `spawnpoint_*` metric a rule or dashboard uses must exist in `internal/`. All roles and the
  containers the controller creates log JSON to stdout; never log credentials.
- RCON passwords (spec §7, §9, §12): the sidecar posts its server's password to the api's internal
  endpoint `POST /internal/v1/rcon-password`, which writes the immutable Secret `<gameserver>-rcon`
  (owned by the GameServer); the lease controller copies it into `<lease>-credentials`. Never put a
  password into an annotation, label, status field, event or log line.
- Two namespaces (spec §3, §5, §19 "Namespaces und Rancher-Projekte", `docs/deployment.md`): the
  release namespace (`spawnpoint`/`spawnpoint-dev`, `.Release.Namespace`) holds Spawnpoint itself
  (Deployments, Services, Ingresses, NetworkPolicies, monitoring, leader election Lease, the Secrets it
  reads); the game namespace (`cs2`/`cs2-dev`, chart value `gameNamespace`) holds the CRs and
  everything the controller manages. Every role's `--namespace` is the game namespace; the release
  namespace comes from `--release-namespace` (default `$POD_NAMESPACE`, falls back to `--namespace`
  for local runs). The chart grants the controller's generated ClusterRole rules (and the api/ui
  Roles) as Roles in the game namespace bound to the ServiceAccounts in the release namespace; a
  generated Role of marker namespace `spawnpoint` goes into the release namespace (ui: Lease and api
  Deployment). Never write RBAC rules or CRD schemas into a template.

## Commands

```sh
make test          # manifests, generate, fmt, vet, envtest unit tests. Must pass before every commit.
make chart-sync    # copy generated CRDs and RBAC rules into charts/spawnpoint/files (part of make manifests)
make chart-test    # helm lint, helm template | kubeconform, values schema, test/chart (rendered Roles equal
                   # the generated RBAC rules, CRDs equal config/crd/bases, monitoring objects: selectors,
                   # every VMRule and dashboard query parses with MetricsQL); needs helm
make generate-api  # internal/api/gen + internalgen from api/openapi/{spawnpoint,internal}.yaml (part of make generate)
make lint          # golangci-lint (lint-fix to auto-fix)
make kind-up       # local kind cluster: Agones 1.61, snapshot controller, csi-hostpath,
                   # StorageClasses ceph-rbd/ceph-rbd-retain, VolumeSnapshotClass csi-rbd-snap,
                   # tainted gameserver node, namespaces cs2 (game) and spawnpoint (release),
                   # MetalLB 0.16.1 with pool gameserver
make kind-smoke    # golden PVC -> snapshot -> clone in an Agones GameServer
make kind-build-smoke  # GameBuild controller (local binary, fake steamcmd, local Spawnpoint image as
                       # verifier and fake CS2 loaded into kind) -> Pending ... Verified
make kind-template-smoke  # ServerTemplate controller: Verified build -> Fleet -> GameServer Ready via
                          # sidecar (fake CS2) with MetalLB IP -> second build rolls the Fleet.
                          # Like the lease, api and token smokes it runs the api role IN kind
                          # (hack/kind-internal-api.sh): sidecars store their RCON password at its
                          # internal endpoint (Secret <gameserver>-rcon, never an annotation)
make kind-lease-smoke  # ServerLease controller: lease via GameServerAllocation -> Ready with
                       # MetalLB endpoint and credentials Secret (RCON login) -> renew, release, expiry,
                       # retention of finished leases
make kind-api-smoke    # controller + api role locally against kind, dev-only fake OIDC issuer and
                       # webhook receiver (hack/apismoke): REST lease -> lease.ready webhook ->
                       # credentials -> renew -> release -> lease.released, SSE, build.verified retry
make kind-token-smoke  # token pool (M8): controller locally with a dev-only fake Steam API
                       # (hack/tokensmoke), api role in kind (its generated Role/ClusterRole): pool grows,
                       # token-claim init container claims via TokenReview, GameServer Ready with its own
                       # GSLT (hash checked in fake CS2), bufferSize 0 releases the account
make kind-deploy   # the Helm chart into namespace spawnpoint with gameNamespace cs2 (local image,
                   # values-dev.yaml + hack/kind-deploy-values.yaml, fake issuer and webhook receiver
                   # as pods): Deployments ready, leader Lease in spawnpoint, RoleBindings in cs2,
                   # probes, metrics, NetworkPolicies (internal port only from cs2),
                   # build -> template -> lease through the Service.
                   # The release stays installed; run make kind-undeploy before the other kind-*-smoke
make kind-ui-smoke # status UI of the installed release (kind-deploy runs it too): pages, summary, headers,
                   # read-only, no Secret values on any page, NetworkPolicy (only ingress-nginx pods)
make kind-undeploy # remove the release, the helpers and the CRDs from kind
make kind-down
make test-e2e      # e2e against the kind cluster
```

The Makefile exports `KUBECONFIG=bin/kind.kubeconfig` for every cluster target. To use kubectl by
hand against kind: `kubectl --kubeconfig bin/kind.kubeconfig ...`.

## Hard rules (spec §16)

1. Spec first: change CRDs or the API in `Spawnpoint_SPEC.md` or the OpenAPI spec, then in code.
2. After changing API types run `make manifests generate`. Never hand-edit generated files.
3. Reconcile is idempotent. Running it twice in a row changes nothing.
4. No state in memory. Everything that must survive lives in the CR status.
5. Status only via the status subresource; handle conflicts with patch or retry.
6. Wait with `RequeueAfter`, never `sleep`. TTL via `status.expiresAt`, never timers.
7. Clean up with finalizers; child resources carry OwnerReferences.
8. Keep RBAC markers minimal.
9. Use the Agones and kubebuilder APIs from the pinned versions and their shipped CRD YAMLs (Go module
   cache), not from memory.
10. No credentials in logs, events or status fields.
11. Only work against kind (or a dev namespace once one exists). Never use `~/.kube` configs or the
    production RKE2 cluster, not even read-only, unless the user explicitly asks.
12. The Steam Web API key never leaves the controller. GSLTs never appear in logs, status or events.

Only report success once `make test` and `make lint` pass.

## Cluster facts that shape the code (spec §6.2, §8, §10)

- No hostPorts. Each GameServer gets its own `LoadBalancer` Service from MetalLB pool `gameserver`
  (fixed ports 27015 UDP/TCP, 27020 UDP for CSTV), created by the controller. The player-facing
  address is that Service IP, not `GameServer.status.address` (that is the node IP).
- Game server pods: game namespace `cs2` (dev `cs2-dev`), nodeSelector + toleration
  `sxcs.de/workload=gameserver`. Spawnpoint itself runs in `spawnpoint` (dev `spawnpoint-dev`).
- The image pull secret must exist in both namespaces: the chart's pods use `imagePullSecrets`, the
  pods the controller creates in the game namespace get the same names via `--image-pull-secrets`.
- Game files: generic ephemeral volume cloned from a `VolumeSnapshot` (class `csi-rbd-snap`) of the
  golden PVC (`ceph-rbd-retain`); clones use `ceph-rbd`.
- Agones allocator service is not installed; allocate via `GameServerAllocation` through the
  Kubernetes API.
- Pin all images by tag or digest, never `:latest`.
- kind differs from Ceph: hostpath volumes are node-local, so the kind StorageClasses only allow the
  gameserver node. Every pod that mounts a game volume (build job included) must tolerate the
  gameserver taint.

## CI and deployment

- `.gitlab-ci.yml`: lint, `lint:chart` (`make chart-test`), test, `build:image` (pushes
  `registry.sxcs.de/spawnpoint/spawnpoint:sha-<short>` from main only), manual `e2e` on the VM runner
  (`vm-gitlab-runner-3-alpha`; the `ct-*` runners are LXC and cannot nest kind). Images in CI are
  pinned to exact versions. A tag `vX.Y.Z` / `vX.Y.Z-rc.N` runs only `release:image` (retags the
  `sha-` image main published as `X.Y.Z`) and `release:chart` (chart `X.Y.Z` with the image digest
  pinned, pushed to `oci://registry.sxcs.de/spawnpoint/spawnpoint/charts/spawnpoint`).
- Deployment to the cluster goes through GitOps, never `kubectl apply`/`make deploy` against RKE2:
  the `kubernetes/fleet-workloads` repo (local: `~/git/sxcs.de/kubernetes/fleet-workloads`) holds
  Fleet bundles/HelmOps, see `apps/konventix-app/` for the pattern (OCI Helm chart on
  registry.sxcs.de, polled by a HelmOp). What Spawnpoint's HelmOps need: `docs/deployment.md`.
