# Operating Spawnpoint

> Paths like `kubernetes/fleet-workloads` and the VictoriaMetrics/VictoriaLogs/grafana-operator
> stack are those of the reference deployment. The metrics, alerts, runbooks and LogsQL queries apply
> to every installation.

Metrics, alerts, dashboards and logs of a Spawnpoint release (spec §13), and what to do when an alert
fires. Everything is delivered GitOps-style through the Helm chart, the way the Konventix chart does
it: the chart renders the scrape targets, the alert rules and the Grafana dashboards when
`monitoring.enabled` is set in the HelmOp values, and the cluster's VictoriaMetrics stack, VictoriaLogs
and grafana-operator pick them up (`kubernetes/fleet-workloads`, `infrastructure/victoria-metrics`,
`infrastructure/victoria-logs`, `infrastructure/grafana`).

Two namespaces per release (docs/deployment.md): Spawnpoint's own pods (controller, api, ui, version
watcher) and with them its metrics, alerts and monitoring objects are in the **release namespace**
(`spawnpoint`, `spawnpoint-dev`); the game server, build and verification pods and the CRs are in the
**game namespace** (`cs2`, `cs2-dev`). Below, `kubectl -n spawnpoint` is for Spawnpoint's pods and
`kubectl -n cs2` for the CRs and game servers.

For the event itself (capacity, checklists before, during and after, incident cheat-sheet) see
[lan-runbook.md](lan-runbook.md).

## 1. Switching it on

`monitoring` is off by default because its objects need the VictoriaMetrics operator and
grafana-operator CRDs (kind has neither). In the HelmOp values:

```yaml
# production HelmOp (release namespace spawnpoint, gameNamespace cs2)
values:
  monitoring:
    enabled: true          # VMServiceScrapes, VMRule, GrafanaDashboards

# apps/spawnpoint-dev/helmop.yaml (release namespace spawnpoint-dev, gameNamespace cs2-dev)
values:
  monitoring:
    enabled: true
    dashboards: {enabled: false}  # once production exists it owns the dashboards, see below
```

| Key | Default | Note |
| --- | --- | --- |
| `monitoring.enabled` | `false` | Master switch for everything below. |
| `monitoring.scrape.interval` | `30s` | Scrape interval of both VMServiceScrapes. |
| `monitoring.rules.enabled` | `true` | VMRule `spawnpoint`. |
| `monitoring.rules.buildDriftFor` | `60m` | `for` of SpawnpointBuildDrift (spec §13 "länger als X Minuten"). |
| `monitoring.rules.noReadyServersFor` | `10m` | `for` of SpawnpointNoReadyServers. |
| `monitoring.rules.apiErrorRatio` | `0.05` | 5xx share that fires SpawnpointAPIErrors. |
| `monitoring.rules.goldenPVCFullRatio` | `0.8` | Used share of the golden PVC that fires SpawnpointGoldenPVCFull. |
| `monitoring.rules.goldenPVCLookback` | `168h` | Window for the last kubelet volume sample of the golden PVC (it is only reported while a build Job mounts it). |
| `monitoring.rules.versionWatcherStaleAfter` | `30m` | Age of the version watcher's last successful run that fires SpawnpointVersionWatcherStale (it runs every 5 minutes). |
| `monitoring.rules.buildOutdatedFor` | `30m` | `for` of SpawnpointTemplateBuildOutdated: time for watcher, build and roll after a CS2 update (about 10-15 minutes). |
| `monitoring.dashboards.enabled` | `true` | One GrafanaDashboard per `files/dashboards/*.json`. |
| `monitoring.dashboards.folder` | `Spawnpoint` | Grafana folder, by title (the operator creates it). |
| `monitoring.dashboards.instanceSelector` | `{dashboards: grafana}` | Labels of the Grafana CR. |

What the chart renders (all in the release namespace):

