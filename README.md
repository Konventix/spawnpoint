# Spawnpoint

Leases game servers (initially CS2) to Konventix through a small REST API, on top of Agones in the
SXLAN RKE2 cluster. Konventix sees a provider with leases, TTLs and events; Agones, Ceph snapshots and
Steam GSLTs stay behind it.

- Design and milestones: [`Spawnpoint_SPEC.md`](Spawnpoint_SPEC.md) (German)
- Running it at a LAN event (capacity, checklists, incident cheat-sheet): [`docs/lan-runbook.md`](docs/lan-runbook.md)
- Rules for agentic development: [`CLAUDE.md`](CLAUDE.md), kubebuilder conventions in [`AGENTS.md`](AGENTS.md)

## Development

Requirements: Go (the toolchain pinned in `go.mod` is fetched automatically), Docker, helm, kubectl.
All other tools (controller-gen, envtest, golangci-lint, kind, kubebuilder) are installed into `bin/`
at pinned versions on first use.

```sh
make test       # unit and envtest tests
make lint
make kind-up    # local cluster with Agones 1.61 and snapshot-capable CSI
make kind-smoke  # snapshot clone + Agones GameServer
make test-e2e
make kind-down
```

All cluster targets use `bin/kind.kubeconfig`; nothing touches `~/.kube`.

## Status

Running on the SXLAN RKE2 cluster since 2026-10-05 (release `0.1.0-rc.8`, API contract `api-v0.2.3`):

| Environment | Spawnpoint | Game servers | Status page | API |
|---|---|---|---|---|
| Production | namespace `spawnpoint` | `cs2` | https://spawnpoint.cloud.sxcs.de | https://spawnpoint-api.cloud.sxcs.de |
| Development | namespace `spawnpoint-dev` | `cs2-dev` | https://spawnpoint-dev.cloud.sxcs.de | https://spawnpoint-api-dev.cloud.sxcs.de |

All milestones of spec §14 are implemented; see spec §14 for what is still open before the LAN.
Operations: [`docs/operations.md`](docs/operations.md), event day: [`docs/lan-runbook.md`](docs/lan-runbook.md),
deployment: [`docs/deployment.md`](docs/deployment.md), Konventix: [`docs/konventix-integration.md`](docs/konventix-integration.md).
