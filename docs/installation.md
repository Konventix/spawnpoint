# Installation

Installing Spawnpoint with its Helm chart on your own cluster, from an empty game namespace to the
first lease. Check [requirements.md](requirements.md) first: Agones, snapshot-capable storage, a
LoadBalancer for UDP, labelled game nodes and an OIDC provider must already be in place.

The examples use the namespaces `spawnpoint` (Spawnpoint itself) and `cs2` (game servers), and the
files in [`docs/examples/`](examples/). A GitOps deployment (Rancher Fleet HelmOps, an external
secret store) is described in [deployment.md](deployment.md); it is one way of doing the steps below
with GitOps.

1. [Get the image and the chart](#1-get-the-image-and-the-chart)
2. [Namespaces and Agones](#2-namespaces-and-agones)
3. [Game server nodes](#3-game-server-nodes)
4. [Storage classes](#4-storage-classes)
5. [Address pool](#5-address-pool)
6. [OIDC client](#6-oidc-client)
7. [Secrets](#7-secrets)
8. [Install the chart](#8-install-the-chart)
9. [First build and first template](#9-first-build-and-first-template)
10. [First lease](#10-first-lease)
11. [Running an event](#11-running-an-event)
12. [Upgrades and uninstall](#12-upgrades-and-uninstall)

## 1. Get the image and the chart

The release workflow publishes one container image and the Helm chart to GHCR:

| | Reference | Tags |
|---|---|---|
| Image | `ghcr.io/konventix/spawnpoint` | `edge` and `sha-<short>` (every push to `main`), `X.Y.Z` and, for final releases, `latest` (every `vX.Y.Z` tag) |
| Chart | `oci://ghcr.io/konventix/charts/spawnpoint` | `X.Y.Z` (every `vX.Y.Z` tag) |

**What exists today.** Nothing is published until the workflow has run, and the older tags
(`v0.1.0-rc.*`, `api-v0.2.*`) predate the AGPL relicensing and the module rename: they have no GHCR
image and are not what these docs describe. These instructions apply to `main` (image `edge`, chart
from a checkout) and to the releases made from the next tag on. Until the first such release, install
the chart from a checkout of `main` and use `image.tag: edge`:

```sh
git clone https://github.com/Konventix/spawnpoint && cd spawnpoint
helm upgrade --install spawnpoint charts/spawnpoint -n spawnpoint --set image.tag=edge -f my-values.yaml
```

From the first release on, use the published chart, whose default image is the same version:

```sh
helm upgrade --install spawnpoint oci://ghcr.io/konventix/charts/spawnpoint --version <X.Y.Z> \
  -n spawnpoint -f my-values.yaml
```

Pin by digest for production (`image.digest`), and prefer an exact version over `edge`/`latest`.
If a package is not yet public, `docker pull` and `helm pull` answer with an authentication error;
see the repository's package settings.

**Build it yourself** (a fork, a private registry, or to test a change). The same image runs every
role (controller, api, ui, version watcher) and the containers the controller adds to game server
pods (sidecar, token-claim, rcon-init, verifier):

```sh
make docker-build docker-push IMG=registry.example.org/spawnpoint/spawnpoint:dev
```

then set `image.repository` and `image.tag` (and `imagePullSecrets`) accordingly.

## 2. Namespaces and Agones

```sh
kubectl create namespace spawnpoint
kubectl create namespace cs2
```

Add `cs2` to Agones' `gameservers.namespaces` Helm value and upgrade Agones, so that Agones manages
GameServers there and creates the `agones-sdk` ServiceAccount:

```sh
kubectl -n cs2 get serviceaccount agones-sdk
```

## 3. Game server nodes

CS2 needs a CPU with AVX. Label and taint the nodes that should run game servers (the key is fixed):

```sh
kubectl label node gs-1 sxcs.de/workload=gameserver
kubectl taint node gs-1 sxcs.de/workload=gameserver:NoSchedule
```

Optional but recommended: kubelet `cpu-manager-policy=static` on these nodes (see
[requirements](requirements.md#kubernetes)).

## 4. Storage classes

You need a StorageClass for the golden PVC (ideally `reclaimPolicy: Retain`), one for clones (same
CSI driver) and a VolumeSnapshotClass of that driver. With ceph-csi, for example:

```sh
kubectl get storageclass block block-retain
kubectl get volumesnapshotclass block-snap
```

Other names go into `controller.goldenPVC.storageClass`, `controller.fleetStorageClass`,
`controller.verifyStorageClass` and `controller.volumeSnapshotClass`.

## 5. Address pool

Each game server gets its own LoadBalancer IP. With MetalLB, create a pool that Spawnpoint selects
by name (`controller.metallbAddressPool`, default `gameserver`):

```yaml
apiVersion: metallb.io/v1beta1
kind: IPAddressPool
metadata: {name: gameserver, namespace: metallb-system}
spec:
  addresses: ["192.0.2.110-192.0.2.150"]   # one address per concurrent server
  autoAssign: false                         # only Services that ask for this pool get one
---
apiVersion: metallb.io/v1beta1
kind: L2Advertisement
metadata: {name: gameserver, namespace: metallb-system}
spec:
  ipAddressPools: [gameserver]
  nodeSelectors:                            # externalTrafficPolicy: Local -> announce from game nodes
    - matchLabels: {sxcs.de/workload: gameserver}
```

Set `controller.fleetMaxReplicas` to no more than the pool size (and no more than your nodes can run).

## 6. OIDC client

In your identity provider, create:

- an OAuth2/OIDC application for Spawnpoint whose access tokens are JWTs with the client ID (or
  another value you choose) in `aud`. That value is `api.oidc.audience`, the issuer URL is
  `api.oidc.issuerURL`;
- the scopes `spawnpoint:leases`, `spawnpoint:credentials` and `spawnpoint:builds`, emitted in the
  `scope` claim;
- a confidential client per consumer (your tournament software) with the client-credentials grant
  and the scopes it needs.

With Authentik, the issuer looks like `https://idp.example.org/application/o/spawnpoint/` (with the
trailing slash). The api reads the issuer's discovery document at start and turns ready only once it
has the JWKS.

## 7. Secrets

All Secrets Spawnpoint reads live in the release namespace. Create them from files so the values do
not end up in your shell history.

```sh
# Steam Web API key (only for the GSLT pool; skip it in LAN mode, see below)
kubectl -n spawnpoint create secret generic spawnpoint-steam --from-file=STEAM_API_KEY=./steam-api-key

# Webhook HMAC secret (only if you set controller.webhook.url); give the same value to your client
openssl rand -hex 32 > webhook-secret
kubectl -n spawnpoint create secret generic spawnpoint-webhook --from-file=secret=./webhook-secret

# Pull secret for a private registry: in BOTH namespaces, under the same name
# (config.json as written by `docker login`)
for ns in spawnpoint cs2; do
  kubectl -n "$ns" create secret generic spawnpoint-pull \
    --type=kubernetes.io/dockerconfigjson --from-file=.dockerconfigjson=./config.json
done
```

**LAN mode** (no Steam key, servers without GSLT): set `controller.steamToken: disabled` and keep
`controller.steam.optional: true`.

## 8. Install the chart

Start from [`docs/examples/values.yaml`](examples/values.yaml) and adjust it. The keys that matter
most:

| Key | What |
|---|---|
| `gameNamespace` | `cs2`. Required. Must exist. |
| `image.repository`, `image.tag`, `imagePullSecrets` | default: `ghcr.io/konventix/spawnpoint` at the chart's version. Set them for `edge`, a mirror or your own build (step 1). Leave `image.digest` empty unless you pin it. |
| `crds.install` | `true` for exactly one release per cluster. A second release (e.g. dev next to prod) sets `false`. |
| `controller.goldenPVC.create` | `true` creates `cs2-golden` (200 Gi) in the game namespace; it is kept on uninstall. |
| `controller.goldenPVC.storageClass`, `controller.*StorageClass`, `controller.volumeSnapshotClass` | from step 4. Required, no defaults. |
| `controller.metallbAddressPool`, `controller.fleetMaxReplicas` | from step 5. |
| `controller.steamToken`, `controller.steam.optional` | `required`/`false` with a Steam key, `disabled`/`true` in LAN mode. |
| `controller.webhook.url` | where `lease.*` and `build.*` events go; `""` turns webhooks off. |
| `api.oidc.issuerURL`, `api.oidc.audience` | from step 6. Required. |
| `api.ingress.*` or `api.gateway.*` | to reach `/v1` from outside the cluster. Only `/v1` is routed. |
| `ui.enabled`, `ui.ingress.*` | the status page. It has no login; keep it internal. |
| `networkPolicy.apiFromNamespaces` | namespaces of in-cluster API clients. |
| `networkPolicy.internalIngressFrom` | the pods of your ingress controller (namespace and labels), if you use an Ingress. |
| `monitoring.enabled` | VMServiceScrapes, VMRule and GrafanaDashboards ([operations.md](operations.md)). |

The chart ships no site-specific defaults: Ingress and Gateway are off, there are no hosts or
source-range annotations (set them for your network), the time zone of the status page is UTC, and
the ingress controller selector is the upstream ingress-nginx (namespace `ingress-nginx`).

```sh
helm upgrade --install spawnpoint charts/spawnpoint -n spawnpoint -f my-values.yaml   # or the OCI chart from step 1

kubectl -n spawnpoint get deploy,pods
kubectl -n spawnpoint get lease f059856e.sxcs.de     # held by the controller pod (leader election)
kubectl get crd | grep spawnpoint.sxcs.de
```

`values.schema.json` rejects unknown keys, so a typo fails the render instead of being ignored.

## 9. First build and first template

The version watcher (CronJob, every 5 minutes) creates a `GameBuild` for the current CS2 build. To
start right away:

```sh
kubectl -n spawnpoint create job --from=cronjob/spawnpoint-version-watcher first-build
kubectl -n cs2 get gamebuilds -w
```

The first build is a full install, about 61 GB from the Steam CDN (520 seconds on the measured
reference cluster). It goes `Pending → Downloading → Snapshotting → Verifying → Verified`.
Later updates are deltas or revalidations and download about 1 GB. If a build fails:

```sh
kubectl -n cs2 describe gamebuild cs2-<buildid>       # conditions say which step and why
kubectl -n cs2 logs job/cs2-<buildid>-build           # steamcmd output
```

Once a build is `Verified`, create a template ([`docs/examples/servertemplate.yaml`](examples/servertemplate.yaml)):

```sh
kubectl apply -f docs/examples/servertemplate.yaml
kubectl -n cs2 get stpl,fleet,gameservers
kubectl -n cs2 get svc -l app.kubernetes.io/component=gameserver-service   # one LoadBalancer IP per server
```

The template becomes `Ready` when its Fleet runs the active build; `bufferSize: 2` gives two Ready
servers. A server is `Ready` only after RCON answers and the map is loaded, usually about half a
minute after the pod starts.

## 10. First lease

Without a client, create the lease as a CR ([`docs/examples/serverlease.yaml`](examples/serverlease.yaml)):

```sh
kubectl apply -f docs/examples/serverlease.yaml
kubectl -n cs2 get serverlease lease-smoke-test -w           # Pending -> Allocating -> Ready
kubectl -n cs2 get serverlease lease-smoke-test -o jsonpath='{.status.endpoint}{"\n"}'
kubectl -n cs2 get secret lease-smoke-test-credentials -o jsonpath='{.data.rconPassword}' | base64 -d; echo
```

Connect with a CS2 client (`connect <host>:27015`) or an RCON tool. Release it:

```sh
kubectl -n cs2 delete serverlease lease-smoke-test     # the GameServer goes, the Fleet starts a fresh one
```

Through the REST API, with a token from step 6:

```sh
curl -s -H "Authorization: Bearer $TOKEN" https://spawnpoint.example.org/v1/templates
curl -s -H "Authorization: Bearer $TOKEN" -H "Idempotency-Key: match-4711" \
  -H 'Content-Type: application/json' \
  -d '{"template":"cs2-competitive","ttlSeconds":3600}' https://spawnpoint.example.org/v1/leases
curl -s -H "Authorization: Bearer $TOKEN" https://spawnpoint.example.org/v1/leases/<id>
curl -s -H "Authorization: Bearer $TOKEN" https://spawnpoint.example.org/v1/leases/<id>/credentials
curl -s -X DELETE -H "Authorization: Bearer $TOKEN" https://spawnpoint.example.org/v1/leases/<id>
```

Writing a real client (webhooks, renew, resync, errors) is covered in
[konventix-integration.md](konventix-integration.md).

## 11. Running an event

- Size the event first: servers per node, parallel matches, address pool and GSLT pool. The
  [LAN runbook](lan-runbook.md#1-capacity-planning) shows how this was done for a LAN party.
- Switch templates to `buildPolicy: manual` before the event. New builds are still downloaded and
  verified; you promote one between rounds with `POST /v1/builds/<name>/promote` (scope
  `spawnpoint:builds`) or by setting `spec.promotedBuild` on the template.
- Use `minReplicas` to have servers waiting before a round starts, and set `bufferSize: 0` on
  templates you do not need (fun servers, a dev release) so they do not hold IPs and CPU.
- Watch the status page and the alerts. The runbook has an incident cheat sheet.

## 12. Upgrades and uninstall

- **Upgrade:** `helm upgrade` with the new chart version (its image follows), or with a new
  `image.tag` if you build your own. Read the upgrade notes in [deployment.md](deployment.md#upgrade-notes). A change to
  the pod template (new sidecar flags, a new `entry.sh`) rolls every Fleet once: Ready servers are
  replaced, Allocated servers keep running.
- **CRDs** are rendered from templates, so they are upgraded with the release that installs them
  (`crds.install: true`). They carry `helm.sh/resource-policy: keep`.
- **Uninstall:** `helm uninstall spawnpoint -n spawnpoint` removes Spawnpoint's own objects. The CRDs,
  the CRs and the golden PVC stay on purpose. Delete the templates first if you want the Fleets and
  game servers gone, and delete the `SteamServerAccount`s while the controller still runs if you
  want their Steam accounts deleted too (their finalizer calls Steam; without a controller it never
  finishes).
