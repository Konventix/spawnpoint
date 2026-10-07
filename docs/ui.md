# Status UI

A small read-only web page that shows whether Spawnpoint is healthy, for the LAN desk screen and a
phone. Role `ui` of the one binary (`--role=ui`), code in `internal/ui/`, chart values `ui.*`.
Decisions (German): [spec §13.1](../Spawnpoint_SPEC.md#131-status-oberfläche).

It is not a replacement for the Grafana dashboards: it reads only cluster objects, so it keeps working
when Prometheus/VictoriaMetrics is down, and it shows the objects themselves (leases, servers, builds)
rather than time series.

## Pages

| Path | What |
| --- | --- |
| `/` | Overview: health traffic light with one line per check, a card per ServerTemplate (Ready / Allocated / total GameServers, buffer, active leases, active build, drift), leases by phase, servers by state, latest build and builds in progress, Steam pool by phase, MetalLB addresses in use, recent webhook give-ups. |
| `/servers` | Agones GameServers grouped by template: name, state, public address (the MetalLB IP of the server's Service, `:27015`), build, lease, the labels the lease put on it (e.g. `konventix.match-id`), age, node. |
| `/leases` | ServerLeases, active ones first: id, GameServer, phase (with the condition reason when not Ready), template, build, endpoint and CSTV endpoint, labels, `allocatedAt`, `expiresAt` with a live countdown, `notifiedPhase`. Filter `?phase=<Phase>` or `?phase=active`. |
| `/builds` | Templates (policy, active, promoted, newest Verified, drift) and GameBuilds newest first: phase, `reportedVersion`, branch, start, finish, duration, `notifiedPhase`, which template uses it, servers running it. |
| `/steam` | SteamServerAccounts: name, app, phase, `assignedTo`, assigned since, `TokenReady` reason, last check. Never a token or its Secret. |
| `/api/ui/summary` | The overview as JSON (health and checks, templates, counters, latest build, addresses, give-ups, version watcher heartbeat, banners) for the refresh script and LAN status screens. Internal, not part of the REST API contract. |
| `/healthz`, `/readyz` | Probes; ready once every informer has synced. |

## Health rules

The overall light is the worst of these checks (`ok`, `warn` = "Degraded", `crit` = "Action needed"):

| Check | crit | warn |
| --- | --- | --- |
| `controller` | Lease `f059856e.sxcs.de` missing, without holder, or not renewed within `leaseDurationSeconds` | |
| `api` | Deployment `spawnpoint-api` missing or 0 ready pods | fewer ready pods than desired |
| `servers` | no template with `bufferSize > 0` has a Ready GameServer | some templates with `bufferSize > 0` have none |
| `steam` | | accounts exist but none is `Free`, or one is `Failed` (no accounts at all: ok, pool off) |
| `builds` | | a template with `buildPolicy: auto` does not run the newest `Verified` build of its game (drift), a template has no active build, or the newest GameBuild is `Failed`. A build in progress is ok. |
| `webhooks` | | a `WebhookGaveUp` event in the last hour (`--ui-webhook-window`) |
| `addresses` | a template reports `PoolExhausted` | ≥ 90 % of the pool (`--ui-address-pool-size`, 41) in use |
| `watcher` | | no successful version watcher run recorded (ConfigMap `spawnpoint-version-watcher` missing: `versionWatcher.enabled: false` or the CronJob never succeeded), or the last one is older than `--ui-version-watcher-stale-after` (30m): no updater is running, new CS2 builds are not picked up |
| `steamversion` | | Steam no longer accepts the `reportedVersion` of a template's active build (GameBuild condition `UpToDate` False, set by the controller's version check): shows the template, the build and "Steam requires version X, this build reports Y". Unchecked (check off, nothing verified yet) is ok. |

A `warn` of `watcher` or `steamversion` also shows as a banner on top of every page (`data-banner`,
`banners` in the summary), and the template card shows the active build's version with an `outdated`
tag. Spec §6.4 has how heartbeat and version check work; the matching alerts are
SpawnpointVersionWatcherStale and SpawnpointTemplateBuildOutdated ([operations.md](operations.md)).

Addresses count the per-GameServer Services of the game namespace that have an IP; with `cs2` and
`cs2-dev` sharing the pool, each page sees only its own namespace's share.

## Layout

A sticky header with "Spawnpoint", the game namespace and the overall light (also the favicon colour and
the tab title), and tabs for the pages. The overview opens with the health panel (big light, one line
per check), then template cards with three large numbers, then tiles. Tables turn into one card per
row below 720 px (labels from `data-label`), so the phone never scrolls sideways; above 1600 px the
type grows for a screen across the room. Light and dark follow `prefers-color-scheme`. All assets are
embedded (`go:embed`): one hand-written CSS file, one small script, three SVG icons; no framework, no
external fonts or CDNs, so the page works in the LAN without internet.

## Refresh and time display

- `static/app.js` fetches the current URL every 10 s (`--ui-refresh`, at least 5 s) and swaps the
  `<body>`, which keeps the scroll position; it pauses while the tab is hidden and marks the footer
  "Connection lost" when a refresh fails. Without JavaScript a `<noscript>` meta refresh reloads the page.
- **Times are rendered on the server in Europe/Berlin** (`--ui-timezone`, tzdata embedded in the
  binary): the LAN and its staff are in Germany, and a screen with a wrong system zone shows the right
  time anyway. Relative times ("in 1h 20m", "5m ago") are rendered by the server too and recomputed
  every second by the script against the server's clock (`data-now`), so countdowns are live even
  when the client's clock is off.

## Security

- **No login in the app.** Access is limited by the network: the Ingress is on the internal face only
  (class `nginx`, 10.97.142.200) with `nginx.ingress.kubernetes.io/whitelist-source-range: 10.0.0.0/8`,
  and the NetworkPolicy `spawnpoint-ui` admits only RKE2's ingress-nginx pods
  (`kube-system`, `app.kubernetes.io/name=rke2-ingress-nginx`, `app.kubernetes.io/component=controller`;
  `networkPolicy.internalIngressFrom`).
- **Read-only:** only `GET` and `HEAD`, everything else is 405. RBAC: Role `spawnpoint-ui` from the
  markers in `internal/ui/rbac.go` (`config/rbac/ui/role.yaml`), `get`/`list`/`watch` on the four CRDs,
  GameServers, Fleets, Services, `events.k8s.io` Events and the ConfigMap `spawnpoint-version-watcher`
  (by name, `resourceNames`; times and a build ID) in the game namespace (Role `spawnpoint-ui`),
  the controller's leader election Lease and the api Deployment in the release namespace (Role
  `spawnpoint-ui-release`; the cache watches only those two objects there, by name). **No
  Secrets or Pods, and no other ConfigMap.** The server additionally refuses any Secret read in code.
