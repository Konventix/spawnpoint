# Requirements

What a cluster needs before Spawnpoint can run on it, why each piece is needed, and how to check
it. The versions are the ones Spawnpoint is built and tested against: the Go modules, envtest, the
kind setup in `hack/kind-up.sh` and the production cluster. Newer patch releases are fine; other
minor versions are untested.

| Component | Tested with | Required? |
|---|---|---|
| Kubernetes | 1.35 (a production cluster and kind locally) | yes |
| Agones | 1.61.0 | yes |
| CSI driver with snapshots | ceph-csi-rbd 3.17.1 (production deployment), csi-hostpath (kind) | yes |
| external-snapshotter (CRDs + snapshot-controller) | v8.5 | yes |
| LoadBalancer implementation | MetalLB 0.16 (L2) | yes |
| OIDC provider | Authentik (any provider that issues client-credentials JWTs) | yes, for the REST API |
| Steam account with Web API key | | only for public servers (GSLTs) |
| Ingress controller or Gateway API | ingress-nginx | only to reach the API or status page from outside the cluster |
| VictoriaMetrics operator, grafana-operator | | only for `monitoring.enabled` |

## Kubernetes

- Version 1.35. The CRDs use CEL validation (`x-kubernetes-validations`, including transition rules
  such as "TTL may only grow"), which needs a recent API server.
- **Helm 3** to install the chart. The chart renders the CRDs from templates (not from `crds/`), so
  `helm upgrade` updates them. Exactly one release per cluster installs them (`crds.install: true`).
- Recommended on game server nodes: kubelet `cpu-manager-policy=static` with
  `full-pcpus-only=true`, and on dual-socket machines `topology-manager-policy=single-numa-node`.
  Templates request whole CPUs with requests equal to limits (Guaranteed QoS), and the static CPU
  manager turns that into dedicated cores. Without it the servers still run, just with more
  scheduling jitter.

## Agones

Spawnpoint creates Agones `Fleet`s and `FleetAutoscaler`s and allocates with `GameServerAllocation`
through the Kubernetes API (`allocation.agones.dev/v1`). Install Agones 1.61 with its Helm chart and
check:

- **The game namespace is managed by Agones:** add it to `gameservers.namespaces`. Agones then
  creates the `agones-sdk` ServiceAccount there, which the game server pods use (chart value
  `api.internal.gameServerServiceAccount`).
- **The Agones allocator service is not needed** and Spawnpoint does not use it.
- **For Guaranteed QoS on the whole pod,** the Agones SDK sidecar needs requests equal to limits:
  `agones.image.sdk.cpuRequest`/`cpuLimit`/`memoryRequest`/`memoryLimit` in the Agones values (for
  example 50m and 64Mi each).

```sh
kubectl get crd fleets.agones.dev fleetautoscalers.autoscaling.agones.dev gameserverallocations.allocation.agones.dev
kubectl -n cs2 get serviceaccount agones-sdk
```

## Storage: snapshots and cheap clones

