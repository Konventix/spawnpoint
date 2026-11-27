# Deploying Spawnpoint

> **Reference deployment.** This document covers the chart internals (namespaces, RBAC,
> NetworkPolicies, CRD ownership, values) and how the SXLAN cluster deploys Spawnpoint: RKE2,
> Rancher Fleet HelmOps, OpenBao with External Secrets, a private GitLab registry. Host names,
> addresses and repositories such as `registry.sxcs.de`, `kubernetes/fleet-workloads` or
> `10.97.142.200` belong to that setup. To install Spawnpoint on your own cluster, start with
> [installation.md](installation.md).

How Spawnpoint gets from a commit to the cluster: the Helm chart in `charts/spawnpoint/`, the release
pipeline that publishes it, and the Fleet HelmOp in `kubernetes/fleet-workloads` that installs it into
`spawnpoint-dev` and `spawnpoint`. Decisions behind it (German): [spec §19](../Spawnpoint_SPEC.md#19-offene-punkte)
("Namespaces und Rancher-Projekte", "Deployment der Rollen"), [§3](../Spawnpoint_SPEC.md#3-architektur),
[§12](../Spawnpoint_SPEC.md#12-sicherheit).

Nothing here is ever applied by hand to RKE2 (CLAUDE.md). The chart is tested on kind
(`make kind-deploy`); the cluster gets it only through a HelmOp.

## 1. The chart

One image, one release per environment, two namespaces per release:

| | Production | Dev | Rancher project | What lives there |
| --- | --- | --- | --- | --- |
| Release namespace (`helm --namespace`) | `spawnpoint` | `spawnpoint-dev` | Spawnpoint (`p-spawnpoint`) | Spawnpoint itself: Deployments controller, api, ui; their ServiceAccounts, Services, Ingresses, NetworkPolicies, PDB; the controller's leader election Lease; VMServiceScrapes, VMRule, GrafanaDashboards; the version watcher CronJob; the Secrets Spawnpoint consumes (`spawnpoint-steam`, `spawnpoint-webhook`, the image pull secret). |
| Game namespace (`gameNamespace`) | `cs2` | `cs2-dev` | Gameservers (`p-gameservers`) | Everything Spawnpoint manages: the CRs (ServerTemplates, ServerLeases, GameBuilds, SteamServerAccounts), Agones Fleets, GameServers, FleetAutoscalers, the per-GameServer LoadBalancer Services, golden PVC, VolumeSnapshots, build Jobs, verification pods and their Secrets, lease credentials and GSLT token Secrets, ConfigMap `spawnpoint-cs2-entry`. |

Why: whoever may see the game servers (Gameservers project) does not see Spawnpoint's secrets (Steam
Web API key, webhook HMAC), and Spawnpoint's own workloads are not mixed with what Agones manages.
Owner references stay inside the game namespace (template → Fleet, lease → credentials Secret), so the
CRs must live next to the objects they own (spec §5). Konventix only talks REST (Ingress host
unchanged); nothing changes for it.

Every role's `--namespace` is the game namespace. What must be in the release namespace comes from the
pod's own namespace (Downward API `POD_NAMESPACE`, the default of `--release-namespace`): the
controller's leader election Lease and, for the ui, the controller's Lease and the api Deployment.
`--internal-api-url` (what token-claim and the sidecar in the game server pods call) is
`http://spawnpoint-api.<release namespace>.svc.cluster.local:8082`.

| Object | What |
| --- | --- |
| Deployment `spawnpoint-controller` | `--role=controller --namespace=<gameNamespace>`, 1 replica, leader election (Lease `f059856e.sxcs.de` in the release namespace), probes on `:8081` (`/healthz`, `/readyz`), metrics on `:8080` (plain HTTP, Service `spawnpoint-controller-metrics`). Caches only the game namespace. `SPAWNPOINT_IMAGE` is the chart's own image reference, so the build verifier, `rcon-init` and sidecar containers it creates run the same digest. Webhook HMAC secret mounted as a file (`--webhook-secret-file`). `STEAM_API_KEY` from Secret `spawnpoint-steam` (both in the release namespace). |
| Deployment `spawnpoint-api` | `--role=api --namespace=<gameNamespace>`, `api.replicas` (default 2, spread over nodes), one listener `:8080` for `/v1`, `/healthz`, `/readyz`, `/metrics`, internal claim port `:8082`; PodDisruptionBudget (`minAvailable: 1`) when replicas > 1. |
| Service `spawnpoint-api` | port 80 → `http`: `http://spawnpoint-api.<release namespace>.svc.cluster.local` inside the cluster; port 8082 → `internal` (token claim, RCON password). |
| Ingress `spawnpoint-api` (optional) | `api.ingress.enabled`: internal face (class `nginx`, 10.97.142.200, `whitelist-source-range: 10.0.0.0/8`, cert-manager `letsencrypt-prod`), host `spawnpoint-api.cloud.sxcs.de` / `spawnpoint-api-dev.cloud.sxcs.de`, for Konventix, which cannot reach the Service. Routes **only** the path prefix `/v1` to the Service port `http`: `/metrics`, `/healthz`, `/readyz` (same port, unauthenticated) and the internal claim port never go through it (test/chart checks both). Auth unchanged (Authentik JWT). |
| Deployment, Service, Ingress `spawnpoint-ui` (optional) | `ui.enabled`: the read-only status page ([ui.md](ui.md)), 1 replica, `--namespace=<gameNamespace>`, Roles `spawnpoint-ui` (game namespace) and `spawnpoint-ui-release` (release namespace: Lease and api Deployment only), no Secrets, Ingress on the internal face, host `spawnpoint.cloud.sxcs.de` / `spawnpoint-dev.cloud.sxcs.de`. |
| CronJob `spawnpoint-version-watcher` | spec §6.4, the chart form of `config/version-watcher/` (`versionWatcher.enabled`). Runs in the release namespace, creates GameBuilds in the game namespace (its Role is bound there). |
| ServiceAccounts, Roles, RoleBindings | below. |
| NetworkPolicies | below. |
| CRDs | GameBuild, ServerTemplate, ServerLease, SteamServerAccount when `crds.install` (below). Never the Agones or snapshot CRDs; those come with their own bundles. |
| PVC (optional) | the golden PVC in the game namespace when `controller.goldenPVC.create` (kept on uninstall). |

All pods: distroless nonroot (uid/gid 65532, `fsGroup` 65532 for the secret file), read-only root
filesystem, no privilege escalation, all capabilities dropped, seccomp `RuntimeDefault`, memory
requests and limits. `values.schema.json` rejects unknown keys, so a typo in the HelmOp values fails
the render instead of silently keeping a default.

### Why hand-written, not the kubebuilder `helm/v2-alpha` plugin

The plugin generates the chart from `config/default` (kustomize): one manager Deployment, a
ClusterRole and ClusterRoleBinding, cert-manager and metrics-auth wiring, and it regenerates (and
overwrites) the templates on every run. Spawnpoint needs several Deployments from one image with
different flags, a Service with a contractual name, a CronJob, namespace-scoped RBAC across two
namespaces and plain metrics behind NetworkPolicies. That would be a patch layer on top of generated
templates; the hand-written chart is smaller. What must not drift is generated anyway and copied in:

- `make manifests` ends with `make chart-sync`, which copies `config/crd/bases/*.yaml` to
  `charts/spawnpoint/files/crds/` and the generated RBAC (`config/rbac/role.yaml`,
  `config/rbac/api/role.yaml`, `config/rbac/ui/role.yaml`) to `charts/spawnpoint/files/rbac/`. The
  templates read those files; no rule or schema is written in a template (exceptions: the leader
  election Role and the version watcher's `gamebuilds` get/create).
- CI (`test`, `lint:chart`) fails on any diff under `charts/` after regeneration.
- `test/chart` (`make chart-test`) renders the chart and checks that the Roles grant exactly the
  generated rules in the right namespace, that no Role in the release namespace grants a managed
  resource and no Role in the game namespace grants Leases or Deployments, that every ServiceAccount
  is in the release namespace, the CRDs equal `config/crd/bases`, and every Deployment has the chart's
  image, probes, resources and a restricted security context.

### RBAC per namespace

All ServiceAccounts (`spawnpoint-controller`, `spawnpoint-api`, `spawnpoint-ui`,
`spawnpoint-version-watcher`) live in the release namespace. The Roles follow the objects:

| Namespace | Role (RoleBinding of the same name) | Rules | Bound to |
| --- | --- | --- | --- |
| game | `spawnpoint-controller` | the controller's generated ClusterRole `manager-role` (`config/rbac/role.yaml`), granted as a Role | SA `spawnpoint-controller` (release ns) |
| game | `spawnpoint-api` | generated Role `spawnpoint-api` (`internal/api/rbac.go`, marker namespace `cs2`) | SA `spawnpoint-api` |
| game | `spawnpoint-ui` | generated Role `spawnpoint-ui`, marker namespace `cs2` (CRs, GameServers, Fleets, Services, events; get/list/watch) | SA `spawnpoint-ui` |
| game | `spawnpoint-version-watcher` | `gamebuilds` get, create | SA `spawnpoint-version-watcher` |
| release | `spawnpoint-leader-election` | `leases` (coordination.k8s.io) all verbs, core `events` create/patch | SA `spawnpoint-controller` |
| release | `spawnpoint-ui-release` | generated Role `spawnpoint-ui`, marker namespace `spawnpoint` (`leases`, `deployments`; get/list/watch) | SA `spawnpoint-ui` |
| cluster | `spawnpoint-api-<release namespace>` (ClusterRole + Binding) | `tokenreviews` create, the api's only cluster-wide right | SA `spawnpoint-api` |

The marker namespaces are placeholders: controller-gen writes one Role per marker namespace, and the
chart (`spawnpoint.splitRules` in `templates/_helpers.tpl`) puts a Role of marker namespace
`spawnpoint` into the release namespace and every other generated rule into `gameNamespace`. Rules on
cluster-scoped resources cannot be granted by a Role: the chart moves them (list
`spawnpoint.clusterScopedResources`) into ClusterRole `spawnpoint-<role>-<release namespace>`, rendered
only when a marker needs one (today: the api's TokenReview).

### RBAC for people (Rancher)

The Roles above are for Spawnpoint's ServiceAccounts. For people, the chart renders two ClusterRoles
that the default `view`, `edit` and `admin` ClusterRoles aggregate (`rbac.aggregateToDefaultRoles`,
default `true`), so Rancher's project roles (read-only, project member, project owner, which bind
those defaults in the project's namespaces) cover the Spawnpoint resources in the game namespace
(Rancher project "Gameservers"):

| ClusterRole | Labels | Rules |
| --- | --- | --- |
| `spawnpoint-aggregate-view` | `rbac.authorization.k8s.io/aggregate-to-view: "true"` | `get`, `list`, `watch` on `servertemplates`, `serverleases`, `gamebuilds`, `steamserveraccounts` |
| `spawnpoint-aggregate-edit` | `aggregate-to-edit`, `aggregate-to-admin` | the same plus `create`, `update`, `patch`, `delete`; no status subresources |

Like the other rules they come from markers (`internal/rbac/view`, `internal/rbac/edit`, generated
into `config/rbac/aggregate/`, copied by `make chart-sync`). Neither grants Secrets: the view role
covers only the CRDs, and the token and credentials Secrets stay as visible as the cluster's default
`view` role makes them (it has no Secrets). An editor can create, change and delete templates, leases,
builds and Steam accounts (deleting a SteamServerAccount deletes its Steam account), like any other
object in a namespace they may edit. ClusterRoles are cluster-wide like the CRDs, so they are rendered
only together with `crds.install` by the one release that owns the CRDs; `rbac.aggregateToDefaultRoles:
false` leaves them out there too.

The kubebuilder metrics authentication (TokenReview/SubjectAccessReview) would need cluster-wide
RBAC, so the controller serves metrics as plain HTTP like the api; the NetworkPolicy decides who
reaches them.

### NetworkPolicies

All in the release namespace, selecting Spawnpoint's own pods; ingress only, egress open on purpose
(the controller needs the Kubernetes API, Steam and the Konventix webhook, the api needs Authentik;
none has an address a policy could name). Kubelet probes are host traffic and not affected.

| Policy | Port | From |
| --- | --- | --- |
| `spawnpoint-api` | `http` (REST API and `/metrics`) | namespaces `apiFromNamespaces` (`konventix`) and `metricsFromNamespaces` (`victoria-metrics`); with `api.ingress.enabled` the internal ingress controller (`internalIngressFrom`) |
| `spawnpoint-api` | `internal` (token claim, RCON password) | namespace `gameNamespace` (`kubernetes.io/metadata.name`); the endpoints themselves check the pod's token by TokenReview |
| `spawnpoint-controller` | `metrics` | `metricsFromNamespaces` |
| `spawnpoint-ui` | `http` | `internalIngressFrom` only |

The game namespace gets no policy from the chart (spec §12).

### CRDs: templates, one owner

The CRDs are rendered from templates (not `crds/`), because Helm, and with it Fleet's HelmOp, applies
`crds/` only on the first install and never on upgrade; v1alpha1 schemas will still change. They carry
`helm.sh/resource-policy: keep`, so an uninstall never deletes the leases and builds.

CRDs are cluster-wide, and a Helm release can only own objects no other release owns. **Exactly one
release installs them** (`crds.install: true`); every other release in the cluster sets `false`.
The dev release (`spawnpoint-dev`) is installed first and owns them. To move ownership to production
later: set `false` in the dev HelmOp (the CRDs stay because of `keep`), then `true` with
`takeOwnership: true` in the production HelmOp. Schema changes therefore reach the cluster with the
owning release; keep CRD changes backwards compatible while the other release runs an older version.

### Values

`values.yaml` holds the defaults for production; `values-dev.yaml` is the example for
`spawnpoint-dev` / `cs2-dev` (1 api replica, debug log, smaller fleets, version watcher off).
Required: `gameNamespace`, `api.oidc.issuerURL` and `api.oidc.audience` (the render fails without
them).

| Key | Default | Note |
| --- | --- | --- |
| `gameNamespace` | `""` (required) | The game namespace: `cs2`, `cs2-dev`. Must exist (Agones manages game servers there); the chart does not create it. Every role's `--namespace`; Roles, golden PVC and the internal-port NetworkPolicy peer go there. |
| `image.repository` / `tag` / `digest` | `registry.sxcs.de/spawnpoint/spawnpoint`, appVersion, pinned by the release | When pinning `image.tag` by hand, set `image.digest: ""` too. |
| `imagePullSecrets` | `[]` | The chart's own pods (release namespace), and via `--image-pull-secrets` the pods the controller creates with the Spawnpoint image (verification pod, game server pods) in the game namespace. **The Secret must exist under the same name in both namespaces.** |
| `images.cs2`, `images.steamcmd` | `joedwards32/cs2@sha256:f7f5…` | `--cs2-image`, `--steamcmd-image`, version watcher. Must match the embedded `entry.sh`. |
| `crds.install` | `true` | One owner per cluster, above. |
| `rbac.aggregateToDefaultRoles` | `true` | ClusterRoles `spawnpoint-aggregate-view`/`-edit` for the default view/edit/admin roles (Rancher), only rendered with `crds.install`; above. |
| `controller.goldenPVC.{name,create,storageClass,size}` | `cs2-golden`, `false`, `ceph-rbd-retain`, `200Gi` | Created in the game namespace. |
| `controller.volumeSnapshotClass`, `verifyStorageClass`, `fleetStorageClass` | `csi-rbd-snap`, `ceph-rbd`, `ceph-rbd` | |
| `controller.metallbAddressPool`, `fleetMaxReplicas`, `leaseRetention` | `gameserver`, 40, 72h | |
| `controller.buildRetention.{keep,grace}` | 3, 24h | `--build-retention-keep`, `--build-retention-grace`: old GameBuilds and their snapshots are deleted (spec §8, `docs/operations.md` "Build retention"); `keep: 0` turns it off. |
| `controller.build.{nodeSelector,tolerations,resources}` | `{}`, `[]`, requests 500m/1Gi, memory limit 2Gi, no CPU limit | The build Job stays off the tainted game server node (incident 2026-10-05: node reboot during a build there); the golden PVC is Ceph RBD, attachable from any node. `--build-*` flags. kind must pass the game server toleration (its hostpath volumes live only there). |
| `controller.verify.{nodeSelector,tolerations}` | `sxcs.de/workload: gameserver`, `[sxcs.de/workload=gameserver:NoSchedule]` | The verification test pod runs on the game server node (CS2 needs AVX). `--verify-node-selector`, `--verify-tolerations`. |
| `controller.webhook.{url,existingSecret,secretKey,giveUp}` | `""`, `spawnpoint-webhook`, `secret`, 1h | Secret in the release namespace. Empty url disables webhooks and the secret mount. |
| `controller.steam.{existingSecret,secretKey,optional}` | `spawnpoint-steam`, `STEAM_API_KEY`, `true` | Secret in the release namespace; env `STEAM_API_KEY` in the controller only (spec §12). Without a key the token pool does not run. |
| `controller.steamToken` | `required` | `--steam-token`: templates without `steamToken` claim a GSLT (`required`) or start without (`disabled`, LAN; kind). |
| `controller.steamVersionCheck.interval` | `10m` | `--steam-version-check-interval`: the controller asks Steam (`ISteamApps/UpToDateCheck`, no key) whether every template's active build is still current (GameBuild condition `UpToDate`, metric `spawnpoint_template_build_up_to_date`, alert `SpawnpointTemplateBuildOutdated`, status page). `0s` turns it off (offline LAN; kind). Needs egress to `api.steampowered.com`; Steam unreachable only logs. |
| `api.replicas`, `api.oidc.*`, `api.service.{name,port}` | 2, required, `spawnpoint-api`/80 | |
| `api.internal.{enabled,port,gameServerServiceAccount}` | `true`, 8082, `agones-sdk` | Internal endpoints (token claim and RCON password, spec §7): `--internal-bind-address`, extra container/Service port reachable from the game namespace; the controller gets `--internal-api-url=http://<service>.<release namespace>.svc.cluster.local:<port>`. Required: every game server's sidecar stores its RCON password there before it becomes Ready, so `enabled: false` fails the rendering. The api also has ClusterRole `spawnpoint-api-<release namespace>` with `tokenreviews` create, its only cluster-wide right. |
| `api.ingress.{enabled,className,host,tlsSecretName,annotations}` | `false`, `nginx`, `spawnpoint-api.cloud.sxcs.de`, `spawnpoint-api-tls`, cert-manager `letsencrypt-prod` + `whitelist-source-range: 10.0.0.0/8` | Only `/v1` is routed. `values-dev.yaml`: on, `spawnpoint-api-dev.cloud.sxcs.de`. DNS below. |
| `ui.{enabled,addressPoolSize,timeZone,refresh,versionWatcherStaleAfter}` | `false`, 41, `Europe/Berlin`, `10s`, `30m` | Status page ([ui.md](ui.md)); `values-dev.yaml` turns it on. |
| `ui.service.{name,port}`, `ui.ingress.*` | `spawnpoint-ui`/80; ingress on, `nginx`, `spawnpoint.cloud.sxcs.de`, `spawnpoint-ui-tls`, same annotations as the api | `values-dev.yaml`: host `spawnpoint-dev.cloud.sxcs.de`. |
| `versionWatcher.*` | enabled, `*/5 * * * *`, 730, cs2, public | CronJob in the release namespace, GameBuilds and the heartbeat ConfigMap `spawnpoint-version-watcher` in the game namespace. Keep it on in every release (dev too): without it new CS2 builds are never built (incident 2026-10-07); the alert `SpawnpointVersionWatcherStale` and the status page warn. |
| `networkPolicy.*` | enabled, `[konventix]`, `[victoria-metrics]`, `internalIngressFrom` = pods `app.kubernetes.io/name=rke2-ingress-nginx,app.kubernetes.io/component=controller` in `kube-system` | `internalIngressFrom` is RKE2's internal ingress-nginx (pod network, hostPort off, LoadBalancer 10.97.142.200). The internal port's peer is always `gameNamespace`. |
| `monitoring.*` | off | VMServiceScrapes, VMRule (`team: spawnpoint`) and GrafanaDashboards for the cluster's VictoriaMetrics stack and grafana-operator, all in the release namespace; keys, alerts and runbooks in `docs/operations.md`. |
| `log.level`, `log.encoder` | `info`, `json` | |
| `*.extraArgs`, `*.extraEnv`, `*.resources`, `*.nodeSelector`, `*.tolerations`, `*.affinity` | | |

## 2. Cutting a release

1. Merge to `main`. Its pipeline builds and publishes `registry.sxcs.de/spawnpoint/spawnpoint:sha-<short>`
   (`build:image`). Wait until that job is green.
2. Tag that commit: `vX.Y.Z` for a release, `vX.Y.Z-rc.N` for a candidate (`git tag v0.1.0-rc.1 && git push
   origin v0.1.0-rc.1`). The tag pipeline runs only:
   - `release:image`: `docker buildx imagetools create` names the existing `sha-<short>` image
     `X.Y.Z` (registry operation, same digest, no rebuild) and passes the digest on. A tag on a
     commit main has not published fails here; re-run the job once main's `build:image` is done.
   - `release:chart`: writes the digest into `values.yaml`, `helm package` with `version` and
     `appVersion` `X.Y.Z` (the image tag defaults to appVersion, so the chart renders
     `registry.sxcs.de/spawnpoint/spawnpoint:X.Y.Z@sha256:…`), `helm push` to
     `oci://registry.sxcs.de/spawnpoint/spawnpoint/charts` → chart
     `oci://registry.sxcs.de/spawnpoint/spawnpoint/charts/spawnpoint:X.Y.Z`.

   Image first, chart second: a chart the HelmOp can see always has its image, and the chart pins
   the image by tag and digest (platform ADR-0016, version pinning).
3. Within its `pollingInterval` the HelmOp picks up the new chart if `X.Y.Z` matches its `version`
   range. A candidate (`-rc.N`) never matches a range like `0.x` (semver prereleases), so it only
   reaches a namespace whose HelmOp pins it exactly.

Check a release locally: `helm show chart oci://registry.sxcs.de/spawnpoint/spawnpoint/charts/spawnpoint --version X.Y.Z`
(after `helm registry login registry.sxcs.de`).

### Upgrade notes

**RCON password via the internal endpoint (internal contract 0.2.0, spec §7, §9, §19).** The sidecar
no longer writes the RCON password as GameServer annotation `agones.dev/sdk-rcon-password`; it posts
it to `POST /internal/v1/rcon-password` of the api (projected token, same checks as the token
claim), which stores it in the immutable Secret `<gameserver>-rcon` in the game namespace, owned by
the GameServer. The lease controller copies it from there into `<lease>-credentials`.

- The api needs its internal listener (`api.internal.enabled: true`, the default; `false` no longer
  renders) and its Role gains `secrets` create (generated, part of the chart).
- Every Fleet rolls once (the sidecar gets `--internal-api-url`, `--internal-token-file` and the
  projected token volume). Ready servers are replaced; Allocated servers keep running with their
  credentials Secret.
- The fallback to the annotation (a one-release migration aid) is removed in this release: a
  GameServer without `<gameserver>-rcon` Secret, even one carrying only the annotation, makes its
  lease fail with `ServerNotReady`. Before upgrading, ensure no Allocated GameServer still relies
  on the annotation (the check from the rc.7 notes; Ready servers are replaced by the Fleet roll
  anyway):
  `kubectl -n <gameNamespace> get gameservers -o json | jq -r '.items[] | select(.metadata.annotations["agones.dev/sdk-rcon-password"]) | .metadata.name'`
  (prints names only).
- If the api is not reachable while the Fleets roll, new servers wait unready (the sidecar retries
  without its own deadline) and become Ready once it answers.

## 3. Dev release: spawnpoint-dev with game namespace cs2-dev

What exists (fleet-workloads): namespace `cs2-dev` in project Gameservers with the agent's
`spawnpoint-dev` ServiceAccount (admin in `cs2-dev` only), its ESO identity (`apps/cs2-dev/`: SA `eso`,
ClusterSecretStore `openbao-cs2-dev`, ExternalSecret `spawnpoint-registry-pull`), the HelmOp
`spawnpoint-dev` (`apps/spawnpoint-dev/helmop.yaml`), the chart registry credential
`fleet-helm-spawnpoint` in `fleet-local` (`apps/spawnpoint/`, ClusterSecretStore `openbao-cs2`),
Rancher projects `p-gameservers` and `p-spawnpoint` (`infrastructure/rancher-projects/`).

### 3.1 Migration from the single-namespace install (release in cs2-dev)

Until chart 0.1.0-rc.5 the release ran in `cs2-dev` next to the game servers. The CRs stay in
`cs2-dev` (they are game namespace objects), so leases, templates, builds and the token pool keep
their data; only Spawnpoint's own objects move. Order matters: the old and the new controller must
never run at the same time (their Leases would be in different namespaces, so both would lead).

1. **openbao-config**: ESO identity of namespace `spawnpoint-dev`: add `spawnpoint-dev` to the
   `for_each` set in `tofu/auth_kubernetes.tf` (role `eso-spawnpoint-dev`) and policy
   `rke2-eso-spawnpoint-dev` (`tofu/policies/rke2-eso-spawnpoint-dev.hcl`, listed in
   `tofu/policies.tf`) reading `workloads/spawnpoint/registry`, the dev subtree
   `workloads/spawnpoint-dev/*` and, if dev runs the token pool, `workloads/konventix/social` (the
   Steam key). The Steam key may now come from OpenBAO in dev, because the agent's `spawnpoint-dev`
   kubeconfig is admin in `cs2-dev` only and has no rights in `spawnpoint-dev`; keep it that way
   (read-only access to pods and logs there at most, never Secrets).
2. **fleet-workloads, namespace bundle** (e.g. `apps/spawnpoint-dev/namespace.yaml`, or a separate
   bundle the HelmOp `dependsOn`): Namespace `spawnpoint-dev` with
   `field.cattle.io/projectId: local:p-spawnpoint`; ServiceAccount `eso` with ClusterRoleBinding
   `eso-auth-delegator-spawnpoint-dev` (`system:auth-delegator`); ClusterSecretStore
   `openbao-spawnpoint-dev` (`conditions: [{namespaces: [spawnpoint-dev]}]`, role
   `eso-spawnpoint-dev`); ExternalSecrets in `spawnpoint-dev`:
   - `spawnpoint-registry-pull` (dockerconfigjson, same template as in `apps/cs2-dev/eso-identity.yaml`);
   - `spawnpoint-steam` (key `STEAM_API_KEY` from `rke2/prod/workloads/konventix/social`), replacing
     the copy made by hand in `cs2-dev`; without the policy grant, copy it once by hand into
     `spawnpoint-dev` instead;
   - `spawnpoint-webhook` (key `secret`) once Konventix dev has a receiver.

   `spawnpoint-registry-pull` stays in `cs2-dev` (`apps/cs2-dev/`): the verification and game server
   pods there pull the Spawnpoint image with it.
3. **Stop the old release**: remove the HelmOp `spawnpoint-dev` (or set `spec.paused: true` and
   delete the Helm release `spawnpoint` in `cs2-dev`) and wait until the Deployments in `cs2-dev` are
   gone. CRDs and the golden PVC carry `helm.sh/resource-policy: keep` and stay; the CRs, Fleets and
   GameServers in `cs2-dev` keep running (nothing deletes them), they are just not reconciled for a
   few minutes. Delete the orphaned leader election Lease `f059856e.sxcs.de` in `cs2-dev` and, once
   step 2 provides it in `spawnpoint-dev`, the hand-made `spawnpoint-steam` copy in `cs2-dev`.
4. **New HelmOp** with `defaultNamespace: spawnpoint-dev`, `dependsOn` the namespace bundle of step 2,
   `fleet-workloads-apps-cs2-dev`, `fleet-workloads-apps-spawnpoint` and the Agones bundle, a chart
   version with `gameNamespace`, `takeOwnership: true` (adopts the kept CRDs and golden PVC) and the
   values below. The Ingress hosts stay the same, so DNS and Konventix are unaffected; the
   certificates are issued again into `spawnpoint-dev` (Secrets `spawnpoint-api-dev-tls`,
   `spawnpoint-dev-ui-tls`).
5. **Check**: `kubectl -n spawnpoint-dev get deploy,pods,lease` (Lease `f059856e.sxcs.de` held by
   the new controller pod), no Deployment of the chart left in `cs2-dev`
   (`kubectl -n cs2-dev get deploy -l app.kubernetes.io/name=spawnpoint`), the controller log has no
   `forbidden`, existing templates show their Ready servers again, a lease from Konventix dev works,
   `https://spawnpoint-dev.cloud.sxcs.de/` is green, and a new game server pod starts (token-claim
   reaches `spawnpoint-api.spawnpoint-dev.svc.cluster.local:8082` through the NetworkPolicy).
   Expect every Fleet to roll once: the pod template's `--internal-api-url` changes from
   `spawnpoint-api.cs2-dev.svc…` to `spawnpoint-api.spawnpoint-dev.svc…`, so Ready servers are
   replaced; Allocated servers keep running (they claimed their GSLT at start).
6. **Afterwards**: the old ClusterRole `spawnpoint-api-cs2-dev` and Roles in `cs2-dev` went with the
   old release; the new ones are `spawnpoint-api-spawnpoint-dev` and Roles `spawnpoint-*` in
   `cs2-dev` owned by the new release. Monitoring: the series of Spawnpoint's own metrics now carry
   `namespace="spawnpoint-dev"` (alerts, dashboards variable `namespace`); game server pod metrics and
   logs stay in `cs2-dev` (dashboards variable `game_namespace`).

### 3.2 HelmOp

```yaml
apiVersion: fleet.cattle.io/v1alpha1
kind: HelmOp
metadata: {name: spawnpoint-dev, namespace: fleet-local}
spec:
  # defaultNamespace, not namespace: the chart has cluster-scoped objects (CRDs, the api's
  # TokenReview ClusterRole) and namespaced objects in two namespaces.
  defaultNamespace: spawnpoint-dev
  pollingInterval: 5m0s
  helmSecretName: fleet-helm-spawnpoint
  dependsOn:
    - name: fleet-workloads-apps-spawnpoint-dev-namespace # namespace, ESO identity, secrets (step 2)
    - name: fleet-workloads-apps-cs2-dev # game namespace, pull secret there
    - name: fleet-workloads-apps-spawnpoint # fleet-helm-spawnpoint
    - name: fleet-workloads-infrastructure-agones # Fleet/GameServer CRDs
  helm:
    repo: oci://registry.sxcs.de/spawnpoint/spawnpoint/charts/spawnpoint
    version: "<first release with gameNamespace>"
    releaseName: spawnpoint
    takeOwnership: true
    timeoutSeconds: 600
    values: # charts/spawnpoint/values-dev.yaml, with the real issuer/audience
      gameNamespace: cs2-dev
      imagePullSecrets: [{name: spawnpoint-registry-pull}] # in spawnpoint-dev AND cs2-dev
      crds: {install: true} # the dev release owns the CRDs (section 1)
      log: {level: debug}
      controller:
        goldenPVC: {name: cs2-golden, create: true} # in cs2-dev, kept on uninstall
        fleetMaxReplicas: 4
        steamToken: required
        leaseRetention: 24h
        webhook: {url: ""} # until Konventix dev has a receiver and the secret exists
      api:
        replicas: 1
        oidc: {issuerURL: "https://idp.sxcs.de/application/o/spawnpoint/", audience: "<client id>"}
        ingress: {enabled: true, host: spawnpoint-api-dev.cloud.sxcs.de, tlsSecretName: spawnpoint-api-dev-tls}
      ui:
        enabled: true
        ingress: {host: spawnpoint-dev.cloud.sxcs.de, tlsSecretName: spawnpoint-dev-ui-tls}
      versionWatcher: {enabled: true} # incident 2026-10-07: with false cs2-dev missed 1.41.8.9
      # Scrapes and alerts; the dashboards only from one release per Grafana (docs/operations.md)
      monitoring: {enabled: true}
```

### 3.3 Other prerequisites (unchanged)

1. **Registry deploy token** (GitLab): group deploy token on group `Spawnpoint` with `read_registry`,
   in OpenBAO at `rke2/prod/workloads/spawnpoint/registry` (`username`, `password`).
2. **HelmOp credential** `fleet-helm-spawnpoint` in `fleet-local` (basic-auth, `apps/spawnpoint/`).
   When production gets its own identity (section 4), move this ExternalSecret to the store
   `openbao-spawnpoint` (conditions `[spawnpoint, fleet-local]`).
3. **Authentik**: OAuth2 provider/application for Spawnpoint (spec §19 point 4); issuer
   (`https://idp.sxcs.de/application/o/<slug>/`, trailing slash) and client id go into
   `api.oidc.issuerURL`/`api.oidc.audience`. The api only turns ready once it has loaded the JWKS.
4. **DNS** (internal resolver, like `tmt.cloud.sxcs.de`): `spawnpoint-api-dev.cloud.sxcs.de` and
   `spawnpoint-dev.cloud.sxcs.de` → `10.97.142.200` (the internal ingress).

## 4. Production: spawnpoint with game namespace cs2

Same as above with `values.yaml` defaults and `gameNamespace: cs2`, plus:

- **openbao-config**: identity `eso-spawnpoint` / policy `rke2-eso-spawnpoint` for namespace
  `spawnpoint` with what `rke2-eso-cs2` reads today (`workloads/spawnpoint/*`,
  `workloads/konventix/social`). Then narrow `rke2-eso-cs2` to `workloads/spawnpoint/registry`
  (the pull secret for the game server pods in `cs2`); the Steam key and the webhook secret no longer
  belong to the game namespace.
- **fleet-workloads**: namespace `spawnpoint` (`field.cattle.io/projectId: local:p-spawnpoint`) with
  SA `eso`, ClusterRoleBinding `eso-auth-delegator-spawnpoint`, ClusterSecretStore
  `openbao-spawnpoint` (conditions `[spawnpoint, fleet-local]`) and ExternalSecrets
  `spawnpoint-steam`, `spawnpoint-webhook`, `spawnpoint-registry-pull` in `spawnpoint`; ExternalSecret
  `spawnpoint-registry-pull` in `cs2`; `fleet-helm-spawnpoint` moves to `openbao-spawnpoint`; remove
  `spawnpoint-steam` from `cs2` (`apps/spawnpoint/externalsecrets.yaml` today).
- `crds.install: false` while the dev release owns the CRDs.
- Webhooks: `controller.webhook.url` = the Konventix receiver (spec §19 point 4), HMAC secret from
  OpenBAO `rke2/prod/workloads/spawnpoint/webhook`, ExternalSecret `spawnpoint-webhook` in
  `spawnpoint` with key `secret` (the chart mounts it as a file):

  ```yaml
  apiVersion: external-secrets.io/v1
  kind: ExternalSecret
  metadata: {name: spawnpoint-webhook, namespace: spawnpoint}
  spec:
    refreshInterval: 1h
    secretStoreRef: {name: openbao-spawnpoint, kind: ClusterSecretStore}
    target: {name: spawnpoint-webhook, creationPolicy: Owner}
    data:
      - {secretKey: secret, remoteRef: {key: rke2/prod/workloads/spawnpoint/webhook, property: hmac}}
  ```

  The same value goes to Konventix to verify `X-Spawnpoint-Signature`. The controller reads the file
  at start; after a rotation restart it (`kubectl rollout restart` is not GitOps: bump a pod
  annotation via `controller.podAnnotations`).
- Steam: `controller.steam.optional: false` (`controller.steamToken: required` is the default).
- Monitoring: `monitoring: {enabled: true}` (scrapes, alerts, the three dashboards in folder
  `Spawnpoint`); set `monitoring.dashboards.enabled: false` in the dev release then. Alertmanager
  route for `team="spawnpoint"` in `docs/operations.md`.
- API and status page from the LAN: `api.ingress.enabled: true` (host `spawnpoint-api.cloud.sxcs.de`)
  and `ui.enabled: true` (host `spawnpoint.cloud.sxcs.de`); DNS overrides for both names →
  `10.97.142.200` in the internal resolver.
- Pin `version` exactly in production, like Konventix.

## 5. Local: kind

```sh
make kind-up        # once: namespaces cs2 (game, Agones) and spawnpoint (release)
make kind-deploy    # chart into spawnpoint with gameNamespace cs2, smoke through the Service
make kind-undeploy  # release, helpers and CRDs gone again
make chart-test     # helm lint, helm template | kubeconform, values schema, test/chart
```

`make kind-deploy` builds the image locally and loads it into kind, runs the dev-only fake OIDC issuer
and webhook receiver (`hack/apismoke`) as pods in `spawnpoint`, installs the chart into `spawnpoint`
with `gameNamespace: cs2`, `values-dev.yaml` plus `hack/kind-deploy-values.yaml` (fake steamcmd and
fake game server flags via `controller.extraArgs`), and checks: all Deployments ready (api 2/2 with
PDB), CRDs owned by the release, the RoleBindings in `cs2` bind the ServiceAccounts in `spawnpoint`,
no release Deployment or Service in `cs2`, the controller holds the leader election Lease in
`spawnpoint` (none in `cs2`), `/readyz`, `/healthz`, `/metrics` of api and controller, auth (401/403),
the api NetworkPolicy (REST port reachable from namespace `konventix`, not from `default`; internal
claim port reachable from `cs2`, not from `default`), and GameBuild → Verified → ServerTemplate →
lease through the Service → credentials → status UI → release, with the webhooks delivered and no RBAC
errors. The release stays installed until `make kind-undeploy`; the other `kind-*-smoke` targets run
their own controller with `--namespace=cs2` (single namespace, `--release-namespace` falls back to it)
and need the release gone first.
