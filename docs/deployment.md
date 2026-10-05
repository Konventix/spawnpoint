# Deploying Spawnpoint

How Spawnpoint gets from a commit to the cluster: the Helm chart in `charts/spawnpoint/`, the release
pipeline that publishes it, and the Fleet HelmOp in `kubernetes/fleet-workloads` that installs it into
`cs2-dev` and `cs2`. Decisions behind it (German): [spec §19](../Spawnpoint_SPEC.md#19-offene-punkte)
("Deployment-Ort", "Deployment der Rollen"), [§12](../Spawnpoint_SPEC.md#12-sicherheit).

Nothing here is ever applied by hand to RKE2 (CLAUDE.md). The chart is tested on kind
(`make kind-deploy`); the cluster gets it only through a HelmOp.

## 1. The chart

One image, one release per namespace. The release namespace is the Spawnpoint namespace: CRs, golden
PVC, build Jobs, snapshots and game servers all live there, and every Role is bound there.

| Object | What |
| --- | --- |
| Deployment `spawnpoint-controller` | `--role=controller`, 1 replica, leader election (Lease `f059856e.sxcs.de` in the namespace), probes on `:8081` (`/healthz`, `/readyz`), metrics on `:8080` (plain HTTP, Service `spawnpoint-controller-metrics`). `SPAWNPOINT_IMAGE` is the chart's own image reference, so the build verifier, `rcon-init` and sidecar containers it creates run the same digest. Webhook HMAC secret mounted as a file (`--webhook-secret-file`). `STEAM_API_KEY` from Secret `spawnpoint-steam` (optional, for M8). |
| Deployment `spawnpoint-api` | `--role=api`, `api.replicas` (default 2, spread over nodes), one listener `:8080` for `/v1`, `/healthz`, `/readyz`, `/metrics`; PodDisruptionBudget (`minAvailable: 1`) when replicas > 1. |
| Service `spawnpoint-api` | port 80 → `http`: `http://spawnpoint-api.<namespace>.svc.cluster.local` inside the cluster. |
| Ingress `spawnpoint-api` (optional) | `api.ingress.enabled`: internal face (class `nginx`, 10.97.142.200, `whitelist-source-range: 10.0.0.0/8`, cert-manager `letsencrypt-prod`), host `spawnpoint-api.cloud.sxcs.de` / `spawnpoint-api-dev.cloud.sxcs.de`, for Konventix, which cannot reach the Service. Routes **only** the path prefix `/v1` to the Service port `http`: `/metrics`, `/healthz`, `/readyz` (same port, unauthenticated) and the internal claim port never go through it (test/chart checks both). Auth unchanged (Authentik JWT). |
| Deployment, Service, Ingress `spawnpoint-ui` (optional) | `ui.enabled`: the read-only status page ([ui.md](ui.md)), 1 replica, own Role `spawnpoint-ui` (read-only, no Secrets), Ingress on the internal face, host `spawnpoint.cloud.sxcs.de` / `spawnpoint-dev.cloud.sxcs.de`. |
| CronJob `spawnpoint-version-watcher` | spec §6.4, the chart form of `config/version-watcher/` (`versionWatcher.enabled`). |
| ServiceAccounts, Roles, RoleBindings | `spawnpoint-controller`, `spawnpoint-api`, `spawnpoint-version-watcher`, plus `spawnpoint-leader-election`. Namespace-scoped only (below). |
| NetworkPolicies | `networkPolicy.enabled` (default on), ingress only: the api from the namespaces in `apiFromNamespaces` (`konventix`) and `metricsFromNamespaces` (`victoria-metrics`), and with `api.ingress.enabled` from the internal ingress controller (`internalIngressFrom`) to the `http` port only; the ui only from `internalIngressFrom`; the controller's metrics port from `metricsFromNamespaces`. Egress is open on purpose: the controller needs the Kubernetes API, Steam and the Konventix webhook, the api needs Authentik (JWKS); none has an address a policy could name. Kubelet probes are host traffic and not affected. |
| CRDs | GameBuild, ServerTemplate, ServerLease, SteamServerAccount when `crds.install` (below). Never the Agones or snapshot CRDs; those come with their own bundles. |
| PVC (optional) | the golden PVC when `controller.goldenPVC.create` (kept on uninstall). |

All pods: distroless nonroot (uid/gid 65532, `fsGroup` 65532 for the secret file), read-only root
filesystem, no privilege escalation, all capabilities dropped, seccomp `RuntimeDefault`, memory
requests and limits. `values.schema.json` rejects unknown keys, so a typo in the HelmOp values fails
the render instead of silently keeping a default.

### Why hand-written, not the kubebuilder `helm/v2-alpha` plugin

The plugin generates the chart from `config/default` (kustomize): one manager Deployment, a
ClusterRole and ClusterRoleBinding, cert-manager and metrics-auth wiring, and it regenerates (and
overwrites) the templates on every run. Spawnpoint needs two Deployments from one image with
different flags, a Service with a contractual name, a CronJob, namespace-scoped RBAC only and plain
metrics behind NetworkPolicies. That would be a patch layer on top of generated templates; the
hand-written chart is smaller. What must not drift is generated anyway and copied in:

- `make manifests` ends with `make chart-sync`, which copies `config/crd/bases/*.yaml` to
  `charts/spawnpoint/files/crds/` and the generated RBAC (`config/rbac/role.yaml`,
  `config/rbac/api/role.yaml`) to `charts/spawnpoint/files/rbac/`. The templates read those files;
  no rule or schema is written in a template.
- CI (`test`, `lint:chart`) fails on any diff under `charts/` after regeneration.
- `test/chart` (`make chart-test`) renders the chart and checks that the Roles grant exactly the
  generated rules, the CRDs equal `config/crd/bases`, and every Deployment has the chart's image,
  probes, resources and a restricted security context.

### RBAC: the controller's ClusterRole becomes a Role

controller-gen writes the controller markers as ClusterRole `manager-role`
(`config/rbac/role.yaml`, unchanged so `make deploy`/envtest keep working). The chart grants those
rules as Role `spawnpoint-controller` in the release namespace; the api gets Role `spawnpoint-api`
from its own generated file. Rules on cluster-scoped resources cannot be granted by a Role: the chart
moves them (list in `templates/_helpers.tpl`, `spawnpoint.clusterScopedResources`, e.g. TokenReview
for the token claim of M8) into ClusterRole `spawnpoint-<role>-<namespace>` with a binding to the
same ServiceAccount, rendered only when a marker needs one. Today none is rendered.

The kubebuilder metrics authentication (TokenReview/SubjectAccessReview) would need cluster-wide
RBAC, so the controller serves metrics as plain HTTP like the api; the NetworkPolicy decides who
reaches them.

### CRDs: templates, one owner

The CRDs are rendered from templates (not `crds/`), because Helm, and with it Fleet's HelmOp, applies
`crds/` only on the first install and never on upgrade; v1alpha1 schemas will still change. They carry
`helm.sh/resource-policy: keep`, so an uninstall never deletes the leases and builds.

CRDs are cluster-wide, and a Helm release can only own objects no other release owns. **Exactly one
release installs them** (`crds.install: true`); every other release in the cluster sets `false`.
`cs2-dev` is installed first and owns them. To move ownership to `cs2` later: set `false` in the
`cs2-dev` HelmOp (the CRDs stay because of `keep`), then `true` with `takeOwnership: true` in the
`cs2` HelmOp. Schema changes therefore reach the cluster with the owning release; keep CRD changes
backwards compatible while the other release runs an older version.

### Values

`values.yaml` holds the defaults for `cs2`; `values-dev.yaml` is the example for `cs2-dev`
(1 api replica, debug log, smaller fleets, version watcher off). Required: `api.oidc.issuerURL` and
`api.oidc.audience` (the render fails without them).

| Key | Default | Note |
| --- | --- | --- |
| `image.repository` / `tag` / `digest` | `registry.sxcs.de/spawnpoint/spawnpoint`, appVersion, pinned by the release | When pinning `image.tag` by hand, set `image.digest: ""` too. |
| `imagePullSecrets` | `[]` | The chart's own pods, and via `--image-pull-secrets` the pods the controller creates with the Spawnpoint image (verification pod, game server pods). |
| `images.cs2`, `images.steamcmd` | `joedwards32/cs2@sha256:f7f5…` | `--cs2-image`, `--steamcmd-image`, version watcher. Must match the embedded `entry.sh`. |
| `crds.install` | `true` | One owner per cluster, above. |
| `controller.goldenPVC.{name,create,storageClass,size}` | `cs2-golden`, `false`, `ceph-rbd-retain`, `200Gi` | |
| `controller.volumeSnapshotClass`, `verifyStorageClass`, `fleetStorageClass` | `csi-rbd-snap`, `ceph-rbd`, `ceph-rbd` | |
| `controller.metallbAddressPool`, `fleetMaxReplicas`, `leaseRetention` | `gameserver`, 40, 72h | |
| `controller.build.{nodeSelector,tolerations,resources}` | `{}`, `[]`, requests 500m/1Gi, memory limit 2Gi, no CPU limit | The build Job stays off the tainted game server node (incident 2026-10-05: node reboot during a build there); the golden PVC is Ceph RBD, attachable from any node. `--build-*` flags. kind must pass the game server toleration (its hostpath volumes live only there). |
| `controller.verify.{nodeSelector,tolerations}` | `sxcs.de/workload: gameserver`, `[sxcs.de/workload=gameserver:NoSchedule]` | The verification test pod runs on the game server node (CS2 needs AVX). `--verify-node-selector`, `--verify-tolerations`. |
| `controller.webhook.{url,existingSecret,secretKey,giveUp}` | `""`, `spawnpoint-webhook`, `secret`, 1h | Empty url disables webhooks and the secret mount. |
| `controller.steam.{existingSecret,secretKey,optional}` | `spawnpoint-steam`, `STEAM_API_KEY`, `true` | Env `STEAM_API_KEY` in the controller only (spec §12). Without a key the token pool does not run. |
| `controller.steamToken` | `required` | `--steam-token`: templates without `steamToken` claim a GSLT (`required`) or start without (`disabled`, LAN; `values-dev.yaml` and kind until the key is there). |
| `api.replicas`, `api.oidc.*`, `api.service.{name,port}` | 2, required, `spawnpoint-api`/80 | |
| `api.internal.{enabled,port,gameServerServiceAccount}` | `true`, 8082, `agones-sdk` | Internal endpoints (token claim, M8, spec §7): `--internal-bind-address`, extra container/Service port reachable from pods in the namespace; the controller gets `--internal-api-url` for it. `false` passes `--internal-bind-address=` (off). The api then also has a ClusterRole `spawnpoint-api-<namespace>` with `tokenreviews` create, its only cluster-wide right. |
| `api.ingress.{enabled,className,host,tlsSecretName,annotations}` | `false`, `nginx`, `spawnpoint-api.cloud.sxcs.de`, `spawnpoint-api-tls`, cert-manager `letsencrypt-prod` + `whitelist-source-range: 10.0.0.0/8` | Only `/v1` is routed. `values-dev.yaml`: on, `spawnpoint-api-dev.cloud.sxcs.de`. DNS below. |
| `ui.{enabled,addressPoolSize,timeZone,refresh}` | `false`, 41, `Europe/Berlin`, `10s` | Status page ([ui.md](ui.md)); `values-dev.yaml` turns it on. |
| `ui.service.{name,port}`, `ui.ingress.*` | `spawnpoint-ui`/80; ingress on, `nginx`, `spawnpoint.cloud.sxcs.de`, `spawnpoint-ui-tls`, same annotations as the api | `values-dev.yaml`: host `spawnpoint-dev.cloud.sxcs.de`. |
| `versionWatcher.*` | enabled, `*/5 * * * *`, 730, cs2, public | |
| `networkPolicy.*` | enabled, `[konventix]`, `[victoria-metrics]`, `internalIngressFrom` = pods `app.kubernetes.io/name=rke2-ingress-nginx,app.kubernetes.io/component=controller` in `kube-system` | `internalIngressFrom` is RKE2's internal ingress-nginx (pod network, hostPort off, LoadBalancer 10.97.142.200). |
| `monitoring.*` | off | VMServiceScrapes, VMRule (`team: spawnpoint`) and GrafanaDashboards for the cluster's VictoriaMetrics stack and grafana-operator; keys, alerts and runbooks in `docs/operations.md`. |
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

## 3. Rollout to cs2-dev (first install)

What exists already: namespace `cs2-dev` and the `spawnpoint-dev` ServiceAccount (`apps/cs2-dev/`),
Agones managing GameServers in `cs2-dev`, the ESO identity of `cs2` (`apps/spawnpoint/`: SA `eso`,
ClusterSecretStore `openbao-cs2`, ExternalSecret `spawnpoint-steam`). **`cs2-dev` has no ESO identity
yet**, so no ExternalSecret can render there.

1. **Registry deploy token** (GitLab): a group deploy token on group `Spawnpoint` with
   `read_registry` (images and charts of every project in the group). Store it in OpenBAO at
   `rke2/prod/workloads/spawnpoint/registry` with properties `username` and `password`. The `eso-cs2`
   policy already reads `workloads/spawnpoint/*`.
2. **HelmOp credential** (fleet-workloads): Fleet reads `helmSecretName` from `fleet-local`, as
   basic-auth with keys `username`/`password` (a dockerconfigjson is ignored, see
   `apps/konventix-app/externalsecret.yaml`). Add `fleet-local` to the conditions of
   ClusterSecretStore `openbao-cs2` (`apps/spawnpoint/eso-identity.yaml`, same as `openbao-konventix`
   serves `fleet-local`) and an ExternalSecret `fleet-helm-spawnpoint` in `fleet-local`:

   ```yaml
   apiVersion: external-secrets.io/v1
   kind: ExternalSecret
   metadata: {name: fleet-helm-spawnpoint, namespace: fleet-local}
   spec:
     refreshInterval: 1h
     secretStoreRef: {name: openbao-cs2, kind: ClusterSecretStore}
     target:
       name: fleet-helm-spawnpoint
       creationPolicy: Owner
       template:
         type: kubernetes.io/basic-auth
         data: {username: "{{ .username }}", password: "{{ .password }}"}
     data:
       - {secretKey: username, remoteRef: {key: rke2/prod/workloads/spawnpoint/registry, property: username}}
       - {secretKey: password, remoteRef: {key: rke2/prod/workloads/spawnpoint/registry, property: password}}
   ```

3. **Pull secret in cs2-dev** `spawnpoint-registry-pull` (dockerconfigjson, same token, template as
   `konventix-registry-pull` in `apps/konventix/externalsecrets.yaml`). Needs an ESO identity for
   `cs2-dev`. Recommended: its own (SA `eso` in `cs2-dev` with `system:auth-delegator`, role
   `eso-cs2-dev` and policy `rke2-eso-cs2-dev` in `openbao-config` reading only
   `workloads/spawnpoint/registry` and a dev subtree such as `workloads/spawnpoint-dev/*`,
   ClusterSecretStore `openbao-cs2-dev`). Do not just add `cs2-dev` to `openbao-cs2`: everything with
   admin rights in `cs2-dev` (the agent's `spawnpoint-dev` kubeconfig) could then render the Steam Web
   API key. Until the identity exists, create the pull secret once by hand in `cs2-dev`.
4. **Pull secret for the pods the controller creates** (resolved, M8): the build verification pod
   and the game server pods (verifier, `rcon-init`, sidecar, `token-claim`) run the private
   Spawnpoint image. The chart passes its `imagePullSecrets` to the controller as
   `--image-pull-secrets`, which sets them on those pods; the same Secret must exist in the
   namespace (step 3).
5. **Authentik**: an OAuth2 provider/application for Spawnpoint (spec §19 point 4). Its issuer
   (`https://idp.sxcs.de/application/o/<slug>/`, trailing slash) and client id go into
   `api.oidc.issuerURL`/`api.oidc.audience`. The api only turns ready once it has loaded the JWKS, so
   without the provider the api pods stay unready (the controller is unaffected).
6. **Golden PVC**: if `cs2-golden` already exists in `cs2-dev` (M2 tests), keep
   `controller.goldenPVC.create: false`; otherwise set `true` (200Gi on `ceph-rbd-retain`, kept on
   uninstall).
7. **HelmOp** `apps/spawnpoint-dev/helmop.yaml` (or next to `apps/cs2-dev/`), in `fleet-local`:

   ```yaml
   apiVersion: fleet.cattle.io/v1alpha1
   kind: HelmOp
   metadata: {name: spawnpoint-dev, namespace: fleet-local}
   spec:
     namespace: cs2-dev
     pollingInterval: 5m0s
     helmSecretName: fleet-helm-spawnpoint
     helm:
       repo: oci://registry.sxcs.de/spawnpoint/spawnpoint/charts/spawnpoint
       version: "0.1.0-rc.1" # exact pin for a candidate; "0.x" follows every release
       releaseName: spawnpoint
       timeoutSeconds: 600
       values: # charts/spawnpoint/values-dev.yaml, with the real issuer/audience
         imagePullSecrets: [{name: spawnpoint-registry-pull}]
         crds: {install: true} # cs2-dev owns the CRDs (section 1)
         log: {level: debug}
         controller:
           fleetMaxReplicas: 4
           leaseRetention: 24h
           webhook: {url: ""} # until Konventix dev has a receiver and the secret exists
         api:
           replicas: 1
           oidc: {issuerURL: "https://idp.sxcs.de/application/o/spawnpoint/", audience: "<client id>"}
         versionWatcher: {enabled: false}
         # Scrapes and alerts; the cs2 release owns the dashboards (docs/operations.md)
         monitoring: {enabled: true, dashboards: {enabled: false}}
   ```

   `dependsOn` the bundle that renders the pull secret, and the Agones bundle (CRDs of Fleets and
   GameServers).
8. **DNS** (internal resolver, like `tmt.cloud.sxcs.de`): `spawnpoint-api-dev.cloud.sxcs.de` and
   `spawnpoint-dev.cloud.sxcs.de` → `10.97.142.200` (the internal ingress). Without the override the
   names do not resolve to the internal face; the certificates come via cert-manager (DNS-01) anyway.
9. Check (with the `cs2-dev` kubeconfig): `kubectl -n cs2-dev get deploy,pods,lease`, the controller
   log shows `Starting manager` and acquires Lease `f059856e.sxcs.de`; then a GameBuild by hand. From
   the LAN: `https://spawnpoint-dev.cloud.sxcs.de/` shows the status page,
   `https://spawnpoint-api-dev.cloud.sxcs.de/v1/templates` answers 401 without a token, `/metrics`
   on that host answers 404.

## 4. Production (cs2)

Same as above with `values.yaml` defaults, plus:

- `crds.install: false` while `cs2-dev` owns the CRDs.
- Webhooks: `controller.webhook.url` = the Konventix receiver (spec §19 point 4), HMAC secret from
  OpenBAO `rke2/prod/workloads/spawnpoint/webhook` via ClusterSecretStore `openbao-cs2`, ExternalSecret
  `spawnpoint-webhook` in `cs2` with key `secret` (the chart mounts it as a file):

  ```yaml
  apiVersion: external-secrets.io/v1
  kind: ExternalSecret
  metadata: {name: spawnpoint-webhook, namespace: cs2}
  spec:
    refreshInterval: 1h
    secretStoreRef: {name: openbao-cs2, kind: ClusterSecretStore}
    target: {name: spawnpoint-webhook, creationPolicy: Owner}
    data:
      - {secretKey: secret, remoteRef: {key: rke2/prod/workloads/spawnpoint/webhook, property: hmac}}
  ```

  The same value goes to Konventix to verify `X-Spawnpoint-Signature`. The controller reads the file
  at start; after a rotation restart it (`kubectl rollout restart` is not GitOps: bump a pod
  annotation via `controller.podAnnotations`).
- Steam: Secret `spawnpoint-steam` (key `STEAM_API_KEY`) already exists in `cs2`
  (`apps/spawnpoint/externalsecrets.yaml`); set `controller.steam.optional: false` now that M8 uses it
  (`controller.steamToken: required` is the default).
- Monitoring: `monitoring: {enabled: true}` (scrapes, alerts, the three dashboards in folder
  `Spawnpoint`); Alertmanager route for `team="spawnpoint"` in `docs/operations.md`.
- API and status page from the LAN: `api.ingress.enabled: true` (host `spawnpoint-api.cloud.sxcs.de`)
  and `ui.enabled: true` (host `spawnpoint.cloud.sxcs.de`); DNS overrides for both names →
  `10.97.142.200` in the internal resolver.
- Pin `version` exactly in production, like Konventix.

## 5. Local: kind

```sh
make kind-up        # once
make kind-deploy    # chart into kind, smoke through the Service
make kind-undeploy  # release, helpers and CRDs gone again
make chart-test     # helm lint, helm template | kubeconform, values schema, test/chart
```

`make kind-deploy` builds the image locally and loads it into kind, runs the dev-only fake OIDC issuer
and webhook receiver (`hack/apismoke`) as pods, installs the chart with `values-dev.yaml` plus
`hack/kind-deploy-values.yaml` (fake steamcmd and fake game server flags via `controller.extraArgs`),
and checks: both Deployments ready (api 2/2 with PDB), CRDs owned by the release, the controller holds
the leader election Lease, `/readyz`, `/healthz`, `/metrics` of api and controller, auth (401/403), the
api NetworkPolicy (reachable from namespace `konventix`, not from `default`), and GameBuild → Verified
→ ServerTemplate → lease through the Service → credentials → release, with the webhooks delivered and
no RBAC errors. The release stays installed until `make kind-undeploy`; the other `kind-*-smoke`
targets run their own controller and need it gone first.
