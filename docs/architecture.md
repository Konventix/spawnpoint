# Architecture

How Spawnpoint works, and why it is built this way. This is an English overview for people who know
Kubernetes and CS2 dedicated servers. The binding details (every field, condition and flag) are in
the German design spec, [`Spawnpoint_SPEC.md`](../Spawnpoint_SPEC.md); section numbers below
(§6.2, ...) point there.

- [The idea](#the-idea)
- [Components](#components)
- [Two namespaces](#two-namespaces)
- [Resource model](#resource-model)
- [Game files: golden PVC, snapshots, clones](#game-files-golden-pvc-snapshots-clones)
- [The update pipeline](#the-update-pipeline)
- [Fleets and the warm buffer](#fleets-and-the-warm-buffer)
- [Anatomy of a game server pod](#anatomy-of-a-game-server-pod)
- [Networking: one IP per server](#networking-one-ip-per-server)
- [The lease lifecycle](#the-lease-lifecycle)
- [The GSLT pool](#the-gslt-pool)
- [REST API, webhooks and SSE](#rest-api-webhooks-and-sse)
- [Security model](#security-model)
- [Observability](#observability)
- [Design decisions](#design-decisions)
- [Non-goals and limits](#non-goals-and-limits)

## The idea

Tournament software should not know Kubernetes. It should be able to say "give me a competitive CS2
server for two hours" and get an address and an RCON password back, as from a hosting provider.
Spawnpoint is that provider for your own cluster:

- **Konventix** (or any client) sees templates, leases, TTLs and events, nothing else.
- **Agones** does what it is good at: Fleets of GameServers, health, allocation without races.
- **Spawnpoint** in between owns everything that is specific to running CS2 on Kubernetes: game
  files, updates, Steam tokens, IP addresses, credentials, readiness and cleanup.

Match logic is deliberately out of scope. In the reference deployment the client (Konventix) hands the leased server to
[TMT2](https://github.com/JensForstmann/tmt2), which drives the match over RCON and log HTTP.
Spawnpoint never talks to TMT2.

## Components

One Go binary and one image. The role is chosen with `--role`:

| Role | Runs as | Does |
|---|---|---|
| `controller` | Deployment, 1 replica with leader election | the reconcilers for `ServerTemplate`, `ServerLease`, `GameBuild`, `SteamServerAccount` and build retention; sole holder of the Steam Web API key |
| `api` | Deployment, 2+ replicas | the REST facade (`/v1`), stateless: it only creates and reads CRs. Also the internal endpoints that game server pods call (token claim, RCON password) |
| `ui` | Deployment, optional | a read-only status page for the event crew ([ui.md](ui.md)). Reads no Secrets |
| `version-watcher` | CronJob, every 5 minutes | asks steamcmd for the current build ID and creates a `GameBuild` when it is new |
| `rcon-init`, `token-claim`, `sidecar` | containers in every game server pod | generate the RCON password, claim a GSLT, report readiness to Agones |
| `verifier` | test pod per build | boots a new build and checks it over RCON |

There is no database. All state that must survive a restart lives in the status of the CRs, and
every reconciler can be run twice in a row without changing anything (spec §16).

## Two namespaces

A release uses two namespaces (spec §3, §5):

- the **release namespace** (`spawnpoint`) holds Spawnpoint itself: its Deployments, Services,
  Ingresses, NetworkPolicies, monitoring objects, the leader election Lease, and the Secrets it
  *reads* (Steam key, webhook HMAC secret, pull secret);
- the **game namespace** (`cs2`) holds everything Spawnpoint *manages*: the CRs, Agones Fleets and
  GameServers, the per-server Services, golden PVC, snapshots, build Jobs, and the Secrets it
  *creates* (lease credentials, GSLT tokens).

Two reasons. Owner references cannot cross namespaces, so the CRs must sit next to the Fleets and
Secrets they own. And people who may look at game servers (a "game servers" team or project) should
not see the Steam key or the webhook secret. The chart binds Roles in the game namespace to the
ServiceAccounts in the release namespace. Only one cluster-wide right exists: the api's
`tokenreviews create`. Details: [deployment.md](deployment.md#rbac-per-namespace).

## Resource model

API group `spawnpoint.sxcs.de/v1alpha1`. All four CRDs are namespaced, have a status subresource
with `conditions`, and validate as much as possible with OpenAPI schema and CEL, without an
admission webhook.

| Kind (short name) | One object per | Phases |
|---|---|---|
| `ServerTemplate` (`stpl`) | server variant, owns one Agones Fleet | conditions `Ready`, `PoolExhausted` |
| `GameBuild` (`gb`) | Steam build ID, named `cs2-<buildid>` | `Pending → Downloading → Snapshotting → Verifying → Verified` or `Failed` |
| `ServerLease` (`sl`) | acquisition, named after the hash of the idempotency key | `Pending → Allocating → Ready → Released`/`Expired`, or `Failed` |
| `SteamServerAccount` (`ssa`) | Steam game server account (GSLT) | `Free`, `Assigned`, `Expired`, `Failed` |

A template:

```yaml
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: ServerTemplate
metadata:
  name: cs2-competitive
  namespace: cs2
spec:
  game: cs2
  buildPolicy: auto          # auto: follow the newest Verified build; manual: only after promote
  bufferSize: 2              # Ready servers kept on top of the allocated ones
  minReplicas: 0             # or: a floor of servers started ahead of time
  defaultTTLSeconds: 7200
  maxTTLSeconds: 21600
  resources:                 # requests = limits (Guaranteed QoS), whole CPUs
    cpu: "2"
    memory: 4Gi
  env:                       # passed to the joedwards32/cs2 image
    CS2_SERVER_HIBERNATE: "0"
  steamToken: required       # required: claim a GSLT from the pool; disabled: LAN mode
```

A lease, as the controller sees it after allocation:

```yaml
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: ServerLease
metadata:
  name: lease-d74377905d39a64b   # lease- + first 8 bytes of SHA-256(idempotency key)
spec:
  templateRef: cs2-competitive
  idempotencyKey: match-4711
  ttlSeconds: 7200               # counts from allocatedAt; renew may only raise it
  allocationDeadlineSeconds: 300 # Failed if no server could be allocated in time
  labels:
    match-id: "4711"             # copied to the GameServer
status:
  phase: Ready
  gameServerName: cs2-competitive-abcde-xyz12
  build: cs2-12345678
  endpoint: {host: 192.0.2.111, port: 27015, tvPort: 27020}
  credentialsRef: lease-d74377905d39a64b-credentials
  allocatedAt: "2026-10-04T18:00:00Z"
  expiresAt: "2026-10-04T20:00:00Z"
  notifiedPhase: Ready           # last phase whose webhook was delivered
```

## Game files: golden PVC, snapshots, clones

A CS2 install is about 60 to 70 GB. Downloading it per server is out of the question, and a shared
read-only volume does not work either: CS2 writes into its own directory, and an update must never
pull the files out from under a running match.

Spawnpoint uses the snapshot and clone features of the CSI driver instead (spec §8):

1. One **golden PVC** (`cs2-golden`, RWO, a StorageClass with `reclaimPolicy: Retain`) holds the
   install. Only the build Job writes to it.
2. Every verified build is frozen in a **VolumeSnapshot** `cs2-<buildid>`.
3. Every game server mounts a **generic ephemeral volume** whose `dataSource` is that snapshot. With
   Ceph RBD this is a thin copy-on-write clone: it binds immediately, costs almost no space, and is
   deleted together with the pod.

Servers always clone from a snapshot of the golden PVC, never from a clone, so the clone depth stays
at one (ceph-csi flattens deeper chains). A `VolumeSnapshot` may be deleted while clones of it are
still mounted (tested with ceph-csi 3.17), so build retention can delete old snapshots while
allocated servers keep running on them. Retention keeps the newest build, the three newest verified
builds (`controller.buildRetention.keep`), every build a template uses or has promoted, and every
build a GameServer still runs.

Agones has no `volumeClaimTemplates` per GameServer; a generic ephemeral volume in the Fleet's pod
template is the way to give each server its own writable copy.

## The update pipeline

```mermaid
flowchart LR
  vw["version watcher<br/>steamcmd app_info_print"] -- "GameBuild cs2-‹id›" --> pending
  pending["Pending"] --> dl["Downloading<br/>steamcmd Job on the golden PVC"]
  dl --> snap["Snapshotting<br/>VolumeSnapshot cs2-‹id›"]
  snap --> ver["Verifying<br/>test pod from a clone,<br/>RCON version + status"]
  ver --> ok["Verified"]
  dl & snap & ver --> fail["Failed"]
  ok -- "buildPolicy: auto,<br/>or POST /v1/builds/‹id›/promote" --> roll["Fleet RollingUpdate<br/>Ready servers replaced,<br/>Allocated servers untouched"]
```

- **Detection.** The only source of new builds is `steamcmd +app_info_print 730` in a CronJob
  (spec §6.4). The job writes a heartbeat ConfigMap; if it has not succeeded for 30 minutes, an
  alert fires and the status page shows "no updater running". On a network without internet, turn
  it off and create `GameBuild`s by hand.
- **Download.** Anonymous delta updates of CS2 fail with `Access Denied` on the manifest of the
  *installed* build. The build Job therefore tries the delta first. If that fails, it clears
  `InstalledDepots` in the app manifest and runs `validate`, which rescans the files and fetches
  only the changed chunks (about 1 GB instead of 61 GB). A full reinstall is the last resort, and
  safe, because the previous state is in the last build's snapshot (spec §8).
- **Verification.** A test pod boots the new build from a clone in LAN mode, without a token, and
  checks over RCON that `version` answers and `status` shows a loaded map. Its `Exe version` becomes
  `status.reportedVersion`.
- **Rollout.** A template with `buildPolicy: auto` switches to the newest verified build and patches
  the Fleet. Agones' `RollingUpdate` replaces Ready servers, never Allocated ones, so running matches
  finish on the build they started with.
- **Up to date?** The controller asks Steam (`ISteamApps/UpToDateCheck`, no key needed) every
  10 minutes whether each template's active build is still accepted. If not, an alert fires and the
  status page shows a banner.

**Event policy.** Players with an updated client usually cannot join servers on the old build, but
rolling servers in the middle of a tournament round is worse. During events, templates run
`buildPolicy: manual`: builds are still downloaded and verified automatically, and the crew promotes
the new build between rounds (`POST /v1/builds/{name}/promote`). Outside events, `auto`.

## Fleets and the warm buffer

Each template owns one Agones `Fleet` with `RollingUpdate` and `Packed` scheduling (spec §6.2). The
controller computes the desired Fleet spec, stores its hash as an annotation and only writes the
Fleet when the hash changes. Agones' own defaulting therefore never causes an update loop, and the
replica count stays with the autoscaler.

The buffer is a `FleetAutoscaler` with the `Buffer` policy:

- `bufferSize: N`: keep N Ready servers on top of the allocated ones. A lease is served from a warm
  server in seconds; a replacement starts in the background.
- `minReplicas: M`: start M servers ahead of time. With `minReplicas: 8, bufferSize: 1`, eight
  servers are waiting before the first round, and a ninth starts only when all eight are taken.
- `maxReplicas` = `controller.fleetMaxReplicas` (default 40), the capacity limit per template,
  usually bounded by the address pool.
- `bufferSize: 0`: no autoscaler, no idle servers; allocated servers stay until released.

## Anatomy of a game server pod

The controller generates the pod template (spec §9). Nothing in it is written by hand:

| Container | Image | Job |
|---|---|---|
| init `token-claim` | Spawnpoint | `POST /internal/v1/tokens/claim` with a projected ServiceAccount token, writes the GSLT to a shared `emptyDir`. Retries until it gets one. Only with `steamToken: required` |
| init `rcon-init` | Spawnpoint | writes a random 32-hex-character RCON password to the shared volume |
| `cs2` | `joedwards32/cs2`, pinned by digest | the game. Its `entry.sh` is replaced by a patched version that Spawnpoint embeds and keeps in the ConfigMap `spawnpoint-cs2-entry`: skip the self-update (`CS2_SKIP_UPDATE=1`), read the RCON password and GSLT from the shared volume, wait for the public IP and pass it as `+net_public_adr` |
| `sidecar` | Spawnpoint | talks to the Agones SDK (health pings), waits for the public IP, logs in over RCON until `status` shows a loaded map, stores the RCON password through `POST /internal/v1/rcon-password`, then calls `Ready()` |

Design points:

- **Ready means playable.** CS2 accepts RCON only after the map has loaded. A server that does not
  get there within `--ready-timeout` stops its health pings, and Agones replaces it.
- **No RBAC in the pod.** The pod keeps Agones' SDK ServiceAccount; Spawnpoint's containers hide
  its token and use a projected token with audience `spawnpoint-internal` instead, which the `cs2`
  container never sees. The api verifies that token with a `TokenReview` and checks that the pod
  belongs to the GameServer named in the request.
- **Guaranteed QoS.** Requests equal limits, whole CPUs: CFS throttling causes tick jitter. For the
  whole pod to be Guaranteed, the Agones SDK sidecar must have requests equal to limits as well,
  which you set in Agones' Helm values.

## Networking: one IP per server

CS2 clients connect to `IP:27015`, and CSTV relays to `IP:27020`. Spawnpoint does not use hostPorts
or Agones' dynamic port allocation (spec §6.2):

- For every GameServer the controller creates a `Service` of type `LoadBalancer` with
  `externalTrafficPolicy: Local`, the ports `27015/UDP` (game), `27015/TCP` (RCON) and `27020/UDP`
  (CSTV), and the annotation `metallb.io/address-pool: <pool>`.
- Once the Service has an IP, the controller writes it to the GameServer as the annotation
  `spawnpoint.sxcs.de/public-address`. The sidecar hands it to CS2 (`+net_public_adr`), and the lease
  reports it as `endpoint.host`. `GameServer.status.address` (the node IP) is not used.
- The size of the address pool is the hard limit for concurrent servers. If a Service gets no IP
  within 60 seconds, the template reports `PoolExhausted`, and the status page turns red.

Why: fixed, standard ports keep server browsers, TMT2, CSTV and players' muscle memory simple, and
a dedicated IP per server survives pod rescheduling within a node pool without port bookkeeping.

## The lease lifecycle

```mermaid
stateDiagram-v2
  [*] --> Pending: POST /v1/leases
  Pending --> Allocating
  Pending --> Failed: unknown template / TTL above max
  Allocating --> Ready: GameServerAllocation + credentials Secret
  Allocating --> Failed: no server within allocationDeadlineSeconds
  Ready --> Released: DELETE /v1/leases/{id}
  Ready --> Expired: now > expiresAt
  Ready --> Failed: GameServer lost
  Pending --> Released: DELETE
  Allocating --> Released: DELETE
  Released --> [*]
  Expired --> [*]
  Failed --> [*]
```

- **Idempotent acquisition.** The lease name is derived from the `Idempotency-Key`. Repeating a
  request with the same key and body returns the existing lease (`200`); a different body with the
  same key is a `422`. A client that crashes after sending the request simply sends it again.
- **Allocation** uses a `GameServerAllocation` through the Kubernetes API, with the lease's name and
  UID as label and annotation on the GameServer. A new lease that reuses the name of a released one
  can therefore never take over the old GameServer.
- **Credentials.** The controller copies the server's RCON password from `<gameserver>-rcon` into an
  immutable Secret `<lease>-credentials`, owned by the lease. Clients read it through
  `GET /v1/leases/{id}/credentials` (scope `spawnpoint:credentials`, audited).
- **TTL** counts from `allocatedAt` and is enforced through `status.expiresAt` and `RequeueAfter`,
  never an in-memory timer. Renew may only extend it, up to the template's `maxTTLSeconds`.
- **End.** Released, expired or failed leases delete their GameServer; the Fleet replaces it with a
  fresh server. Finished leases are kept for `controller.leaseRetention` (72 h) for traceability.

## The GSLT pool

Public CS2 servers need a Game Server Login Token, one per running server. Valve allows up to 1000
game server accounts per Steam account. Spawnpoint manages them with the Steam Web API
(`IGameServersService`, spec §6.5):

- The pool target is the largest number of servers any template can run at once (all Fleets share
  the address pool), plus a reserve, within `--steam-pool-min`/`--steam-pool-max`.
- Each account is a `SteamServerAccount` CR; its token lives only in the Secret `<name>-token`.
  Creating an account is crash-safe: before every `CreateAccount` the controller looks for an existing
  account with the same memo (`spawnpoint/<namespace>/<name>`). The memo also keeps installations
  that share a Steam key (prod and dev) from touching each other's accounts.
- A pod claims a token through the internal endpoint. A claim is idempotent per GameServer and uses
  optimistic concurrency, so no token is ever assigned to two running servers.
- When the GameServer is gone, the account returns to `Free`. A periodic `GetAccountList` sync resets
  expired tokens, picks up regenerated ones and marks accounts that Steam no longer knows as `Failed`.
  Surplus accounts are deleted after a delay.
- Use a dedicated Steam account, not a personal one. A banned server account can restrict the
  owning account.

For a LAN without internet or without public listing, set `steamToken: disabled`: the `token-claim`
container is dropped and servers start without a token.

## REST API, webhooks and SSE

OpenAPI first: [`api/openapi/spawnpoint.yaml`](../api/openapi/spawnpoint.yaml) is the contract, and
the server code is generated from it with `oapi-codegen`. Overview:

| Endpoint | Scope | What |
|---|---|---|
| `GET /v1/templates`, `/v1/templates/{name}`, `/v1/capacity` | `spawnpoint:leases` | templates, active build, ready servers |
| `POST /v1/leases` | `spawnpoint:leases` | acquire (asynchronous, `Idempotency-Key` required) |
| `GET /v1/leases`, `/v1/leases/{id}` | `spawnpoint:leases` | state, endpoint, expiry; list with label filter for resync |
| `POST /v1/leases/{id}/renew`, `DELETE /v1/leases/{id}` | `spawnpoint:leases` | extend, release (idempotent) |
| `GET /v1/leases/{id}/credentials` | `spawnpoint:credentials` | RCON and server password (audited) |
| `GET /v1/builds`, `/v1/builds/{name}` | `spawnpoint:leases` | builds and phases |
| `POST /v1/builds/{name}/promote` | `spawnpoint:builds` | activate a build on `buildPolicy: manual` templates |
| `GET /v1/events` | `spawnpoint:leases` | server-sent events, best effort |

- **Auth.** Every `/v1` call needs a bearer JWT from the configured OIDC issuer (client-credentials
  flow). The api validates signature (JWKS from discovery, cached), `iss`, `aud`, `exp`, `nbf`, and
  reads scopes from the `scope` claim.
- **Errors** are RFC 9457 problem details with stable `type` URIs.
- **Webhooks** (`lease.ready`, `lease.failed`, `lease.expired`, `lease.released`, `build.verified`,
  `build.failed`) are signed with `X-Spawnpoint-Signature: sha256=<HMAC of the raw body>` and retried
  with exponential backoff until a `2xx` or until `controller.webhook.giveUp` (1 h). Delivery state is
  `status.notifiedPhase` on the CR, so there is no outbox table and a controller restart loses
  nothing.
- **SSE** carries the same events with the same IDs for clients that cannot receive webhooks, best
  effort and without replay. For resync after an outage, list leases by label.

## Security model

- **API:** JWT only, verified locally; three scopes; `403 insufficient-scope` when one is missing.
  Through an Ingress or Gateway only `/v1` is routed: `/metrics`, the probes and the internal port
  never are.
- **Internal endpoints** (`:8082`) accept only projected tokens with audience `spawnpoint-internal`,
  verified by `TokenReview` and bound to the calling pod's GameServer (name and UID). A pod can claim
  only its own GSLT and store only its own RCON password, once. A NetworkPolicy admits only the game
  namespace to that port.
- **Secrets:** the Steam key is read only by the controller, from the release namespace. RCON
  passwords and GSLTs exist only in Secrets in the game namespace, never in annotations, labels,
  status, events or log lines; token types redact themselves when formatted. Credential reads,
  token claims and stored passwords are audit-logged without the values.
- **Status page:** `GET`/`HEAD` only, strict CSP, no Secrets in its RBAC, sensitive annotations and
  pod templates dropped from its cache. It has no login, so expose it only on an internal network.
- **Pods:** distroless, non-root, read-only root filesystem, no privilege escalation, all
  capabilities dropped, seccomp `RuntimeDefault`.
- **NetworkPolicies** in the release namespace restrict ingress to Spawnpoint's own pods. The game
  namespace gets none from the chart, because the match system needs RCON and the servers need to
  reach its log endpoint. Add your own if you know your match system's addresses.

## Observability

- **Metrics** (`spawnpoint_*`): leases by phase, allocation duration, ready/allocated servers per
  template, installed vs. latest build, build durations, Steam pool and API errors, webhook
  failures, API requests. Gauges are counted from the cache at scrape time, so the controller keeps
  no in-memory state.
- **Alerts** (VMRule, optional): controller/API down, no ready servers, failed leases, slow
  allocation, build drift, failed builds, golden PVC above 80 %, Steam pool exhausted, webhooks
  giving up, version watcher stale, active build rejected by Steam. Each has a runbook section in
  [operations.md](operations.md).
- **Dashboards** (GrafanaDashboard CRs, optional): overview, logs, game servers.
- **Logs:** every role and every container Spawnpoint creates logs JSON to stdout.
- **Status page:** a traffic light derived only from cluster objects, so it still works when the
  monitoring stack does not ([ui.md](ui.md)).

## Design decisions

From spec §18, with the reasoning:

| Decision | Why |
|---|---|
| Agones as the base | Fleets, health checks and race-free allocation are solved problems. Oversized for a LAN, but a clean interface to grow on. |
| A separate service instead of Agones calls from the client | The client should treat servers like a hosting provider's. Agones stays a replaceable detail behind a lease API. |
| CRDs as the database | Little state that rarely changes (dozens of leases, a handful of builds). Reconciliation brings TTLs, garbage collection and crash recovery for free, and `kubectl` is the debugger. The cost: `v1alpha1 → v1` with field changes will need conversion webhooks. |
| Lease semantics (TTL, renew, release) | They fit Agones and other providers alike, and abandoned servers clean themselves up. |
| Golden PVC + snapshot + CoW clone per server | One download per update, seconds to a fresh server, untouched running matches. Needs a CSI driver with snapshots and cheap clones. |
| Verify before rollout | A broken Valve update must not reach the Fleet. The test pod boots the real build. |
| Manual promote during events | Rolling servers mid-round is worse than a delayed update. |
| LoadBalancer Service per server | Standard ports, a stable IP per server, no hostPort bookkeeping, a clear capacity limit (the pool). |
| Readiness over RCON | "Port open" is not "map loaded". Leases must only ever get playable servers. |
| GSLTs via the Steam Web API | One key instead of hand-maintained tokens, in a pool, because servers are disposable and Valve caps accounts at 1000. |
| Webhook delivery tracked in `status.notifiedPhase` | The controller pattern instead of an outbox: no database, survives restarts. |
| Go + kubebuilder | Agones is Go (clientset, SDK), and kubebuilder is the standard tooling for controllers. |
| No multi-tenancy | One operator, one cluster. |

## Non-goals and limits

- Match logic, matchmaking and tournament brackets (that is the client's job).
- Multi-tenancy, quotas, billing.
- Multi-cluster placement. The REST API reserves a `placement` field and rejects any content in it
  for now.
- Other games. `game` is an enum with the single value `cs2`; the build, verification and pod
  layout are CS2-specific.
- Fixed conventions: node label and taint `sxcs.de/workload=gameserver`, API group
  `spawnpoint.sxcs.de`, ports 27015/27020.
