# LAN runbook: running Spawnpoint at SXLAN

> **A real event runbook.** Written for SXLAN's crew and cluster (one game server node, MetalLB pool
> `gameserver`, Konventix and TMT2 driving the matches). Node names, addresses and numbers are that
> site's; the method (capacity math, checklists, incident handling) applies to any event.

For the operator on duty at a LAN event (SXLAN, about 160 players). It assumes the release is already
deployed ([deployment.md](deployment.md)), monitoring is on ([operations.md](operations.md), alert
runbooks there) and Konventix drives the matches ([konventix-integration.md](konventix-integration.md)).
Decisions and open points (German): [spec](../Spawnpoint_SPEC.md) §6, §8, §10, §19.

Names used below: production is release namespace `spawnpoint` and game namespace `cs2`, dev is
`spawnpoint-dev` and `cs2-dev`, TMT2 is `tmt2` / `tmt2-dev`. The template is called
`cs2-competitive`; use your real template names. Everything below is production unless it says dev.
Never apply manifests by hand that Fleet owns (CLAUDE.md); the `kubectl patch` commands below change
runtime state of CRs for the event, and anything that must outlive the event goes into
`kubernetes/fleet-workloads` (see "Changes that must go through Git").

Status of the facts used here (real cluster, 2026-10-05): full CS2 install about 9 min (73 GB),
snapshot about 3 s, a new game server is Ready 40-60 s after a Fleet change, one CS2 server is
2 CPU / 4 Gi, anonymous steamcmd delta updates fail (the build job falls back to a full install).

**Not tested on the real cluster, treat as unknown:**

| Item | What we do not know | Spec |
| --- | --- | --- |
| Steam outage | Server side tested 2026-10-05 in `cs2-dev` (no internet, cluster only): a new server still claims its GSLT, loads the map and is Ready in ~20 s, CS2 waits for the Steam login and keeps running. Still untested: whether clients can join, and the server list | §19 open point 1 |
| Valve update during play | Whether connected players are kicked, whether old-build servers keep running, whether updated clients can join old servers ("in der Regel nicht") | §19 open point 2 |
| Load at full size | Behaviour of 5 CS2 servers with 10 players each on one node (CFS throttling, tick jitter), and of more than about 6 servers at once on Ceph clones | §10 |
| Many servers at once | Time for a whole round to become Ready (the 40-60 s was measured for single servers) | - |
| Ceph snapshot retention | Whether ceph-csi keeps a RBD image alive until the last clone is gone (deleting a snapshot under a mounted clone worked, §8) | §8 |

Rehearse these in `cs2-dev` before the event if there is time (suggestions in the relevant sections).

## 1. Capacity planning

### 1.1 Servers per node

Per game server pod (Guaranteed QoS, requests = limits):

| Container | CPU | Memory |
| --- | --- | --- |
| `cs2` | 2000m | 4 Gi |
| `sidecar` | 100m | 64 Mi |
| `agones-sdk` (added by Agones) | 50m | 64 Mi |
| init containers `token-claim`, `rcon-init` (100m each, run before `cs2`) | 0 (not counted next to the running containers) | 0 |
| **Pod** | **2150m** | **about 4.13 Gi** |

Node `rke2-agent-gs-1`: 14 vCPU, **12.5 CPU allocatable**, about 23 GiB.

- CPU: 12500m / 2150m = 5.8, so **5 servers** (6 would need 12900m). The spec's "about 6" counts the
  2 CPU of `cs2` only. DaemonSets of the node (CNI, MetalLB speaker, log and metric agents, ceph-csi)
  take their requests from the same 12.5; check the real number, see below.
- Memory: 23 GiB / 4.13 Gi = 5.6, so also **5 servers**. 6 do not fit either.
- The **verification pod** of a new build (`<build>-verify`, 2 CPU / 4 Gi, `--verify-cpu`) runs on the
  same node. With 5 servers running it does not fit (5 x 2150m + 2000m = 12750m > 12500m) and stays
  `Pending` until `--verify-timeout` (15 min) turns the build `Failed` with `VerificationTimeout`.

So one node gives **5 servers, or 4 servers while a build verification must be possible**. Buffer
servers (Ready, idle) cost the same as Allocated ones, and the Fleet autoscaler (`bufferSize`) adds
`bufferSize` idle servers on top of the Allocated ones: with 5 slots, `bufferSize: 2` leaves room for
3 matches.

Check on the cluster (before the event, and whenever in doubt):

```sh
kubectl describe node rke2-agent-gs-1 | sed -n '/Allocatable/,/System Info/p;/Allocated resources/,/Events/p'
kubectl -n cs2 get pods -o wide --field-selector spec.nodeName=rke2-agent-gs-1
kubectl -n cs2 get pods --field-selector status.phase=Pending      # starved servers / verification pod
kubectl -n cs2 get pod <game server pod> -o jsonpath='{.status.qosClass}{"\n"}'   # must be Guaranteed
```

