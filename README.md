<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo/spawnpoint-horizontal-travertine.svg">
    <img src="docs/assets/logo/spawnpoint-horizontal-ink.svg" alt="Spawnpoint" height="48">
  </picture>
</h1>

[![CI](https://github.com/Konventix/spawnpoint/actions/workflows/ci.yml/badge.svg)](https://github.com/Konventix/spawnpoint/actions/workflows/ci.yml)
[![License: AGPL-3.0-or-later](https://img.shields.io/badge/license-AGPL--3.0--or--later-blue.svg)](LICENSE)
[![Go](https://img.shields.io/github/go-mod/go-version/Konventix/spawnpoint)](go.mod)
[![Agones](https://img.shields.io/badge/Agones-1.61-informational)](https://agones.dev)

**Counter-Strike 2 servers on demand, leased from your own Kubernetes cluster like from a cloud provider.**

Spawnpoint is a Kubernetes operator with a small REST API. A client (tournament software, a match
bot, a script) asks for "a `cs2-competitive` server for two hours". Spawnpoint hands out a warm
server from an [Agones](https://agones.dev) Fleet, gives it a public IP, and reports `IP:port` plus
the RCON password back by webhook. When the match is over, the client releases the lease and the
server is thrown away. Game updates, Steam login tokens and stuck servers are Spawnpoint's problem,
not the client's.

It was built for the [SXLAN](https://sxlan.de) LAN party as the server provider
of [Konventix](https://github.com/Konventix/konventix), and has run the CS2 tournaments there since
autumn 2026. Nothing in the API is specific to Konventix.

> **Status:** 1.0 (CRDs `v1alpha1`, REST contract `api-v0.2.3`). It runs in production at one site
> and has carried a full LAN event. The CRD API version is still `v1alpha1`: a breaking change to it
> comes with a new major version. Read [Limitations](#limitations) before you plan on it.

## What it does

- **Templates instead of images.** A `ServerTemplate` (`cs2-competitive`, `cs2-wingman`, ...) becomes
  an Agones Fleet with a warm buffer of ready servers (`bufferSize`) or a fixed floor
  (`minReplicas`), sized by a FleetAutoscaler.
- **Leases with a lifecycle.** `POST /v1/leases` is asynchronous and idempotent (key = your match
  ID). A lease has a TTL, can be renewed for overtime and ends in `Released`, `Expired` or `Failed`.
  Spawnpoint cleans up servers that nobody released.
- **One download per game update, not one per server.** The ~60 GB of CS2 files live once on a
  golden PVC. Each verified build becomes a `VolumeSnapshot`, and every server boots from a
  copy-on-write clone of it. A new server is ready in about 25 seconds.
- **Automated, verified updates.** A version watcher notices a new Steam build, a steamcmd Job
  updates the golden PVC, a test pod boots the build and checks it over RCON, and only then does the
  Fleet roll. Running matches are never touched. During an event, set `buildPolicy: manual` and
  promote a build between rounds.
- **GSLTs handled for you.** With a Steam Web API key, Spawnpoint creates Game Server Login Tokens
  through `IGameServersService`, keeps a pool and gives every running server its own token. For
  LAN-only operation, tokens can be turned off.
- **A real IP per server.** No hostPorts: each GameServer gets its own `LoadBalancer` Service
  (MetalLB), so every server listens on the standard ports 27015 (game, RCON) and 27020 (CSTV).
- **Ready means playable.** A sidecar marks the server Ready only once RCON answers and the map is
  loaded, not as soon as a port is open.
- **Secrets stay secret.** RCON passwords and GSLTs live only in Kubernetes Secrets, never in
  annotations, status, events or logs. Credential reads are audited, and the Steam key never leaves
  the controller.
- **Made to be operated.** A read-only status page for the event crew, Prometheus metrics, alert
  rules with runbooks, Grafana dashboards, JSON logs.
- **No database.** All state lives in four CRDs, so `kubectl get serverleases` is the admin UI of
  last resort.

## How it works

```mermaid
flowchart LR
  client["Client<br/>(e.g. Konventix)"] -- "REST + OIDC JWT<br/>POST /v1/leases" --> api
  api -- "webhook lease.ready<br/>(HMAC) or SSE" --> client

  subgraph release["release namespace (spawnpoint)"]
    api["api"]
    ctrl["controller"]
    ui["status UI"]
    vw["version watcher<br/>(CronJob)"]
  end

  subgraph game["game namespace (cs2)"]
    crds[("ServerTemplate · ServerLease<br/>GameBuild · SteamServerAccount")]
    fleet["Agones Fleet<br/>+ FleetAutoscaler"]
    gs["GameServer pods<br/>cs2 + sidecar"]
    golden[("golden PVC<br/>→ VolumeSnapshot per build")]
    svc["LoadBalancer Service<br/>per GameServer"]
  end

  api --> crds
  vw -- "new Steam build" --> crds
  ctrl --> crds
  ctrl -- "steamcmd Job, snapshot,<br/>verify pod" --> golden
  ctrl --> fleet --> gs
  golden -. "CoW clone" .-> gs
  ctrl --> svc --> gs
  ctrl -- "GSLTs" --> steam["Steam Web API"]
  players["Players, match system,<br/>CSTV"] -- "27015/udp<br/>27020/udp" --> svc
```

1. **Build:** the version watcher sees a new Steam build ID and creates a `GameBuild`. The controller
   runs steamcmd against the golden PVC (delta first, then revalidate, a full install only as a last
   resort), snapshots it, boots a test server from the snapshot and checks `version` and `status`
   over RCON. The build becomes `Verified`.
2. **Fleet:** each `ServerTemplate` follows its active build. The controller writes the Agones Fleet
   (pod template with the snapshot clone, the patched entrypoint, the sidecar) and a FleetAutoscaler
   for the buffer. It gives every GameServer its own LoadBalancer Service and passes that IP to CS2
   as `+net_public_adr`.
3. **Lease:** `POST /v1/leases` creates a `ServerLease`. The controller allocates a Ready GameServer
   through a `GameServerAllocation`, copies its RCON password into a credentials Secret and moves the
   lease to `Ready`. The client gets a webhook, fetches `GET /v1/leases/{id}/credentials` and hands
   `IP:port` and RCON to its match system (Konventix uses [TMT2](https://github.com/JensForstmann/tmt2)).
4. **End:** `DELETE /v1/leases/{id}` (or TTL expiry) shuts the GameServer down, and the Fleet
   replaces it with a fresh one from the current build.

The full picture, with the reasoning behind each choice, is in
[docs/architecture.md](docs/architecture.md).

## What you need

| | Requirement | Notes |
|---|---|---|
| Cluster | Kubernetes **1.35** | The tested version (envtest and kind). Older versions may work but are untested. |
| Game server orchestration | **Agones 1.61** | Fleets, FleetAutoscalers, `GameServerAllocation` through the Kubernetes API. The allocator service is not needed. The game namespace must be listed in Agones' `gameservers.namespaces`. |
| Storage | a CSI driver **with VolumeSnapshot support** + external-snapshotter | Production: Ceph RBD (ceph-csi 3.17). kind: csi-hostpath. Golden PVC ≈ 2× the install size (200 Gi). Clones must be copy-on-write to be cheap. |
| Network | a **LoadBalancer** implementation that handles **UDP** | Production: MetalLB with a dedicated address pool. One IP per concurrent server. |
| Nodes | x86-64 **with AVX** for CS2, labelled and tainted `sxcs.de/workload=gameserver` | The label key is fixed for now. Whole CPUs (Guaranteed QoS) recommended. |
| Auth | an **OIDC provider** that issues client-credentials JWTs with a `scope` claim | Any OIDC provider works (Authentik, Keycloak, ...). Scopes `spawnpoint:leases`, `spawnpoint:credentials`, `spawnpoint:builds`. |
| Steam | a dedicated Steam account + **Web API key** (optional) | For the GSLT pool. Without one, run templates with `steamToken: disabled` (LAN mode). |
| Egress | Steam CDN and `api.steampowered.com` | steamcmd downloads, version checks, GSLT management. |
| Registry | a way to pull the Spawnpoint image | Published at `ghcr.io/konventix/spawnpoint` (see [Container image and chart](#container-image-and-chart)); a private mirror works too. |
| Optional | VictoriaMetrics operator, grafana-operator, an Ingress controller or Gateway API | Monitoring, the status page and the API from outside the cluster. |

Details, sizing and how to check each item: [docs/requirements.md](docs/requirements.md).

## Try it locally (kind)

You need Go (the toolchain in `go.mod` is fetched automatically), Docker, `helm` and `kubectl`. All
other tools are installed into `bin/` at pinned versions on first use; nothing touches `~/.kube`.

```sh
make kind-up       # kind cluster: Agones 1.61, csi-hostpath + snapshots, MetalLB, a tainted game node
make kind-deploy   # build the image, install the chart, run build -> template -> lease end to end
make kind-ui-smoke # check the status page of that release
make kind-undeploy
make kind-down
```

`kind-deploy` uses a fake steamcmd and a fake CS2 server that speaks RCON, so it neither downloads
60 GB nor needs a Steam key. Everything else is real: controller, API, Agones allocation, snapshots,
clones, LoadBalancer IPs, webhooks and credentials.

## Install on a real cluster

[docs/installation.md](docs/installation.md) walks through it: choose the image, prepare
namespaces, nodes, storage and the address pool, create the OIDC client and secrets, install
`charts/spawnpoint` with Helm, then create your first template and lease.

A lease from the client's side:

```sh
TOKEN=$(curl -s -u "$CLIENT_ID:$CLIENT_SECRET" -d grant_type=client_credentials \
  -d scope="spawnpoint:leases spawnpoint:credentials" "$OIDC_TOKEN_URL" | jq -r .access_token)

curl -s -H "Authorization: Bearer $TOKEN" -H "Idempotency-Key: match-4711" \
  -H 'Content-Type: application/json' \
  -d '{"template":"cs2-competitive","ttlSeconds":7200,"labels":{"match-id":"4711"}}' \
  https://spawnpoint.example.org/v1/leases
# 202 Accepted, {"id":"lease-…","phase":"Pending",…}; wait for the lease.ready webhook, then
curl -s -H "Authorization: Bearer $TOKEN" https://spawnpoint.example.org/v1/leases/lease-…/credentials
```

The client guide ([docs/konventix-integration.md](docs/konventix-integration.md), written for
Konventix, valid for any client) covers webhooks, SSE, renew, resync after an outage and errors. The
contract is [api/openapi/spawnpoint.yaml](api/openapi/spawnpoint.yaml).

## Container image and chart

The release workflow ([`.github/workflows/release.yml`](.github/workflows/release.yml)) publishes

| Artefact | Reference | Tags |
|---|---|---|
| Container image (one image, all roles) | `ghcr.io/konventix/spawnpoint` | `edge` and `sha-<short>` for every push to `main`; `X.Y.Z` (and `latest` for final releases) for every `vX.Y.Z` tag |
| Helm chart (OCI) | `oci://ghcr.io/konventix/charts/spawnpoint` | `X.Y.Z` of the release tag, its default image is the same version |

Every published version is on the [Releases](https://github.com/Konventix/spawnpoint/releases) page,
with its image digest and chart reference. The tags up to `v0.1.0-rc.12` and `api-v0.2.*` predate
the AGPL relicensing and the Go module rename and have no GHCR image or chart: the installation docs
apply to `main` (image `edge`) and to the versions listed there.
[docs/installation.md](docs/installation.md#1-get-the-image-and-the-chart) has the details.

## Documentation

| Document | What it covers |
|---|---|
| [docs/architecture.md](docs/architecture.md) | how Spawnpoint works and why it is built this way |
| [docs/requirements.md](docs/requirements.md) | what your cluster needs, with sizing |
| [docs/installation.md](docs/installation.md) | installing the Helm chart on your cluster |
| [docs/konventix-integration.md](docs/konventix-integration.md) | writing a client against the REST API |
| [docs/operations.md](docs/operations.md) | metrics, alerts with runbooks, dashboards, logs |
| [docs/ui.md](docs/ui.md) | the read-only status page |
| [docs/deployment.md](docs/deployment.md) | chart internals (RBAC, NetworkPolicies, CRD ownership) and a GitOps deployment example |
| [docs/lan-runbook.md](docs/lan-runbook.md) | an event runbook from a LAN party deployment: capacity, checklists, incidents |
| [Spawnpoint_SPEC.md](Spawnpoint_SPEC.md) | the full design specification (German), the source of truth for behaviour |

## Limitations

- **CS2 only.** The CRDs say `game: cs2`, and the pod layout, RCON readiness and entrypoint patch
  are written for the [`joedwards32/cs2`](https://github.com/joedwards32/CS2) image. The model
  (template, build, lease) is generic, but other games need code.
- **One cluster, one operator.** No multi-tenancy, quotas or multi-cluster placement.
- **Two names are fixed and historical:** the game node label and taint `sxcs.de/workload=gameserver`
  and the API group `spawnpoint.sxcs.de`. They predate the public release and existing clusters
  depend on them. Storage classes, snapshot class, address pool and images are configurable.
- **Releases are young.** The container image and the Helm chart are published to GHCR for every
  release since the public move (`v0.1.0-rc.13` on); `v1.0.0` is the first final release. `edge` is
  built from `main`. See below.
- **The design spec is in German.** The English docs cover what you need to run and integrate it.

## Contributing

Issues and pull requests are welcome. Please read [CONTRIBUTING.md](CONTRIBUTING.md) first: local
setup, the rules the code follows, and the CLA. Report security problems privately as described in
[SECURITY.md](SECURITY.md). Everyone taking part follows the [Code of Conduct](CODE_OF_CONDUCT.md).

## License

Copyright © 2026 Markus Kohn (<hello@konventix.de>). Licensed under the GNU Affero General Public License, version 3 or
later; see [LICENSE](LICENSE).

The AGPL allows any use, including commercial use. If you run a modified Spawnpoint as a network
service, you must offer its source code to the users of that service. As with Konventix, the
copyright is held solely by the author, which keeps dual licensing possible; for that reason
external contributions require a CLA.

The Spawnpoint name and logo (`docs/assets/logo/`) are brand identifiers of the project and are not
licensed under the AGPL: use them unmodified to refer to Spawnpoint, not as the identity of a fork.

Counter-Strike and Steam are trademarks of Valve Corporation. Spawnpoint is not affiliated with Valve
or with the Agones project.