| Object | What |
| --- | --- |
| VMServiceScrape `spawnpoint-controller` | Service `spawnpoint-controller-metrics`, port `metrics` (`:8080`, plain HTTP), `/metrics`, label `job="spawnpoint-controller"`. |
| VMServiceScrape `spawnpoint-api` | Service `spawnpoint-api`, port `http`, `/metrics` (no token needed; the internal port is not scraped), `job="spawnpoint-api"`. |
| VMRule `spawnpoint` | The alerts of section 4. Every rule carries `team: spawnpoint`, `severity` (`warning`/`critical`) and `namespace` (the release namespace; the metrics carry it as the scrape target's namespace). |
| GrafanaDashboard `spawnpoint-overview`, `spawnpoint-logs`, `spawnpoint-gameservers` | Folder `Spawnpoint`, `allowCrossNamespaceImport: true`, `instanceSelector` `dashboards: grafana`, `resyncPeriod: 10m`. |

Each controller and api replica is its own scrape target with its own registry. Standby controller
replicas run the cache too and report the same `spawnpoint_*` gauges as the leader; rules and
dashboards therefore aggregate gauges with `max`, counters (only the leader counts) with `sum`.

### What the stack needs

- **Scraping:** vmagent selects every VMServiceScrape in the cluster (the stack's default), and the
  chart's NetworkPolicies admit the namespaces in `networkPolicy.metricsFromNamespaces` (default
  `victoria-metrics`) to the controller's `metrics` and the api's `http` port. Nothing to do in the stack.
- **Rules:** vmalert selects every VMRule. Nothing to do.
- **Dashboards:** the Grafana CR in `grafana` carries `dashboards: grafana`; the JSON uses the stack's
  datasource uids `VictoriaMetrics` (type `prometheus`) and `VictoriaLogs`
  (`victoriametrics-logs-datasource`, plugin installed by `infrastructure/grafana/grafana.yaml`) as
  defaults of its datasource variables. The dashboard uids are fixed and every dashboard has a
  namespace variable, so only one release per Grafana installs them (production, `spawnpoint`); the
  dev release sets `monitoring.dashboards.enabled: false` and is selected in the same dashboards
  (until production exists, the dev release ships them).
- **Alertmanager:** the stack routes by alert name to its default receiver (`email`), with
  `severity="info"` blackholed. There is no route for `team="spawnpoint"` yet, so Spawnpoint alerts
  go to the default receiver, like Konventix's `team="konventix"`. A route of its own (for example
  a LAN-ops mail address or a chat webhook during the event) goes into
  `infrastructure/victoria-metrics/fleet.yaml`, `alertmanager.config`:

  ```yaml
  route:
    routes:
      # first match wins: Spawnpoint alerts no longer reach the default e-mail receiver
      - matchers: ['team="spawnpoint"']
        receiver: spawnpoint
        group_by: [alertname, namespace, template]
        repeat_interval: 4h
  receivers:
    - name: spawnpoint
      email_configs:
        - to: lan-ops@example.org   # who is on call for the LAN
          send_resolved: true
  ```

  Dev alerts carry `namespace="spawnpoint-dev"`; add `- namespace="spawnpoint"` to the matchers to
  page only for production and let the dev ones fall through to the default receiver (or a blackhole).
- **Agones:** its controller metrics are not scraped in this cluster. The game server dashboard
  derives Ready/Allocated from Spawnpoint's metrics. To get Agones' own series, a VMServiceScrape for
  `agones-controller` (port `http`, `/metrics`) in `infrastructure/observability/` would do; nothing
  in Spawnpoint depends on it.

### Build and verification placement

The build Job (steamcmd download, tens of GB) runs without toleration and node selector, so it never
lands on the tainted game server node, and has resources (`controller.build.resources`: requests
500m/1Gi, memory limit 2Gi, no CPU limit). The verification test pod runs on the game server node
(`controller.verify.*`), because CS2 needs AVX. A build Job stuck `Pending` means no other node
fits its requests; do not add the game server toleration to fix it (incident 2026-10-05: node
reboot during a build there). Spec §6.3.