Whole CPUs only pay off with the kubelet's `cpu-manager-policy=static`; spec §10 notes it was not active
on 2026-10-04. Confirm it (`/var/lib/kubelet/cpu_manager_state` on the node) and look at the Game servers
dashboard panel "CFS throttling" during the rehearsal.

### 1.2 Matches in parallel

Assumption to replace with the real bracket: a round with 160 players in 5v5 is up to **16 matches at
once** (32 teams). Servers needed at the start of a round = matches + buffer (2-3 for a late match or
re-lease) = **18-19**.

| Game server nodes (same size as `rke2-agent-gs-1`) | Servers (CPU and memory) | Parallel matches, keeping 1 slot for verification and 2 buffer |
| --- | --- | --- |
| 1 | 5 | 2 |
| 2 | 10 | 7 |
| 3 | 15 | 12 |
| 4 | 20 | 17 |

Rule: `nodes = ceil((matches + buffer) / 5)`; the verification slot is one free slot on any node.

**One node is too small for a full tournament round.** It runs 4-5 matches at once; 16 first-round
matches would need 3-4 waves of about an hour each. One node is enough only for a reduced format
(at most 4 parallel matches, e.g. an 8-team bracket or groups played in staggered slots, with
strict release discipline). Decide the format against the node count
before the event, or add nodes (1.4).

If matches are staggered, the lease create burst is smaller, but a lease waits only
`allocationDeadlineSeconds` (default 300 s) for a free server, then it is `Failed`
(`lease.failed`, reason `NoCapacity`). Konventix must retry, or the schedule must leave capacity.

### 1.2a Measured load (2026-10-05, `cs2-dev`, CS2 1.41.8.8, rke2-agent-gs-1)

| Server state | CPU of the `cs2` container (5 min avg / peak) | Memory (working set) | CFS throttling |
|---|---|---|---|
| idle, map loaded | 0.07 cores | ~800 MiB | 0 |
| 9 bots playing de_dust2 | 0.14 / 0.18 cores | ~845 MiB | 0 |
| Konventix test match (few players) | 0.14 cores | ~980 MiB | 0 |

The 2 CPU / 4 Gi request is generous by a factor of ~10 (CPU) and ~4 (memory) for bots. Real
players (10 humans, subtick networking) cost more and are **not measured yet**. If a match with
real players stays below ~0.6 cores and ~1.5 GiB, templates can use `resources: {cpu: "1",
memory: 2Gi}` — still whole CPUs (static CPU manager later) — and one node then holds ~10 servers
instead of 5, halving the node count of section 1.2. Measure with real players first (Grafana
"Spawnpoint / Game servers": CPU against limit and throttling).

### 1.3 MetalLB, GSLT, templates

- **MetalLB:** pool `gameserver` has **41 IPs** (10.99.142.110-150), **shared** by `cs2` and
  `cs2-dev`. Every GameServer, Ready or Allocated, holds one for its whole life. Check use:
  ```sh
  kubectl get svc -A -l app.kubernetes.io/component=gameserver-service --no-headers | wc -l
  kubectl -n cs2 get svc -l app.kubernetes.io/component=gameserver-service \
    -o custom-columns=NAME:.metadata.name,IP:.status.loadBalancer.ingress[0].ip
  ```
  Production has `controller.fleetMaxReplicas: 40` as the cap of the autoscaler (pool minus one).
  Dev may take up to its own `fleetMaxReplicas` (4 in the dev HelmOp). During the event set dev to
  `bufferSize: 0` (3.1/2) so dev never competes for IPs and CPU.
- **Cap the Fleet at what the nodes can run.** The autoscaler creates `allocated + bufferSize` servers up
  to `fleetMaxReplicas`. On one node that is far more than fits: surplus GameServers stay `Pending`,
  each already holding a MetalLB IP and a GSLT. Set `controller.fleetMaxReplicas` to the node capacity
  (5 for one node; `5 x nodes` in general, at most 40) for the event.
- **GSLT pool:** target = `clamp(max(fleetMaxReplicas, bufferSize, minReplicas) + reserve, min, max)`; defaults
  reserve 2, min 0, max 100, so 42 accounts with `fleetMaxReplicas: 40`. A token stays assigned until
  its GameServer object is gone (also during shutdown), and every running server needs its own. Size
  the pool for the peak number of servers **plus a reserve of about 10** (replacement servers while
  old ones shut down, one failed round). Valve's limit is 1000 accounts per Steam account. For the
  event, in the HelmOp values:
  ```yaml
  controller:
    fleetMaxReplicas: 20                    # = server capacity of the nodes, see above
    extraArgs: ["--steam-pool-reserve=10"]  # or --steam-pool-min=30 for a fixed floor
  ```
  The pool is created ahead of time (that is the Steam outage insurance, 3.6); it shrinks again one hour
  (`--steam-pool-shrink-delay`) after the target drops. Pool exhausted means new servers wait in
  `token-claim` (alert SpawnpointSteamPoolExhausted).
- **Templates:** one template (`cs2-competitive`) serves all matches. Other templates (fun servers) also
  eat CPU and IPs; give them `bufferSize: 0` during the event.

### 1.4 More capacity