Spawnpoint keeps the game files once on a golden PVC, snapshots it per build, and gives every server
a clone of that snapshot ([architecture](architecture.md#game-files-golden-pvc-snapshots-clones)).
You need:

- A **CSI driver that supports VolumeSnapshots and creating volumes from snapshots**, with
  copy-on-write clones. Ceph RBD is the production choice: a clone binds instantly and is thin. A
  driver that copies the full 60 to 70 GB for every clone technically works, but servers then take
  minutes to start and use a lot of space.
- The **snapshot CRDs and the snapshot-controller** from
  [external-snapshotter](https://github.com/kubernetes-csi/external-snapshotter) (v8).
- Three classes (names are chart values):

  | Purpose | Chart value | Production | Notes |
  |---|---|---|---|
  | golden PVC | `controller.goldenPVC.storageClass` | `block-retain` | `reclaimPolicy: Retain`, so an uninstall never loses the install |
  | snapshots | `controller.volumeSnapshotClass` | `block-snap` | `deletionPolicy: Delete`, so build retention frees space |
  | clones (servers, verification pod) | `controller.fleetStorageClass`, `controller.verifyStorageClass` | `block` | same driver as the snapshot class |

- **Size:** the golden PVC needs at least twice the install size, because a full reinstall
  reserves the whole download up front. 200 Gi in production, with the install at about 69 GB. Each
  clone requests the snapshot's `restoreSize` (200 Gi) but stays thin. Check that your storage
  backend can provision that many logical volumes for the server count you plan.
- **Mode:** RWO is enough. Only the build Job mounts the golden PVC, and it can run on any node
  where the volume can attach (by default it avoids the game server nodes).

```sh
kubectl get volumesnapshotclass
kubectl get storageclass
kubectl get crd volumesnapshots.snapshot.storage.k8s.io
```

## Network: one LoadBalancer IP per server

Every game server gets its own `Service` of type `LoadBalancer` with `externalTrafficPolicy: Local`
and the fixed ports `27015/UDP`, `27015/TCP` (RCON) and `27020/UDP` (CSTV)
([architecture](architecture.md#networking-one-ip-per-server)). You need:

- A **LoadBalancer implementation that handles UDP** and assigns addresses that players, your match
  system and CSTV relays can reach. MetalLB is what Spawnpoint is built and tested with. The
  controller sets `metallb.io/address-pool: <controller.metallbAddressPool>` (default `gameserver`)
  on every Service. Other implementations ignore that annotation; they should work if they handle
  UDP and `externalTrafficPolicy: Local`, but nobody has tested one.
- An **address pool sized for the peak number of servers.** Every GameServer holds one IP for its
  whole life, Ready (idle buffer) or Allocated. Set `controller.fleetMaxReplicas` to at most the pool
  size, or the last servers wait for an address and the template reports `PoolExhausted`.
- With MetalLB in **L2 mode** and `externalTrafficPolicy: Local`, the address is announced from the
  node that runs the pod, so the L2 advertisement must cover the game server nodes and the right
  interface.
- **Reachability:** players and CSTV need UDP 27015/27020; the match system needs TCP 27015 (RCON)
  to the servers, and the servers must reach its log endpoint if it uses `logaddress_add_http` (TMT2
  does). The chart creates no NetworkPolicy in the game namespace.

## Game server nodes

- **x86-64 with AVX.** The CS2 dedicated server does not start on CPUs without AVX (older Xeons of
  the Westmere/Nehalem era, for example). If your nodes are VMs, pass the host CPU type through
  (Proxmox: CPU type `host`).
- **Label and taint**, both with the fixed key `sxcs.de/workload`:

  ```sh
  kubectl label node <node> sxcs.de/workload=gameserver
  kubectl taint node <node> sxcs.de/workload=gameserver:NoSchedule
  ```

  The Fleet pods and the verification pod select and tolerate exactly this. (The key is not
  configurable yet.) For heterogeneous nodes, templates can additionally select
  `spawnpoint.sxcs.de/cpu-class=<value>` with `spec.cpuClass`.

### Sizing

Per game server pod with the template defaults (`resources: {cpu: "2", memory: 4Gi}`):

| Container | CPU | Memory |
|---|---|---|
| `cs2` | template `resources` | template `resources` |
| `sidecar` | 100m | 64 Mi |
| `agones-sdk` (added by Agones) | as set in the Agones values, e.g. 50m | e.g. 64 Mi |

Measured on CS2 1.41.8 ([lan-runbook.md](lan-runbook.md#12a-measured-load-2026-10-05-cs2-dev-cs2-14188-game-node-1)):
an idle server with the map loaded uses about 0.07 cores and 800 MiB, a server with 9 bots about
0.14 cores (peak 0.18) and 850 MiB. 2 CPU / 4 Gi is generous. 1 CPU with 2 to 3 Gi per server is a
common choice once you have measured your own matches with real players. Leave room for one
verification pod (2 CPU / 4 Gi by default) on a game server node, or a new build cannot be verified
while all slots are taken.

## Authentication (OIDC)

The REST API accepts bearer JWTs from exactly one issuer:

- an OAuth2/OIDC provider with a **discovery document** (`<issuer>/.well-known/openid-configuration`)
  and a JWKS;
- the **client-credentials** flow for machine clients;
- access tokens as **JWTs** whose `aud` contains the configured audience (`api.oidc.audience`) and
  whose **`scope` claim** is a space-separated list including the scopes the client needs:

  | Scope | Grants |
  |---|---|
  | `spawnpoint:leases` | templates, capacity, builds (read); create, read, renew, release leases; SSE |
  | `spawnpoint:credentials` | `GET /v1/leases/{id}/credentials` |
  | `spawnpoint:builds` | `POST /v1/builds/{name}/promote` |

Authentik is what Spawnpoint is tested with (an OAuth2 provider per Spawnpoint instance, scope mappings
for the three scopes). Other providers such as Keycloak or Zitadel should work if their access tokens carry
the `scope` claim in that form; that is untested.

## Steam

- **Egress** from the cluster to the Steam CDN (steamcmd downloads, about 61 GB for a first install,
  about 1 GB for a typical update) and to `api.steampowered.com` (version check, GSLTs).
- **For public servers:** a dedicated Steam account (not a personal one: no restrictions, phone
  number set, CS2 in the library) and its **Web API key**. Spawnpoint creates and deletes game
  server accounts with it; Valve allows at most 1000 per Steam account. Put the key into a Secret in
  the release namespace (`controller.steam.existingSecret`).
- **For a LAN without public servers:** no key needed. Set `controller.steamToken: disabled` (or
  `steamToken: disabled` per template), and servers start without a GSLT.
- **Offline LAN:** with no internet at all, also turn off the version watcher
  (`versionWatcher.enabled: false`) and the version check (`controller.steamVersionCheck.interval:
  0s`), and bring the golden PVC up to date before the event.

## Images and registry

- The **Spawnpoint image** is published at `ghcr.io/konventix/spawnpoint` (`edge` follows `main`,
  `X.Y.Z` per release, see [installation.md](installation.md#1-get-the-image-and-the-chart)); the
  cluster needs egress to it, or you mirror it or build your own
  (`make docker-build docker-push IMG=<registry>/spawnpoint:<tag>`). If the registry is private, the
  pull secret must exist **under the same name in both namespaces**, because the controller starts
  pods with the Spawnpoint image (sidecar, verification pod) in the game namespace.
- The **CS2 image** is [`joedwards32/cs2`](https://hub.docker.com/r/joedwards32/cs2), pinned by digest
  in `images.cs2`. Spawnpoint replaces its `entry.sh` with an embedded, patched copy
  (`internal/controller/assets/cs2-entry.sh`) that has to match the pinned image. Change the digest
  only together with that script.

## Monitoring (optional)

`monitoring.enabled: true` renders:

- `VMServiceScrape`s and a `VMRule` for the
  [VictoriaMetrics operator](https://docs.victoriametrics.com/operator/). With Prometheus instead,
  scrape the Services `spawnpoint-controller-metrics` and `spawnpoint-api` (`/metrics`) yourself and
  port the rules from `charts/spawnpoint/templates/monitoring/vmrule.yaml`;
- `GrafanaDashboard`s for the [grafana-operator](https://grafana.github.io/grafana-operator/), with
  VictoriaMetrics and VictoriaLogs data sources. The JSON is in `charts/spawnpoint/files/dashboards/`
  if you import dashboards by hand.

The golden-PVC-full alert uses `kubelet_volume_stats_*`, and the game server dashboard uses
cAdvisor metrics. Both must be scraped by your stack.

## Exposure (optional)

The API is a ClusterIP Service. Clients outside the cluster need an Ingress (`api.ingress.*`) or a
Gateway API route (`api.gateway.*`). The chart routes only `/v1` there. The status page
(`ui.enabled`) has no login of its own: put it behind an internal-only Ingress, a VPN or an
authenticating proxy.