### Build retention

The controller deletes old GameBuilds together with their VolumeSnapshot (spec §8 "Retention";
`controller.buildRetention.keep` 3, `grace` 24h; flags `--build-retention-keep`,
`--build-retention-grace`). Per game it keeps the newest build (whatever its phase, so a failed newest
build stays visible to SpawnpointBuildDrift and the version watcher does not create it again), the
`keep` newest `Verified` builds, every template's `status.activeBuild` and `spec.promotedBuild`, and
every build a GameServer still runs (label `spawnpoint.sxcs.de/gamebuild` or a clone of its snapshot).
Of the rest, `Verified` and `Failed` builds go once `grace` has passed since `status.finishedAt`;
builds in progress never. Each deletion is a `BuildDeleted` event on the GameBuild, a log line
`Deleted GameBuild by retention` and `spawnpoint_builds_deleted_total`. A snapshot of the same name
that is not the build's own (annotation `spawnpoint.sxcs.de/gamebuild`) stays. To keep an older build
for a rollback, promote it on a `manual` template; `keep: 0` turns the retention off. A GameBuild
deleted by hand leaves its snapshot behind (no owner reference, spec §6.3): delete it with
`kubectl -n cs2 delete volumesnapshot <name>` once no template uses it.

## 2. Metrics