1. Add a node: label `sxcs.de/workload=gameserver`, taint `sxcs.de/workload=gameserver:NoSchedule`
   (the Fleet pods carry the toleration; check the template pod spec for the node selector). The CPU
   type must have AVX (spec §10). Kubelet `cpu-manager-policy=static` and `full-pcpus-only=true`,
   `cpuClass` label `spawnpoint.sxcs.de/cpu-class` only if templates select it. The build job
   deliberately avoids tainted nodes; the verification pod uses them.
2. MetalLB: the pool is only advertised by `rke2-agent-gs-1` via `eth3` (spec §19). A new node must
   be added to the L2 advertisement for that interface, or its servers are unreachable. More than 41
   servers also needs more addresses in the pool `gameserver` (`kubernetes/fleet-workloads`,
   infrastructure) and `ui.addressPoolSize` plus `--ui-address-pool-size`.
3. Raise `controller.fleetMaxReplicas` and the GSLT reserve to match; raise
   `bufferSize` only for the round starts (2/3).
4. Ceph: each server writes to a thin clone of a 200 Gi snapshot (`restoreSize`); check the cluster
   has the headroom for the number of servers (spec §8).

## 2. Before the event

### T-7d

- [ ] Capacity decided (section 1): format vs number of nodes, `fleetMaxReplicas`, GSLT reserve. Extra
  nodes added and rehearsed (a server started and reachable on each).
- [ ] Newest CS2 build installed and verified. `kubectl -n cs2 get gamebuilds,servertemplates` shows
  `Verified` for the newest build and `BuildSelected=True` on the template.
- [ ] Golden PVC and snapshot space: `kubectl -n cs2 get pvc cs2-golden` (200 Gi, install 73 GB; a
  full-install fallback needs the full space again), `kubectl -n cs2 get volumesnapshot`. Ask the Ceph
  admins for pool headroom (`ceph df`): every server is a clone.
