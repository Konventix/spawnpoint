# Deploying Spawnpoint

> **Reference material.** This document covers the chart internals (namespaces, RBAC,
> NetworkPolicies, CRD ownership, values) and a GitOps deployment example (Rancher Fleet HelmOps with
> an external secret store). All host names, addresses, registries and secret-store paths in it are
> documentation placeholders (`registry.example.org`, `192.0.2.0/24`, ...). To install Spawnpoint on
> your own cluster, start with [installation.md](installation.md).

How Spawnpoint gets from a commit to a cluster: the Helm chart in `charts/spawnpoint/`, the release
workflow that publishes it, and a GitOps controller (here: a Fleet HelmOp) that installs it into a
dev and a production release. Decisions behind it (German): [spec §19](../Spawnpoint_SPEC.md#19-offene-punkte)
("Namespaces und Rancher-Projekte", "Deployment der Rollen"), [§3](../Spawnpoint_SPEC.md#3-architektur),
[§12](../Spawnpoint_SPEC.md#12-sicherheit).

Do not apply manifests by hand to a cluster that GitOps owns. The chart is tested on kind
(`make kind-deploy`); a real cluster gets it through the GitOps controller (or `helm upgrade`).

## 1. The chart

One image, one release per environment, two namespaces per release:

| | Production | Dev | What lives there |
| --- | --- | --- | --- |
| Release namespace (`helm --namespace`) | `spawnpoint` | `spawnpoint-dev` | Spawnpoint itself: Deployments controller, api, ui; their ServiceAccounts, Services, Ingresses, NetworkPolicies, PDB; the controller's leader election Lease; VMServiceScrapes, VMRule, GrafanaDashboards; the version watcher CronJob; the Secrets Spawnpoint consumes (`spawnpoint-steam`, `spawnpoint-webhook`, the image pull secret). |
| Game namespace (`gameNamespace`) | `cs2` | `cs2-dev` | Everything Spawnpoint manages: the CRs (ServerTemplates, ServerLeases, GameBuilds, SteamServerAccounts), Agones Fleets, GameServers, FleetAutoscalers, the per-GameServer LoadBalancer Services, golden PVC, VolumeSnapshots, build Jobs, verification pods and their Secrets, lease credentials and GSLT token Secrets, ConfigMap `spawnpoint-cs2-entry`. |

Why: whoever may see the game servers (e.g. a Rancher project for them) does not see Spawnpoint's secrets (Steam
Web API key, webhook HMAC), and Spawnpoint's own workloads are not mixed with what Agones manages.
Owner references stay inside the game namespace (template → Fleet, lease → credentials Secret), so the
CRs must live next to the objects they own (spec §5). Clients only talk REST, so they are not
affected by the namespace layout.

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
| Ingress `spawnpoint-api` (optional) | `api.ingress.enabled`: e.g. an internal face (class `nginx`, a `whitelist-source-range` annotation, a cert-manager issuer), host `spawnpoint-api.example.org`, for clients that cannot reach the Service. Routes **only** the path prefix `/v1` to the Service port `http`: `/metrics`, `/healthz`, `/readyz` (same port, unauthenticated) and the internal claim port never go through it (test/chart checks both). Auth unchanged (OIDC JWT). |
| Deployment, Service, Ingress `spawnpoint-ui` (optional) | `ui.enabled`: the read-only status page ([ui.md](ui.md)), 1 replica, `--namespace=<gameNamespace>`, Roles `spawnpoint-ui` (game namespace) and `spawnpoint-ui-release` (release namespace: Lease and api Deployment only), no Secrets, Ingress on an internal face, host `spawnpoint.example.org`. |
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

### RBAC for people

The Roles above are for Spawnpoint's ServiceAccounts. For people, the chart renders two ClusterRoles
that the default `view`, `edit` and `admin` ClusterRoles aggregate (`rbac.aggregateToDefaultRoles`,
default `true`), so project roles built on them (for example Rancher's read-only, project member and project owner,
which bind those defaults in the project's namespaces) cover the Spawnpoint resources in the game
namespace:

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
(the controller needs the Kubernetes API, Steam and the Konventix webhook, the api needs the OIDC provider;
none has an address a policy could name). Kubelet probes are host traffic and not affected.

| Policy | Port | From |
| --- | --- | --- |
| `spawnpoint-api` | `http` (REST API and `/metrics`) | namespaces `apiFromNamespaces` and `metricsFromNamespaces` (both empty by default); with `api.ingress.enabled` or `api.gateway.enabled` the internal ingress controller (`internalIngressFrom`) |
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
The release you install first (say a dev release `spawnpoint-dev`) owns them. To move ownership to production
later: set `false` in the dev HelmOp (the CRDs stay because of `keep`), then `true` with
`takeOwnership: true` in the production HelmOp. Schema changes therefore reach the cluster with the
owning release; keep CRD changes backwards compatible while the other release runs an older version.

### Values

`values.yaml` holds site-neutral defaults; `values-dev.yaml` is the example for a second release
`spawnpoint-dev` / `cs2-dev` (1 api replica, debug log, smaller fleets). Required, without a default:
`gameNamespace`, `api.oidc.issuerURL`, `api.oidc.audience`, `controller.volumeSnapshotClass`,
`controller.verifyStorageClass`, `controller.fleetStorageClass` and, with `goldenPVC.create`,
`controller.goldenPVC.storageClass` (the render fails without them).

| Key | Default | Note |
| --- | --- | --- |
| `gameNamespace` | `""` (required) | The game namespace: `cs2`, `cs2-dev`. Must exist (Agones manages game servers there); the chart does not create it. Every role's `--namespace`; Roles, golden PVC and the internal-port NetworkPolicy peer go there. |
| `image.repository` / `tag` / `digest` | `ghcr.io/konventix/spawnpoint`, appVersion, pinned by the release | When pinning `image.tag` by hand, set `image.digest: ""` too. |
| `imagePullSecrets` | `[]` | The chart's own pods (release namespace), and via `--image-pull-secrets` the pods the controller creates with the Spawnpoint image (verification pod, game server pods) in the game namespace. **The Secret must exist under the same name in both namespaces.** |
| `images.cs2`, `images.steamcmd` | `joedwards32/cs2@sha256:f7f5…` | `--cs2-image`, `--steamcmd-image`, version watcher. Must match the embedded `entry.sh`. |
| `crds.install` | `true` | One owner per cluster, above. |
| `rbac.aggregateToDefaultRoles` | `true` | ClusterRoles `spawnpoint-aggregate-view`/`-edit` for the default view/edit/admin roles (e.g. Rancher), only rendered with `crds.install`; above. |
| `controller.goldenPVC.{name,create,storageClass,size}` | `cs2-golden`, `false`, `""` (required with create), `200Gi` | Created in the game namespace. |
| `controller.volumeSnapshotClass`, `verifyStorageClass`, `fleetStorageClass` | all `""` (required) | Snapshot class and StorageClasses of one CSI driver. |
| `controller.metallbAddressPool`, `fleetMaxReplicas`, `leaseRetention` | `gameserver`, 40, 72h | Pool name must match your MetalLB pool. |
| `controller.buildRetention.{keep,grace}` | 3, 24h | `--build-retention-keep`, `--build-retention-grace`: old GameBuilds and their snapshots are deleted (spec §8, `docs/operations.md` "Build retention"); `keep: 0` turns it off. |
| `controller.build.{nodeSelector,tolerations,resources}` | `{}`, `[]`, requests 500m/1Gi, memory limit 2Gi, no CPU limit | The build Job stays off the tainted game server node (a node reboot during a build there would kill it); the golden PVC must be attachable from any node (network block storage). `--build-*` flags. kind must pass the game server toleration (its hostpath volumes live only there). |
| `controller.verify.{nodeSelector,tolerations}` | `sxcs.de/workload: gameserver`, `[sxcs.de/workload=gameserver:NoSchedule]` | The verification test pod runs on the game server node (CS2 needs AVX). `--verify-node-selector`, `--verify-tolerations`. |
| `controller.webhook.{url,existingSecret,secretKey,giveUp}` | `""`, `spawnpoint-webhook`, `secret`, 1h | Secret in the release namespace. Empty url disables webhooks and the secret mount. |
| `controller.steam.{existingSecret,secretKey,optional}` | `spawnpoint-steam`, `STEAM_API_KEY`, `true` | Secret in the release namespace; env `STEAM_API_KEY` in the controller only (spec §12). Without a key the token pool does not run. |
| `controller.steamToken` | `required` | `--steam-token`: templates without `steamToken` claim a GSLT (`required`) or start without (`disabled`, LAN; kind). |
| `controller.steamVersionCheck.interval` | `10m` | `--steam-version-check-interval`: the controller asks Steam (`ISteamApps/UpToDateCheck`, no key) whether every template's active build is still current (GameBuild condition `UpToDate`, metric `spawnpoint_template_build_up_to_date`, alert `SpawnpointTemplateBuildOutdated`, status page). `0s` turns it off (offline LAN; kind). Needs egress to `api.steampowered.com`; Steam unreachable only logs. |
| `api.replicas`, `api.oidc.*`, `api.service.{name,port}` | 2, required, `spawnpoint-api`/80 | |
| `api.internal.{enabled,port,gameServerServiceAccount}` | `true`, 8082, `agones-sdk` | Internal endpoints (token claim and RCON password, spec §7): `--internal-bind-address`, extra container/Service port reachable from the game namespace; the controller gets `--internal-api-url=http://<service>.<release namespace>.svc.cluster.local:<port>`. Required: every game server's sidecar stores its RCON password there before it becomes Ready, so `enabled: false` fails the rendering. The api also has ClusterRole `spawnpoint-api-<release namespace>` with `tokenreviews` create, its only cluster-wide right. |
| `api.ingress.{enabled,className,host,tlsSecretName,annotations}` | `false`, `nginx`, `""` (required when enabled), `spawnpoint-api-tls`, `{}` | Only `/v1` is routed. Set a source-range annotation and the cert-manager issuer for your site (see `values-dev.yaml`). |
| `ui.{enabled,addressPoolSize,timeZone,refresh,versionWatcherStaleAfter}` | `false`, 10, `UTC`, `10s`, `30m` | Status page ([ui.md](ui.md)); `values-dev.yaml` turns it on. |
| `ui.service.{name,port}`, `ui.ingress.*` | `spawnpoint-ui`/80; ingress off, `nginx`, `""` (required when enabled), `spawnpoint-ui-tls`, `{}` | The page has no login: restrict the source addresses on the Ingress. |
| `versionWatcher.*` | enabled, `*/5 * * * *`, 730, cs2, public | CronJob in the release namespace, GameBuilds and the heartbeat ConfigMap `spawnpoint-version-watcher` in the game namespace. Keep it on in every release (dev too): without it new CS2 builds are never built; the alert `SpawnpointVersionWatcherStale` and the status page warn. |
| `networkPolicy.*` | enabled, `[]`, `[]`, `internalIngressFrom` = pods `app.kubernetes.io/name=ingress-nginx,app.kubernetes.io/component=controller` in namespace `ingress-nginx` | Set `apiFromNamespaces` to the namespaces of in-cluster API clients and `metricsFromNamespaces` to your scraper's namespace; adjust `internalIngressFrom` to your ingress controller or Gateway pods. The internal port's peer is always `gameNamespace`. |
| `monitoring.*` | off | VMServiceScrapes, VMRule (`team: spawnpoint`) and GrafanaDashboards for a VictoriaMetrics stack and grafana-operator, all in the release namespace; keys, alerts and runbooks in `docs/operations.md`. |
| `log.level`, `log.encoder` | `info`, `json` | |
| `*.extraArgs`, `*.extraEnv`, `*.resources`, `*.nodeSelector`, `*.tolerations`, `*.affinity` | | |

## 2. Cutting a release

The public image and chart are built by `.github/workflows/release.yml` (one image, one chart):

1. Merge to `main`. The workflow pushes `ghcr.io/konventix/spawnpoint:edge` and `:sha-<short>`.
2. Tag that commit: `vX.Y.Z` for a release, `vX.Y.Z-rc.N` for a candidate. The workflow builds the
   image once, tags it `X.Y.Z` (and `latest` for non-prerelease tags), attests its provenance, then
   packages the chart with `version` and `appVersion` `X.Y.Z`, the image digest pinned in the packaged
   `values.yaml`, and pushes it to `oci://ghcr.io/konventix/charts/spawnpoint:X.Y.Z`. Image first,
   chart second: a chart a GitOps controller can see always has its image.
   Last it creates the GitHub Release for the tag, with the image digest, the chart reference and
   generated notes; a candidate becomes a pre-release.
3. Within its `pollingInterval` a HelmOp picks up the new chart if `X.Y.Z` matches its `version`
   range. A candidate (`-rc.N`) never matches a range like `0.x` (semver prereleases), so it only
   reaches a namespace whose HelmOp pins it exactly.

Check a release locally: `helm show chart oci://ghcr.io/konventix/charts/spawnpoint --version X.Y.Z`.

The maintainer's own GitLab pipeline (`.gitlab-ci.yml`) does the same for a private registry: `main`
publishes `<registry image>:sha-<short>`, a tag names that image `X.Y.Z` (a registry operation, no
rebuild) and `release:chart` pushes the chart with `image.repository` set to the registry image. You
only need that if you run your own pipeline; it is not part of using Spawnpoint.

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

## 3. A dev release next to production

A second, smaller release (namespace `spawnpoint-dev`, game namespace `cs2-dev`) lets you test chart
and image changes before production. It shares the cluster, so mind the CRD ownership above: one
release installs them. The values start from `charts/spawnpoint/values-dev.yaml`.

### 3.1 HelmOp (Rancher Fleet)

```yaml
apiVersion: fleet.cattle.io/v1alpha1
kind: HelmOp
metadata: {name: spawnpoint-dev, namespace: fleet-local}
spec:
  # defaultNamespace, not namespace: the chart has cluster-scoped objects (CRDs, the api's
  # TokenReview ClusterRole) and namespaced objects in two namespaces.
  defaultNamespace: spawnpoint-dev
  pollingInterval: 5m0s
  dependsOn:                                # whatever must exist first in your repository
    - name: <namespace-and-secrets-bundle>  # namespaces, pull secrets, Steam key, webhook secret
    - name: <agones-bundle>                 # Fleet/GameServer CRDs
  helm:
    repo: oci://ghcr.io/konventix/charts/spawnpoint
    version: "<X.Y.Z>"                      # pin exactly; prereleases never match a range
    releaseName: spawnpoint
    takeOwnership: true
    timeoutSeconds: 600
    values:                                 # charts/spawnpoint/values-dev.yaml with your values
      gameNamespace: cs2-dev
      crds: {install: true}                 # this release owns the CRDs (section 1)
      log: {level: debug}
      controller:
        goldenPVC: {name: cs2-golden, create: true, storageClass: block-retain}
        volumeSnapshotClass: block-snap
        verifyStorageClass: block
        fleetStorageClass: block
        fleetMaxReplicas: 4
        steamToken: required
        leaseRetention: 24h
        webhook: {url: ""}                  # until the receiver exists
      api:
        replicas: 1
        oidc: {issuerURL: "https://idp.example.org/application/o/spawnpoint/", audience: "<client id>"}
        ingress:
          enabled: true
          host: spawnpoint-api-dev.example.org
          tlsSecretName: spawnpoint-api-dev-tls
          annotations: {cert-manager.io/cluster-issuer: letsencrypt}
      ui:
        enabled: true
        ingress:
          enabled: true
          host: spawnpoint-dev.example.org
          tlsSecretName: spawnpoint-dev-ui-tls
      versionWatcher: {enabled: true}       # without it a dev server falls behind after a CS2 update
      monitoring: {enabled: true}           # dashboards only from one release per Grafana
      networkPolicy:
        apiFromNamespaces: [<client-namespace>]
        metricsFromNamespaces: [<scraper-namespace>]
        internalIngressFrom:
          - namespace: <ingress-controller-namespace>
            podLabels: {app.kubernetes.io/name: <ingress-controller>}
```

### 3.2 Other prerequisites

1. **Registry credentials** only if the image comes from a private registry: a pull secret named in
   `imagePullSecrets`, present in both namespaces (for example synced by External Secrets from your
   secret store). The public GHCR image needs none once its package is public.
2. **OIDC provider:** an OAuth2 application for Spawnpoint (spec §19 point 4); issuer
   (for Authentik `https://idp.example.org/application/o/<slug>/`, trailing slash) and client id go
   into `api.oidc.issuerURL` / `api.oidc.audience`. The api only turns ready once it has loaded the
   JWKS.
3. **DNS:** the hosts of the API and the status page must resolve to your ingress controller; if
   they are only reachable internally, the internal resolver needs the entries.
4. **Secrets in the release namespace:** `spawnpoint-steam` (key `STEAM_API_KEY`) and, if webhooks
   are on, `spawnpoint-webhook` (key `secret`). Keep the agent or CI identity that deploys to the
   dev release away from Secrets in the release namespace.

## 4. Production release

Same as above with the `values.yaml` defaults, your production `gameNamespace` (here `cs2`) and:

- `crds.install: false` while the dev release owns the CRDs (or move the ownership, section 1).
- **Secrets** in the release namespace `spawnpoint`: `spawnpoint-steam`, `spawnpoint-webhook`, and
  the pull secret in both namespaces. With External Secrets and a secret store, for example:

  ```yaml
  apiVersion: external-secrets.io/v1
  kind: ExternalSecret
  metadata: {name: spawnpoint-webhook, namespace: spawnpoint}
  spec:
    refreshInterval: 1h
    secretStoreRef: {name: <secret-store>, kind: ClusterSecretStore}
    target: {name: spawnpoint-webhook, creationPolicy: Owner}
    data:
      - {secretKey: secret, remoteRef: {key: <path>/spawnpoint/webhook, property: hmac}}
  ```

  The same value goes to the client to verify `X-Spawnpoint-Signature`. The controller reads the
  file at start; after a rotation restart it (`kubectl rollout restart` is not GitOps: bump a pod
  annotation via `controller.podAnnotations`).
- Webhooks: `controller.webhook.url` = the receiver of your client (spec §19 point 4).
- Steam: `controller.steam.optional: false` (`controller.steamToken: required` is the default).
- Monitoring: `monitoring: {enabled: true}` (scrapes, alerts, the three dashboards in folder
  `Spawnpoint`); set `monitoring.dashboards.enabled: false` in the dev release then. Alertmanager
  route for `team="spawnpoint"` in `docs/operations.md`.
- API and status page: `api.ingress.enabled: true` (or `api.gateway`) and `ui.enabled: true` with
  their hosts, source-range restrictions and certificates, plus the `networkPolicy.*` namespaces.
- Pin `version` exactly in production.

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