Controller (`job="spawnpoint-controller"`), in addition to controller-runtime's
(`controller_runtime_reconcile_*`, `workqueue_*`, Go and process metrics):

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `spawnpoint_leases` | gauge | `phase`, `template` | ServerLeases by phase (every phase reported per template, 0 if none). Finished leases stay for `--lease-retention`. |
| `spawnpoint_allocation_duration_seconds` | histogram | `template` | Lease created to Ready. |
| `spawnpoint_ready_servers` | gauge | `template` | `status.readyReplicas` of the template (its Fleet). |
| `spawnpoint_allocated_servers` | gauge | `template` | `status.allocatedReplicas`. |
| `spawnpoint_template_buffer_size` | gauge | `template` | `spec.bufferSize`; 0 means no idle servers by design. |
| `spawnpoint_template_min_replicas` | gauge | `template` | `spec.minReplicas`: the fewest servers the Fleet holds, Ready and allocated together (0 without one, or with `bufferSize: 0`). |
| `spawnpoint_template_max_servers` | gauge | `template` | Most servers the template's Fleet may grow to: `maxReplicas` of its FleetAutoscaler (`--fleet-max-replicas`, at least `bufferSize` and `minReplicas`). |
| `spawnpoint_build_installed` | gauge | `template`, `game`, `policy` | Steam build ID of `status.activeBuild` (0: none). The ID is the value, so a new build adds no series. |
| `spawnpoint_build_latest` | gauge | `game` | Highest Steam build ID of all GameBuilds of the game, any phase. |
| `spawnpoint_builds` | gauge | `game`, `phase` | GameBuilds by phase. |
| `spawnpoint_builds_deleted_total` | counter | `game`, `phase` | GameBuilds (with their snapshot) the build retention deleted. |
| `spawnpoint_build_duration_seconds` | histogram | `phase` | Time in `Downloading`, `Snapshotting`, `Verifying` (observed when the build leaves the phase), and `Total` (Job start to Verified). |
| `spawnpoint_version_watcher_last_success_timestamp_seconds` | gauge | | Unix time of the version watcher's last successful run, from the heartbeat ConfigMap `spawnpoint-version-watcher` in the game namespace; 0 if it never ran there (`versionWatcher.enabled: false`). |
| `spawnpoint_template_build_up_to_date` | gauge | `template`, `build` | 1 if Steam accepts the `reportedVersion` of the template's active build, 0 if Steam requires a newer one (GameBuild condition `UpToDate`, set by the controller's version check every `controller.steamVersionCheck.interval`); absent while unchecked or with the check off. |
| `spawnpoint_steam_accounts` | gauge | `phase` | SteamServerAccounts by phase (`Pending` = no Steam account yet). |
| `spawnpoint_steam_api_errors_total` | counter | `method` | Failed Steam Web API calls of the token pool (`IGameServersService`; the version check's `UpToDateCheck` only logs). |
| `spawnpoint_webhook_failures_total` | counter | `kind` (`lease`/`build`), `result` (`retry`/`gave_up`) | Failed webhook attempts and events given up on. |

API (`job="spawnpoint-api"`):

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `spawnpoint_api_requests_total` | counter | `operation` (OpenAPI operationId, `unknown` for unrouted), `code` | REST API requests. |
| `spawnpoint_api_request_duration_seconds` | histogram | `operation` | Request duration, without the SSE stream (`streamEvents`). |

## 3. Dashboards

All three have a `Metrics` datasource variable (default `VictoriaMetrics`), the Logs dashboard a
`Logs` one (default `VictoriaLogs`), and a `Spawnpoint namespace` variable `namespace` (namespaces
with a scraped controller, default the release namespace) for Spawnpoint's own metrics and pods. The
Logs and Game servers dashboards add a `Game namespace` variable `game_namespace` (namespaces with
`cs2` containers, default the release's `gameNamespace`) for the game server, build and verification
pods; pick the pair that belongs together (`spawnpoint`/`cs2`, `spawnpoint-dev`/`cs2-dev`).

- **Spawnpoint Overview** (`spawnpoint-overview`): right-now tiles (controller/api up, Ready and
  Allocated servers, Ready leases, free Steam accounts, templates behind the newest build, age of the
  version watcher's last successful run, templates on a build Steam no longer accepts, firing
  Spawnpoint alerts); leases by phase and template, allocation latency p50/p95; Ready servers against
  the buffer and Allocated per template; installed vs. newest build ID, GameBuilds by phase, median
  phase durations; Steam accounts by phase and API errors; webhook failures; REST API rate by
  operation and code, p95 latency, 5xx ratio; reconciles, reconcile errors and time, workqueue depth,
  memory.
- **Spawnpoint Logs** (`spawnpoint-logs`): LogsQL over the JSON lines of the Spawnpoint containers
  (`controller`, `api`, `watcher` in `$namespace`; `sidecar`, `token-claim`, `rcon-init`, `verifier`
  in `$game_namespace`): errors by container, lines by level, `Reconciler error` by controller, webhook
  retries and give-ups, recent errors; audit lines (credential reads by outcome, token claims by
  result, the lines themselves); lease and build actions of the REST API; plain output of the build
  Job (steamcmd, `$game_namespace`).
- **Spawnpoint Game servers** (`spawnpoint-gameservers`, extra variable `Template`; Spawnpoint's
  metrics from `$namespace`, kube-state-metrics and cAdvisor series from `$game_namespace`): game servers by
  state (Ready, Allocated from Spawnpoint; the other `cs2` pods count as starting), pod count, Ready
  leases, pods not running, restarts; CPU usage against the limit and CFS throttling of the `cs2`
  containers (Guaranteed QoS, whole CPUs, spec §10), memory working set against the limit, network
  per pod; sidecar CPU and container restarts. Game server pods are found by name
  (`<template>-…`, the Fleet's GameServers); verification pods (`*-verify`) are excluded.

The JSON lives in `charts/spawnpoint/files/dashboards/` and is the source: change it there (export
from Grafana, keep the `${ds}`/`${logs}` datasource references, `__NAMESPACE__` as the `namespace`
default and `__GAME_NAMESPACE__` as the `game_namespace` default). `make chart-test` checks that every
Spawnpoint metric filters on `$namespace` and every pod metric and game server container log on
`$game_namespace`. A dashboard edited in the Grafana UI is reverted on the next resync. `make chart-test`
parses every query.

## 4. Alerts

Severity `critical` means the LAN is affected now (no servers, no API), `warning` that something
degrades or needs a look today. Each section is the runbook the alert links to.

### SpawnpointControllerDown

No controller replica answers `/metrics` for 5 minutes. Nothing reconciles: no new leases become
Ready, expired leases are not cleaned up, builds and the token pool stand still. Running matches are
not affected.
**What to do:** `kubectl -n spawnpoint get pods -l app.kubernetes.io/component=controller`, then its events
and log (Logs dashboard, container `controller`). Crash loop on start: look for `Invalid ...`
configuration lines (a bad HelmOp value) or a missing Secret. Running but not scraped: check the
NetworkPolicy `spawnpoint-controller` and the VMServiceScrape target in vmagent.

### SpawnpointAPIDown

No api replica answers for 5 minutes. Konventix cannot lease, renew or release servers, and new game
server pods cannot claim a GSLT (they wait in `token-claim`).
**What to do:** `kubectl -n spawnpoint get pods -l app.kubernetes.io/component=api`; readiness needs the
cache sync and the OIDC keys (Authentik reachable, `api.oidc.issuerURL` correct). Check the api log
for `OIDC` errors.

### SpawnpointAPIReplicaDown

One api replica has been down for 10 minutes; the others still serve.
**What to do:** look at that pod (events, log). Usually a node problem; the PodDisruptionBudget keeps
one replica. Delete the pod if it hangs.

### SpawnpointReconcileErrors

A reconciler keeps returning errors for 15 minutes (`controller_runtime_reconcile_errors_total`).
**What to do:** Logs dashboard, panel "Reconciler errors by controller", then "Recent errors": the
`error` field names the cause (Kubernetes API, Agones, a conflict that does not resolve, Steam for the
token pool). Persistent RBAC errors (`forbidden`) mean the generated Role and the binary disagree:
the chart and image versions must match.

### SpawnpointAPIErrors

More than `monitoring.rules.apiErrorRatio` (5 %) of the REST API requests answered 5xx for 10 minutes.
**What to do:** Overview "Requests by status code" shows which operation; the api log has
`Handler failed` / `Kubernetes API call failed` lines with the call. 503 usually means the Kubernetes
API or the cache is unavailable.

### SpawnpointNoReadyServers

A template with `bufferSize > 0` has had no Ready game server for `noReadyServersFor` (10 minutes).
The next lease waits in `Allocating` or fails.
**What to do:** `kubectl -n cs2 get servertemplate <template> -o yaml` (conditions `Ready`,
`BuildSelected`, `PoolExhausted`), then the Fleet and its GameServers. Typical causes: all servers
allocated and `fleetMaxReplicas` or the MetalLB pool reached (`PoolExhausted=True`, the stack's
MetalLB alerts), pods unschedulable on the game server node (CPU), no active build
(`NoActiveBuild`), snapshot missing, or servers stuck in `token-claim` (see
SpawnpointSteamPoolExhausted). The Game servers dashboard shows pods that are not running.

### SpawnpointLeaseFailed

At least one ServerLease went to `Failed` in the last 10 minutes.
**What to do:** `kubectl -n cs2 get serverleases --sort-by=.metadata.creationTimestamp`; the
`Allocated`/`Ready` condition of the failed lease names the reason (no Ready server, TTL above the
template's maximum, unknown template, allocation error). One failure during a rush is expected when
the buffer is empty; repeated ones need SpawnpointNoReadyServers' checks or a fix in Konventix'
request.

### SpawnpointAllocationSlow

The 95th percentile from lease to Ready is above 60 s for 15 minutes. Allocation from a Ready
server takes seconds; slow means leases wait for new servers (empty buffer) or the endpoint.
**What to do:** raise the template's `bufferSize` for the event, check the Game servers dashboard for
starting pods and the clone time.

### SpawnpointBuildDrift

A template runs an older build than the newest GameBuild for longer than `buildDriftFor` (60 minutes).
A new CS2 update normally downloads, snapshots and verifies within about 15 minutes; clients on the
new version cannot join old servers.
**What to do:** `kubectl -n cs2 get gamebuilds` — the newest one: still `Downloading`/`Verifying`
(Overview phase durations; the build Job log in the Logs dashboard), `Failed` (its conditions say
why, see SpawnpointBuildFailed), or `Verified` while the template has `buildPolicy: manual` (promote
it: `POST /v1/builds/{name}/promote`). Allocated servers keep their build until released; that is
expected.

### SpawnpointBuildFailed

A GameBuild went to `Failed` in the last 15 minutes.
**What to do:** `kubectl -n cs2 describe gamebuild <name>`: `Downloaded` (`JobFailed`,
`BuildIDMismatch` = Steam is already further, the version watcher creates the next build),
`SnapshotReady` (`SnapshotFailed`/`SnapshotTimeout`: Ceph), `Verified` (`VerificationFailed`,
`ServerExited`, `VerificationTimeout`: the test pod's state is in the message). To retry, delete the
GameBuild; the version watcher (or you) creates it again. The build retention deletes older `Failed`
builds after its grace period (24h), but never the newest build of a game.

### SpawnpointVersionWatcherStale

The version watcher (CronJob `spawnpoint-version-watcher`, every 5 minutes, spec §6.4) has not
succeeded for more than `versionWatcherStaleAfter` (30 minutes), or never in this game namespace
(metric 0: `versionWatcher.enabled: false`, the CronJob is missing). Each successful run writes the
time and the Steam build it saw into the ConfigMap `spawnpoint-version-watcher` in the game namespace.
Nothing is broken yet, but the next CS2 update is not built and up-to-date clients cannot join
(incident 2026-10-07: `cs2-dev` had the watcher off and kept 1.41.8.8 after 1.41.8.9). The status
page shows the same warning as a banner.
**What to do:**
1. `kubectl -n cs2 get configmap spawnpoint-version-watcher -o yaml`: `lastSuccess`, `buildId`. Missing:
   the watcher never succeeded here.
2. `kubectl -n spawnpoint get cronjob spawnpoint-version-watcher`. Not found: the release has
   `versionWatcher.enabled: false`; set it to `true` in the HelmOp values (`kubernetes/fleet-workloads`,
   `apps/spawnpoint*/`), every release needs its own watcher.
3. CronJob present: `kubectl -n spawnpoint get jobs -l app.kubernetes.io/component=version-watcher` and the
   log of the last failed pod (Logs dashboard, container `watcher`; `kubectl logs <pod> -c steamcmd`):
   steamcmd cannot reach Steam (Steam down, no internet in the LAN: expected, silence it), `Forbidden`
   (the chart's Role `spawnpoint-version-watcher` in the game namespace is missing a rule), branch or
   build ID missing in the app info.
4. Until it runs again, create the build by hand: the current build ID of branch `public` from
   `steamcmd +login anonymous +app_info_update 1 +app_info_print 730 +quit` (`depots` → `branches` →
   `public` → `buildid`) or SteamDB, then
   `kubectl -n cs2 create -f -` with a `GameBuild` `cs2-<buildid>` (`spec: {game: cs2, steamAppId: 730,
   branch: public, buildId: "<buildid>"}`, spec §5.3). Templates with `buildPolicy: auto` roll once it is
   `Verified`.

### SpawnpointTemplateBuildOutdated

Steam has rejected the version of a template's active build for more than `buildOutdatedFor`
(30 minutes): clients with the current CS2 version cannot join its servers. The controller asks
Steam (`ISteamApps/UpToDateCheck`, `controller.steamVersionCheck.interval`, 10 minutes) for every
template's active build and writes the answer into the GameBuild condition `UpToDate`; its message
names the required version ("Steam requires version 1.41.8.9, this build reports 1.41.8.8"). Normally
the version watcher has created the new GameBuild within 5 minutes and the template rolls within
about 15; this alert means that did not happen.
**What to do:**
1. `kubectl -n cs2 get gamebuild <build> -o jsonpath='{.status.conditions[?(@.type=="UpToDate")].message}'`
   for the required version, `kubectl -n cs2 get gamebuilds` for a newer build.
2. No newer GameBuild: the watcher is not running (SpawnpointVersionWatcherStale, same steps) — create
   `cs2-<buildid>` by hand as described there.
3. Newer build `Downloading`/`Verifying`: wait (Overview phase durations). `Failed`: see
   SpawnpointBuildFailed. `Verified` but the template has `buildPolicy: manual`: promote it
   (`POST /v1/builds/{name}/promote`), between rounds during the LAN.
4. Allocated servers keep their build until their lease ends; only new leases get the new build.
   During a LAN without internet the check cannot run and the alert stays as it was; turn the check
   off with `controller.steamVersionCheck.interval: 0s` if that is permanent.

### SpawnpointGoldenPVCFull

More than `goldenPVCFullRatio` (80 %) of the golden PVC (`controller.goldenPVC.name`, game namespace)
is used, from the kubelet's `kubelet_volume_stats_used_bytes`/`_capacity_bytes`. The kubelet reports
them only while a pod mounts the PVC, i.e. during a build Job; the rule takes the last sample of the
past `goldenPVCLookback` (7 days), so it keeps firing between builds until a build reports less.
A delta update or a revalidation (the normal path since anonymous delta updates fail with `Access
Denied`, spec §8) needs room for the changed files, about 1-2 GB; the full install, the last
fallback, reserves the full size up front, about 61 GB, so that build fails with `JobFailed`
(steamcmd: disk full) if that much is not free. Snapshots do not count against the PVC.
**What to do:** check the numbers (`kubelet_volume_stats_used_bytes{namespace="cs2",
persistentvolumeclaim="cs2-golden"}` in Grafana Explore). Grow the PVC if its StorageClass allows it
(`allowVolumeExpansion` of `ceph-rbd-retain`; otherwise ask the cluster admins):
`kubectl -n cs2 patch pvc cs2-golden -p '{"spec":{"resources":{"requests":{"storage":"300Gi"}}}}'`
or `controller.goldenPVC.size` when the chart created it. The filesystem grows at the next mount (the
next build Job). Leftovers of aborted downloads live in `steamapps/downloading` and `steamapps/temp`
on the PVC; the build Job removes them only when it falls back to a full install. Do not delete the
app manifest by hand: without it steamcmd wipes the game files (spec §8).

### SpawnpointSteamPoolExhausted

Every SteamServerAccount is assigned for 5 minutes: the next game server waits in `token-claim`.
**What to do:** check `kubectl -n cs2 get steamserveraccounts`: the pool grows to
`max(fleetMaxReplicas, bufferSize) + reserve`; if it does not, the controller cannot create accounts
(Steam API errors, missing key, Valve's limit of 1000) — see SpawnpointSteamAPIErrors. In an
emergency a template can run with `steamToken: disabled` (LAN only, spec §19).

### SpawnpointSteamAccountsFailed

SteamServerAccounts have been `Failed` for 30 minutes (their Steam account vanished, e.g. deleted
on the Steam website).
**What to do:** they are surplus and get deleted after `--steam-pool-shrink-delay`; the pool creates
replacements. If they keep coming back, someone deletes accounts by hand on the Steam account.

### SpawnpointSteamAPIErrors

Steam Web API calls of one method keep failing for 15 minutes.
**What to do:** controller log (`steam` errors): 401/403 means the key in `spawnpoint-steam` is
invalid or revoked (OpenBAO `workloads/konventix/social`), 429 rate limiting (it backs off by
itself), 5xx/timeouts a Steam outage (servers with a token keep running; new ones need a free
account from the pool).

### SpawnpointWebhookFailing

Webhook deliveries to Konventix (`kind` lease or build) have failed for 15 minutes; Spawnpoint
retries with backoff.
**What to do:** controller log `Webhook delivery failed, retrying` has the status or error. Check the
Konventix receiver (`controller.webhook.url`), the shared HMAC secret (signature rejected = 401/403)
and the NetworkPolicy of Konventix. Konventix still sees the state through the REST API and SSE.

### SpawnpointWebhookGaveUp

At least one event was not delivered within `--webhook-give-up` (default 1h) and was dropped
(Warning event `WebhookGaveUp` on the object).
**What to do:** fix the cause as for SpawnpointWebhookFailing; Konventix must reconcile the affected
leases by reading them (`GET /v1/leases/{id}`) — the event is not resent.

## 5. Logs

Every Spawnpoint container logs one JSON object per line to stdout (zap, controller-runtime): the
chart passes `--zap-devel=false --zap-encoder=json --zap-log-level=<log.level>` to controller, api
and version watcher, and the controller passes the same `--zap-*` flags on to the containers it
creates (`verifier` and `fake-cs2` in verification pods, `rcon-init`, `token-claim`, `sidecar` in
game server pods). VLAgent ships the pod logs to VictoriaLogs.

Fields: `ts`, `level` (`info`, `error`, `debug` for `V(1)`), `logger` (`setup`, `api`, `audit`,
`api.internal`, `sidecar`, `token-claim`, `build-verifier`, `version-watcher`, …), `msg` (`_msg` in VictoriaLogs), `caller`, `error`, `stacktrace` (errors
only), plus the key/value pairs of the line (`controller`, `reconcileID`, `lease`, `template`,
`client`, …) and VLAgent's `kubernetes.*` fields. Never in a log line: RCON passwords, GSLTs, the
Steam Web API key, bearer tokens (spec §16 rules 10 and 12; the audit lines name client, lease,
account and outcome only). The `cs2` container (game server output) and the build Job's `build`
container (steamcmd) are plain text.

LogsQL examples (Grafana Explore, datasource VictoriaLogs):

```logsql
# Everything of Spawnpoint (production): its own pods in spawnpoint, the containers it adds in cs2
# (not the game servers' own output)
(kubernetes.pod_namespace:"spawnpoint" AND kubernetes.container_name:in(controller, api, watcher) OR kubernetes.pod_namespace:"cs2" AND kubernetes.container_name:in(sidecar, token-claim, rcon-init, verifier))

# Errors of Spawnpoint's own pods in the last hour, newest first
kubernetes.pod_namespace:"spawnpoint" AND level:error | sort by (_time) desc | limit 100

# Reconcile errors of the lease controller
kubernetes.pod_namespace:"spawnpoint" AND kubernetes.container_name:controller AND _msg:"Reconciler error" AND controller:serverlease

# Who read the credentials of a lease (audit, api)
kubernetes.pod_namespace:"spawnpoint" AND logger:audit AND _msg:"Credentials requested" AND lease:"<lease name>"

# Token claims that were not granted (audit, api)
kubernetes.pod_namespace:"spawnpoint" AND logger:audit AND _msg:~"Token claim" AND NOT result:granted

# RCON passwords the api refused to store (audit, api; the GameServer does not become Ready)
kubernetes.pod_namespace:"spawnpoint" AND logger:audit AND _msg:"RCON password rejected"

# The sidecar of one game server
kubernetes.pod_namespace:"cs2" AND kubernetes.pod_name:"cs2-competitive-abcde-fghij" AND kubernetes.container_name:sidecar

# Webhook problems per event type (controller)
kubernetes.pod_namespace:"spawnpoint" AND _msg:in("Webhook delivery failed, retrying", "Gave up on webhook") | stats by (type) count()

# steamcmd output of a build Job
kubernetes.pod_namespace:"cs2" AND kubernetes.container_name:build AND kubernetes.pod_name:~"cs2-20412345-build"
```
