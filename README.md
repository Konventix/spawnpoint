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

M0 (scaffold, CI, kind setup). No APIs yet; see spec §14 for the milestone plan.