- **No credentials on the page:** the cache transform drops the `agones.dev/sdk-rcon-password`
  annotation (only GameServers of sidecars before the internal RCON endpoint still carry it) and the pod templates of GameServers and Fleets before anything is stored; the views copy
  only the fields they show (no template `env`, no `configBundleURL`, no `tokenSecretRef`). Tests
  (`internal/ui/ui_test.go`, `hack/kind-ui-smoke.sh`) assert that no Secret value and no RCON password
  appears on any page.
- Headers on every response: `Content-Security-Policy: default-src 'self'; script-src 'self';
  style-src 'self'; ...; frame-ancestors 'none'` (no `unsafe-inline`: no inline script or style
  attribute anywhere), `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`,
  `X-Content-Type-Options: nosniff`, `Cache-Control: no-store`.
- **Later, if the page should need a login:** Authentik forward auth on the Ingress, no code change,
  e.g. in `ui.ingress.annotations`:

  ```yaml
  nginx.ingress.kubernetes.io/auth-url: http://ak-outpost-<name>.authentik.svc.cluster.local:9000/outpost.goauthentik.io/auth/nginx
  nginx.ingress.kubernetes.io/auth-signin: https://spawnpoint.cloud.sxcs.de/outpost.goauthentik.io/start?rd=$scheme://$http_host$escaped_request_uri
  nginx.ingress.kubernetes.io/auth-response-headers: Set-Cookie,X-authentik-username,X-authentik-groups
  nginx.ingress.kubernetes.io/auth-snippet: proxy_set_header X-Forwarded-Host $http_host;
  ```

  (plus a proxy provider in forward-auth mode and an outpost; check the snippet annotations are allowed
  on RKE2's ingress-nginx).

## Deployment

Chart values (`charts/spawnpoint/values.yaml`, [deployment.md](deployment.md)):

```yaml
ui:
  enabled: true                       # default false; values-dev.yaml: true
  addressPoolSize: 41                 # MetalLB pool gameserver 10.99.142.110-150
  timeZone: Europe/Berlin
  refresh: 10s
  versionWatcherStaleAfter: 30m       # warn after this long without a successful watcher run
  ingress:
    enabled: true
    className: nginx
    host: spawnpoint.cloud.sxcs.de    # dev release: spawnpoint-dev.cloud.sxcs.de
    tlsSecretName: spawnpoint-ui-tls
    annotations:
      cert-manager.io/cluster-issuer: letsencrypt-prod
      nginx.ingress.kubernetes.io/whitelist-source-range: 10.0.0.0/8
```

**DNS:** the internal resolver needs `spawnpoint.cloud.sxcs.de` and `spawnpoint-dev.cloud.sxcs.de` →
`10.97.142.200`, exactly like `tmt.cloud.sxcs.de` (fleet-workloads `apps/tmt2/tmt2.yaml`). The
certificate comes from cert-manager (DNS-01) regardless.

Flags of the role: `--ui-bind-address` (`:8080`), `--namespace` (the game namespace),
`--release-namespace` (default `$POD_NAMESPACE`, which the chart sets from the Downward API; where
`--ui-leader-lease` and `--ui-api-deployment` are looked up), `--ui-leader-lease`
(`f059856e.sxcs.de`), `--ui-api-deployment` (`spawnpoint-api`), `--ui-address-pool-size` (41),
`--ui-webhook-window` (1h), `--ui-refresh` (10s), `--ui-timezone` (`Europe/Berlin`),
`--ui-version-watcher-stale-after` (30m).

## Tests

- `internal/ui`: envtest with all four CRDs and the Agones CRDs: every page and the summary render
  from seeded objects, health rules (table test), lease filter, read-only (405), probes, security
  headers, the cache options against a real API server (field selector on Event `reason`, label
  selector on Services, RCON annotation stripped, Lease and api Deployment only from the release
  namespace, no CR from it, of the ConfigMaps only the watcher's heartbeat), a credentials Secret, GSLT Secrets and the RCON
  annotation never appear, only the watched types are read.
- `test/chart`: Deployment, Service, Ingress (class, host, TLS, whitelist), NetworkPolicy (only
  ingress-nginx in kube-system), both Roles equal the generated rules (game and release namespace)
  and have no Secrets.
- kind: `make kind-deploy` installs the ui (values-dev.yaml, Ingress off in kind) and runs
  `hack/kind-ui-smoke.sh` while its lease is Ready; `make kind-ui-smoke` runs it alone against the
  installed release: pages and summary through a port-forward, headers, 405 on writes, leader and api
  ok, the lease listed, no value of any Secret in the game or the release namespace on any page, NetworkPolicy (reachable
  from a pod labelled like ingress-nginx in kube-system, not from default), no RBAC errors.