- [ ] Alert route for `team="spawnpoint"` to the LAN-ops address (operations.md "What the stack
  needs", `infrastructure/victoria-metrics/fleet.yaml`); consider `monitoring.rules.buildDriftFor: 20m`
  for the event (default 60 m).
- [ ] The HelmOp values for the event (1.3) merged and rolled out through `kubernetes/fleet-workloads`.
- [ ] Rehearse in `cs2-dev` (not during the event window): the Steam outage and the Valve update items
  of the table above, if possible. Idea: a temporary NetworkPolicy in `cs2-dev` that blocks egress to
  Steam, then start a server with and without a GSLT.

### T-1d

- [ ] **Freeze builds** on the event templates (builds still run automatically, activation is manual):
  ```sh
  ACTIVE=$(kubectl -n cs2 get stpl cs2-competitive -o jsonpath='{.status.activeBuild}')
  kubectl -n cs2 patch stpl cs2-competitive --type merge \
    -p "{\"spec\":{\"buildPolicy\":\"manual\",\"promotedBuild\":\"$ACTIVE\"}}"
  kubectl -n cs2 get stpl cs2-competitive -o jsonpath='{.spec.buildPolicy} {.spec.promotedBuild} {.status.activeBuild}{"\n"}'
  ```
  Set `promotedBuild` to the current build so nothing changes; with `manual` and an empty
  `promotedBuild` the active build also stays, but the explicit value is unambiguous. Check that the
  template is not reverted by Git (see "Changes that must go through Git").
- [ ] **Active build is the one you want** (and the newest Valve build): `kubectl -n cs2 get gb` and
  compare `status.reportedVersion` with the version the players' clients have (Steam).
  Condition `BuildSelected` is `True` with reason `Promoted`.
- [ ] **TTLs for the event:** `defaultTTLSeconds` at least match length plus margin (bo3 with
  overtime: 10800), `maxTTLSeconds` high enough (21600 is the default). The TTL is the **total** life
  from `allocatedAt`; the server is deleted at expiry, even mid-match (3.7).
  ```sh
  kubectl -n cs2 patch stpl cs2-competitive --type merge -p '{"spec":{"defaultTTLSeconds":10800,"maxTTLSeconds":21600}}'
  ```
- [ ] **Dev quiet:** `kubectl -n cs2-dev get stpl,sl,gameservers`, set dev templates to `bufferSize: 0`
  and release dev leases; no dev builds (a dev verification pod runs on the same game node and
  takes a slot). Dev and prod share MetalLB pool, game node and Steam key (the memo carries the
  namespace, so each side deletes only its own accounts).
- [ ] **Secrets in OpenBAO**, nothing printed:
  ```sh
  bao kv get -field=token kv/rke2/prod/workloads/konventix/tmt2 >/dev/null && echo tmt2-token ok
  bao kv get -field=secret kv/rke2/prod/workloads/spawnpoint/webhook >/dev/null && echo webhook ok
  bao kv get -field=STEAM_API_KEY kv/rke2/prod/workloads/konventix/social >/dev/null && echo steam-key ok
  kubectl -n spawnpoint get externalsecret                     # all SecretSynced / Ready
  ```
  The TMT2 token is the access token of Konventix in `tmt2` (dev: `.../konventix/tmt2-dev`, pairs with
  `tmt2-dev`); a wrong-instance token gives 401 in TMT2 only when the first match is created.
  Check the exact OpenBAO field names against what Konventix reads.
- [ ] **Steam key and pool:** `kubectl -n cs2 get ssa` shows the pool at its target size, most `Free`,
  none `Failed`; no `SpawnpointSteamAPIErrors`.

### T-2h

- [ ] **Alerts and dashboards:** Grafana folder "Spawnpoint": Overview (controller and api up, no firing
  alerts), Game servers (Ready equals buffer), Logs. `kubectl -n spawnpoint get pods` (controller 1,
  api 2, ui 1). Send a test mail through the alert route if it was changed.
- [ ] **Status page** `https://spawnpoint.cloud.sxcs.de` is green on the desk screen; it needs the
  internal DNS override `spawnpoint.cloud.sxcs.de` and `spawnpoint-api.cloud.sxcs.de` -> 10.97.142.200
  (like `tmt.cloud.sxcs.de`). From the LAN: `curl -sI https://spawnpoint.cloud.sxcs.de | head -1`,
  `curl -s https://spawnpoint.cloud.sxcs.de/api/ui/summary | head -c 300`.
- [ ] **Buffer:** `bufferSize` = the matches that start in the first 15 minutes, capped by node
  capacity minus the verification slot (1.1). Servers need 40-60 s each, so raise it 10 minutes ahead:
  ```sh
  kubectl -n cs2 patch stpl cs2-competitive --type merge -p '{"spec":{"bufferSize":4}}'
  kubectl -n cs2 get stpl cs2-competitive -o jsonpath='{.status.readyReplicas}/{.spec.bufferSize}{"\n"}'
  ```
- [ ] **Konventix connection test:** with an operator Authentik client (scopes `spawnpoint:leases`,
  `spawnpoint:credentials`) from the Konventix side or a LAN machine:
  ```sh
  API=https://spawnpoint-api.cloud.sxcs.de/v1
  curl -s -H "Authorization: Bearer $TOKEN" $API/templates | head -c 400
  curl -s -X POST -H "Authorization: Bearer $TOKEN" -H "Idempotency-Key: lan-smoke-$(date +%s)" \
    -H 'Content-Type: application/json' -d '{"template":"cs2-competitive","ttlSeconds":900}' $API/leases
  ```
  The webhook arrives in Konventix (`lease.ready`, check its log); then release the lease
  (`DELETE $API/leases/<id>`).
- [ ] **Test match end to end**, with Konventix creating the TMT2 match (not by hand), two admins in a
  client: lease -> `lease.ready` -> credentials -> TMT2 match (`matchEndAction: NONE`) -> both players
  `connect <ip>:27015` -> play a round -> `MATCH_END` -> lease `Released` -> server replaced and the
  buffer refilled. Use `tmt.cloud.sxcs.de` (prod). Verify the same game build is shown on the server and
  on the clients.
- [ ] **Dev vs prod:** the test match used `spawnpoint-api` and `tmt` (prod), not the `-dev` hosts, and
  Konventix's token and webhook URL point at prod.
- [ ] Write down the commands for 3.x on a card at the desk, and who has `kubectl` access to `cs2`
  and an operator token with `spawnpoint:builds`.

## 3. During the event

### 3.1 What to watch

| Where | What |
| --- | --- |
| Status page (desk screen) | Light, Ready and Allocated per template, MetalLB addresses in use (warns at 90 %), Steam pool, builds, webhook give-ups |
| Grafana > Spawnpoint > Overview | Firing alerts, leases by phase, allocation latency, installed vs newest build, webhook failures |
| Grafana > Spawnpoint > Game servers | Pods not running, CPU against limit and CFS throttling, restarts |
| Alert mail | See operations.md |
| Terminal (one pane open) | `watch -n5 'kubectl -n cs2 get serverleases,gameservers,gamebuilds,servertemplates'` |

Useful one-liners:

```sh
kubectl -n cs2 get sl --sort-by=.metadata.creationTimestamp          # leases, phase and reason in conditions
kubectl -n cs2 get gameservers -l konventix.match-id=4711             # one match (lease labels sit on the GameServer)
kubectl -n cs2 get gameservers -L spawnpoint.sxcs.de/lease,spawnpoint.sxcs.de/gamebuild
kubectl -n cs2 get ssa                                                # Steam pool
kubectl -n cs2 get pods --field-selector status.phase=Pending
kubectl -n cs2 get events --sort-by=.lastTimestamp | tail -30
```

### 3.2 Between rounds: buffer

Raise `bufferSize` for the next round, 10 minutes before it starts, and lower it afterwards so idle
servers do not hold CPU, IPs and tokens:

```sh
kubectl -n cs2 patch stpl cs2-competitive --type merge -p '{"spec":{"bufferSize":8}}'   # round start
kubectl -n cs2 patch stpl cs2-competitive --type merge -p '{"spec":{"bufferSize":2}}'   # afterwards
```

`bufferSize` is capped by `fleetMaxReplicas`; the nodes cap the real number (1.1). Alert
SpawnpointAllocationSlow and SpawnpointNoReadyServers mean the buffer was too small or the node full.

**A floor instead of a buffer** (`minReplicas`, spec §6.2): `bufferSize` keeps that many idle servers
*on top of* the allocated ones, so once a round has taken them all, the autoscaler starts the same
number again. For a round of N matches, start N servers ahead and add only one per lease beyond them:

```sh
kubectl -n cs2 patch stpl cs2-wingman --type merge -p '{"spec":{"minReplicas":6,"bufferSize":1}}'   # round start
kubectl -n cs2 patch stpl cs2-wingman --type merge -p '{"spec":{"minReplicas":0}}'                  # afterwards
```

Agones then holds `max(minReplicas, allocated + bufferSize)` servers, at most `maxReplicas`.
`minReplicas` must be at least `bufferSize` (the CRD refuses it otherwise); `maxReplicas` and the GSLT
pool grow to it if `fleetMaxReplicas` is smaller.

### 3.3 A Valve update arrives

What happens (spec §6.3, §6.4, §8):

1. The version watcher (CronJob `spawnpoint-version-watcher`, every 5 min, namespace `spawnpoint`)
   sees a new Steam build ID and creates `GameBuild cs2-<buildid>`.
2. The build job runs on a **non-game node** (never on `rke2-agent-gs-1`): anonymous steamcmd delta
   fails with `Access Denied`, so it **revalidates** the installed files against the new build:
   about 8 min disk scan, then only the changed chunks (measured 07.10.2026: about 1 GB from Steam
   instead of 61 GB). Only if that is denied too, a full install (about 9 min, 61 GB). The
   `Downloaded` condition names the path (`via Revalidate`). Snapshot about 3 s.
3. Verification: a test pod on the game node (2 CPU / 4 Gi) starts the new build and answers RCON.
   **It needs a free slot** (1.1), otherwise it stays `Pending` and times out after 15 min.
   Expect the whole chain in about 12-15 min with a free slot.
4. With `buildPolicy: manual` the template keeps its active build. Players on the old build stay
   connected to Allocated servers, and new leases still get old-build servers. The Allocated servers
   are never touched by a build change; they run until released or expired.
5. Alert SpawnpointBuildDrift fires after `buildDriftFor` (60 min default) while the template runs an
   older build than the newest GameBuild; with `manual` it is a reminder, not an error.
6. Within `controller.steamVersionCheck.interval` (10 min) the controller asks Steam whether the
   active build is still accepted: the status page shows a banner "Steam version: <template> serves
   <build> (Steam requires version X, this build reports Y)", and after 30 min
   SpawnpointTemplateBuildOutdated fires. No new GameBuild at all means the watcher is not running:
   banner "Version watcher", SpawnpointVersionWatcherStale; create the GameBuild by hand
   ([operations.md](operations.md#spawnpointversionwatcherstale)).

**[UNTESTED] Client side:** updated Steam clients may be unable to join old-build servers, and players
who already updated cannot be served until you promote. Whether connected players are dropped when
Valve ships the update is open point 2 of the spec. Plan for it: tell the desk team and the players, and
decide with the tournament director whether to promote straight away or after the current round.

Watch and decide:

```sh
kubectl -n cs2 get gamebuilds --sort-by=.metadata.creationTimestamp          # phase of the new build
kubectl -n cs2 get gb cs2-<buildid> -o jsonpath='{.status.phase} {.status.reportedVersion}{"\n"}'
kubectl -n cs2 describe gb cs2-<buildid>                                     # conditions on Failed
kubectl -n cs2 get pod <build>-verify -o wide                                # Pending = no free slot
```

**Promote only between rounds** (when most servers are free): the template's Fleet spec changes, the
Fleet rolls (`RollingUpdate`, 25 % surge and unavailable) and replaces the **Ready** servers by new
ones; surge servers also need CPU and an IP, so promote when the buffer is small or no round is about
to start. Allocated servers keep running on the old build until their match ends.

```sh
# a) REST (operator client with scope spawnpoint:builds)
curl -s -X POST -H "Authorization: Bearer $TOKEN_BUILDS" -H 'Content-Type: application/json' \
  -d '{"template":"cs2-competitive"}' https://spawnpoint-api.cloud.sxcs.de/v1/builds/cs2-<buildid>/promote
# b) directly on the CR
kubectl -n cs2 patch stpl cs2-competitive --type merge -p '{"spec":{"promotedBuild":"cs2-<buildid>"}}'
# then
kubectl -n cs2 get stpl cs2-competitive -o jsonpath='{.status.activeBuild}{"\n"}'
kubectl -n cs2 get gameservers -L spawnpoint.sxcs.de/gamebuild
```

`promote` answers 409 `build-not-verified` until the build is `Verified` (also for a build the
retention is deleting or whose VolumeSnapshot is missing or not ready), 409 `template-not-manual`
if the template is not `manual`. If the build is `Failed`: SpawnpointBuildFailed; delete the GameBuild
and the watcher recreates it. If the update is mandatory for the matches, keep one server slot free
(`bufferSize` low) so the verification can run.

### 3.4 A server dies mid-match

The lease goes `Ready` -> `Failed` (`Allocated=False`, reason `GameServerLost`) and Konventix gets
`lease.failed`; with a TTL that ran out it is `lease.expired` (the server is deleted at expiry even if
the match is still going). Either way the game server is gone and so are its credentials.

```sh
kubectl -n cs2 get gameservers -l konventix.match-id=<id>       # may already be gone
kubectl -n cs2 get sl -o custom-columns=LEASE:.metadata.name,PHASE:.status.phase,MATCH:.spec.labels.konventix\\.match-id
kubectl -n cs2 get sl <lease> -o jsonpath='{range .status.conditions[*]}{.type}={.status}/{.reason}{"\n"}{end}'
kubectl -n cs2 get events --sort-by=.lastTimestamp | grep -i <gameserver>
kubectl -n cs2 describe pod <gameserver>      # OOMKilled, evicted, node problem
```

- Konventix / TMT2: stop the TMT2 match, take a **new lease** and create the match again, resuming from
  **TMT2's round backups** (`/api/matches/{id}/server/round_backups`, konventix-integration.md 4.6).
  Players reconnect to the new IP (their old address is gone). A new server is immediate from the
  buffer, 40-60 s otherwise.
- One server died: check Game servers dashboard for OOM or CFS throttling; if more die, suspect the node.
- A single `lease.failed` is expected when the buffer is empty at a burst (SpawnpointLeaseFailed).
- Tell the desk which match restarts, and keep the TMT2 backup until the rematch is running.

### 3.5 Pool exhausted

Three different "pools", check which one:

```sh
kubectl -n cs2 get stpl cs2-competitive -o jsonpath='{range .status.conditions[*]}{.type}={.status}/{.reason}: {.message}{"\n"}{end}'
kubectl -n cs2 get pods --field-selector status.phase=Pending          # CPU: nodes are full
kubectl get svc -A -l app.kubernetes.io/component=gameserver-service --no-headers | wc -l   # MetalLB: 41
kubectl -n cs2 get ssa                                                  # GSLT: any Free?
```

- **CPU full** (pods `Pending`, `FailedScheduling`): free servers (release finished matches:
  `kubectl -n cs2 delete sl <lease>`), lower `bufferSize`, delay a round, or add a node (1.4).
- **MetalLB full** (`PoolExhausted=True`, SpawnpointNoReadyServers, status page red): free addresses
  by releasing leases and idle servers of dev; dev must be at `bufferSize: 0`.
- **GSLT pool exhausted** (SpawnpointSteamPoolExhausted, servers stuck in `token-claim`):
  `kubectl -n cs2 get ssa` and the controller log; the pool should have been sized for the peak (1.3).
  Raise `--steam-pool-reserve`/`--steam-pool-min` through the HelmOp. In an emergency: `steamToken:
  disabled` (3.6).
- Leases that wait longer than `allocationDeadlineSeconds` fail (`NoCapacity`); Konventix retries.

### 3.6 Steam outage **[server side tested, clients untested]**

Tested 2026-10-05 in `cs2-dev` with a NetworkPolicy that allowed only `10.0.0.0/8`: a newly
starting server still claims its GSLT (cluster-internal), loads the map and becomes Ready as fast
as usual; CS2 logs `AuthStatus (invalid): Waiting (Waiting for Steam login)` and keeps running;
RCON, TMT2 control and leases work. Whether players can join while Steam is unreachable (their
clients authenticate with Steam too) has not been tested.


Symptoms: SpawnpointSteamAPIErrors, SpawnpointSteamAccountsFailed, servers waiting in `token-claim`,
players report server not found or no connection.

What is known by design (spec §6.5, §19): the pool is created ahead of time with the reserve, a GSLT
stays valid for the whole life of the server, and `token-claim` only needs the Spawnpoint API and a
`Free` account, **not** the Steam Web API. So with a large enough pool new servers still start while
only the Steam **Web API** is down.

What is **not** known: how running servers and newly starting ones with a GSLT behave when Steam's game
backend is unreachable (logon, VAC, server list), and whether clients can join servers **without**
GSLT. The prototype logs "No Steam account token was specified" and enables VAC when it has no token.

Actions:

1. Do not delete or reset accounts. Check `kubectl -n cs2 get ssa` and `kubectl -n cs2 logs deploy/spawnpoint-controller` (`steam` lines).
   Running servers keep running; do not cycle them.
2. If the pool has free accounts, nothing needs doing; leave the buffer as it is.
3. If servers cannot start (`token-claim` stuck, pool empty) or Steam rejects the tokens: set the
   template to `steamToken: disabled` (LAN only, spec §5.1), and tell the players:
   ```sh
   kubectl -n cs2 patch stpl cs2-competitive --type merge -p '{"spec":{"steamToken":"disabled"}}'
   ```
   This changes the Fleet spec (no `token-claim`, `SPAWNPOINT_STEAM_TOKEN` gone) so the **Ready** servers
   are replaced (40-60 s) and Allocated ones are kept. Revert with `steamToken: required` after the outage.
   Whether clients join GSLT-less servers is exactly what is untested: rehearse it in `cs2-dev`.
4. Keep the Steam key out of logs; a 401/403 from Steam means the key in `spawnpoint-steam` is
   invalid (`workloads/konventix/social`), not an outage.

### 3.6a Valve update during a Steam outage

A Valve update during a Steam outage cannot be built (the version watcher and steamcmd need Steam); the
old build stays active, which is the safe state. Nothing to do until Steam is back. The watcher's and
the version check's warnings (status page, SpawnpointVersionWatcherStale) are expected then; the
version check keeps its last answer. For a LAN without internet set
`controller.steamVersionCheck.interval: 0s`.

### 3.7 Renew for overtime

TTL is the total life from `allocatedAt`; at expiry the server is deleted, mid-match too. Konventix
renews on its own (rule of thumb: renew to `now + 1 h` when less than 30 min remain while the match
is live). Check or do it by hand:

```sh
kubectl -n cs2 get sl -o custom-columns=LEASE:.metadata.name,PHASE:.status.phase,MATCH:.spec.labels.konventix\\.match-id,EXPIRES:.status.expiresAt
curl -s -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"ttlSeconds":14400}' https://spawnpoint-api.cloud.sxcs.de/v1/leases/<id>/renew
# or on the CR (value is the new total, it can only grow, at most the template's maxTTLSeconds)
kubectl -n cs2 patch sl <id> --type merge -p '{"spec":{"ttlSeconds":14400}}'
```

`ttlSeconds` above `maxTTLSeconds` is rejected (`422 ttl-exceeds-max`); raise the template's
`maxTTLSeconds` first (2/T-1d). A lease that already expired cannot be renewed (`409 lease-terminal`).

### 3.8 Node failure

All game servers run on `rke2-agent-gs-1` (single node): if it goes down, **every server and every
running match is lost at once**. Leases go `Failed` (`GameServerLost`) after the GameServers disappear
or become unhealthy, Konventix gets `lease.failed` for each. The MetalLB pool is advertised only by that
node (spec §19), so no other node can take over the IPs.

```sh
kubectl get nodes -o wide
kubectl describe node rke2-agent-gs-1 | sed -n '/Conditions/,/Addresses/p'
kubectl -n cs2 get gameservers,pods -o wide
```

- Ask the platform team (Proxmox host `pve-node-107-13`, VM `rke2-agent-gs-1`) for the node first.
  After it returns, Agones recreates the servers through the Fleet; allow the 40-60 s per server and
  the burst of a whole round.
- Mass `lease.failed`: Konventix must resume the matches from TMT2's round backups (3.4).
- The controller, api and ui run on other nodes and are not affected; check SpawnpointNoReadyServers.
- Keep the build job off the game node (the incident of 2026-10-05, a reboot during a build there);
  never add the game server toleration to a build job.

## 4. After the event

- [ ] **Release leftovers:** every lease of the event should be `Released`/`Expired`:
  ```sh
  kubectl -n cs2 get sl --no-headers | awk '$2 !~ /Released|Expired|Failed/'      # check the phase column
  kubectl -n cs2 delete sl <lease>            # one by one; the finalizer removes server and credentials
  kubectl -n cs2 get gameservers              # only the buffer is left
  ```
  Finished leases (`Expired`, `Failed`) are removed 72 h after `finishedAt` (`--lease-retention`);
  `Released` ones disappear with the delete.
- [ ] **Keep the evidence** before it is gone: `kubectl -n cs2 get sl -o yaml > lan-leases.yaml` (no
  credentials in it), Grafana dashboards for the event window, the alert history.
- [ ] **Buffer and TTL back to normal:** `bufferSize` (for example 1-2 or 0 outside events),
  `defaultTTLSeconds`, Fleet cap and GSLT reserve in the HelmOp values; the pool shrinks by itself after
  `--steam-pool-shrink-delay` (1 h). Revert the alert route to the default receiver if it was
  event-specific, and `monitoring.rules.buildDriftFor`.
- [ ] **Switch builds back to automatic:**
  ```sh
  kubectl -n cs2 patch stpl cs2-competitive --type merge -p '{"spec":{"buildPolicy":"auto"}}'
  kubectl -n cs2 get stpl cs2-competitive -o jsonpath='{.status.activeBuild}{"\n"}'
  ```
  `auto` activates the newest `Verified` build immediately and the Fleet rolls the Ready servers, so do it
  when nothing is Allocated. Also set `steamToken: required` if it was disabled.
- [ ] **Retention of old snapshots:** automatic retention is not implemented yet (spec §8). Keep the
  active build and the last 2-3; delete the rest:
  ```sh
  kubectl -n cs2 get volumesnapshot --sort-by=.metadata.creationTimestamp
  kubectl -n cs2 delete volumesnapshot cs2-<old buildid>
  ```
  Deleting a snapshot under mounted clones was checked (spec §8); whether ceph-csi keeps the RBD
  image until the last clone is gone was not.
- [ ] Remove the dev freeze (`cs2-dev` templates back) and give the verification and build capacity back.
- [ ] Notes for the next event: what ran out first, how long a round took to become Ready, which of the
  untested items happened.

## 5. Incident cheat-sheet

Alert runbooks: [operations.md section 4](operations.md#4-alerts).

| Symptom | Check | Fix |
| --- | --- | --- |
| Status page red, no Ready server | `kubectl -n cs2 get stpl cs2-competitive -o yaml` (conditions `Ready`, `BuildSelected`, `PoolExhausted`), Pending pods | CPU full: free servers or add a node; MetalLB: release dev, see 3.5; [SpawnpointNoReadyServers](operations.md#spawnpointnoreadyservers) |
| Lease stays `Allocating`, then `Failed` (`NoCapacity`) | buffer empty? `kubectl -n cs2 get sl`, node allocation (1.1) | Raise `bufferSize` earlier, retry from Konventix; [SpawnpointLeaseFailed](operations.md#spawnpointleasefailed), [SpawnpointAllocationSlow](operations.md#spawnpointallocationslow) |
| Server `Pending` / `FailedScheduling` | `kubectl -n cs2 describe pod`; node allocated resources | Lower `bufferSize` and `fleetMaxReplicas`, add node (1.4) |
| Server stuck in init (`token-claim`) | `kubectl -n cs2 get ssa`; api up? | Pool empty: raise reserve; api down: [SpawnpointAPIDown](operations.md#spawnpointapidown); [SpawnpointSteamPoolExhausted](operations.md#spawnpointsteampoolexhausted) |
| Many `lease.failed` at once | node status (3.8), `GameServerLost` | Platform team, resume from TMT2 backups |
| One match lost its server | lease `Allocated` reason, pod events (3.4) | New lease, TMT2 round backups |
| Server vanished mid-match, lease `Expired` | `status.expiresAt` | TTL too short: raise `maxTTLSeconds`, renew earlier (3.7) |
| Valve update, players cannot join | Status page banner "Steam version"; `kubectl -n cs2 get gb`, active build vs newest | Promote between rounds (3.3); no new build: create it by hand; [SpawnpointTemplateBuildOutdated](operations.md#spawnpointtemplatebuildoutdated), [SpawnpointVersionWatcherStale](operations.md#spawnpointversionwatcherstale), [SpawnpointBuildDrift](operations.md#spawnpointbuilddrift) |
| New build not `Verified` | `kubectl -n cs2 describe gb`; `<build>-verify` Pending | Free a slot; [SpawnpointBuildFailed](operations.md#spawnpointbuildfailed) |
| Build job `Pending` | `kubectl -n cs2 describe pod <build>-build` | Do not add the game server toleration; other nodes need 500m/1Gi |
| Steam errors, accounts `Failed` | `kubectl -n cs2 get ssa`, controller log | 3.6; [SpawnpointSteamAPIErrors](operations.md#spawnpointsteamapierrors), [SpawnpointSteamAccountsFailed](operations.md#spawnpointsteamaccountsfailed) |
| Konventix does not hear about leases | controller log `Webhook delivery failed`; Konventix log | [SpawnpointWebhookFailing](operations.md#spawnpointwebhookfailing), [SpawnpointWebhookGaveUp](operations.md#spawnpointwebhookgaveup); Konventix resyncs with `GET /v1/leases` |
| API 5xx / Konventix cannot lease | `kubectl -n spawnpoint get pods`, api log | [SpawnpointAPIErrors](operations.md#spawnpointapierrors), [SpawnpointAPIDown](operations.md#spawnpointapidown), [SpawnpointAPIReplicaDown](operations.md#spawnpointapireplicadown) |
| Nothing reconciles (no new servers, no cleanup) | `kubectl -n spawnpoint get pods -l app.kubernetes.io/component=controller` | [SpawnpointControllerDown](operations.md#spawnpointcontrollerdown), [SpawnpointReconcileErrors](operations.md#spawnpointreconcileerrors); running matches are not affected |
| Status page unreachable | DNS override to 10.97.142.200, `kubectl -n spawnpoint get pods`, ingress | Use Grafana and `kubectl` meanwhile |
| TMT2 cannot reach the server | lease endpoint, TMT2 pod to `<ip>:27015` | Check the IP in the lease, NetworkPolicy `tmt2` <-> `cs2` (spec §12); never TMT2's own server pool |
| TMT2 match: 401 | token in OpenBAO for the right instance (`tmt2` vs `tmt2-dev`) | Fix Konventix's ExternalSecret / token (2/T-1d) |

### Changes that must go through Git

`kubectl patch` on a `ServerTemplate` is immediate and fine for the event, but if the templates are
rendered from Git (`kubernetes/fleet-workloads`), Fleet reverts a drifted field on its next sync.
Verify once, in a rehearsal, that a patched `buildPolicy` or `bufferSize` stays. Chart values
(`fleetMaxReplicas`, `--steam-pool-*`, `monitoring.*`) always go through the HelmOp, and the change
rolls the controller (a few seconds without reconciles, running matches are not affected).
