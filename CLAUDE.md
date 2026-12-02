# Spawnpoint

Spawnpoint leases CS2 game servers on Agones. The working guide for contributors and coding agents
(layout, generated files, commands, conventions) is [`AGENTS.md`](AGENTS.md); the behaviour is
specified in [`Spawnpoint_SPEC.md`](Spawnpoint_SPEC.md) (German) and `api/openapi/`.

Short version: run `make test` and `make lint` before reporting success, never hand-edit generated
files (`make manifests generate generate-api`), work only against the kind cluster (`make kind-up`),
and keep the API group `spawnpoint.sxcs.de` and the node label `sxcs.de/workload` unchanged.
