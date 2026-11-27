# Konventix integration guide

> **The client guide.** Written for the Konventix `SpawnpointDriver`, but nothing in the API is
> specific to Konventix: any client that acquires, renews and releases leases follows the same flow.
> Other clients can skip the Konventix-only parts (GameOps, the TMT2 `MatchHandler` in section 4.6);
> label keys like `konventix.match-id` are just examples of client labels.

For the Konventix developer who implements `SpawnpointDriver` (the `ServerProvider` of the GameOps
module) and the TMT2 `MatchHandler`. It covers what you need to talk to Spawnpoint; TMT2's own API
is documented separately.

Sources of truth:

- Contract: [`api/openapi/spawnpoint.yaml`](../api/openapi/spawnpoint.yaml) (OpenAPI 3.0.3,
  version `0.2.3`). If this guide and the contract disagree, the contract wins.
- Behaviour (German): [`Spawnpoint_SPEC.md`](../Spawnpoint_SPEC.md), mainly
  [§7 REST-API](../Spawnpoint_SPEC.md#7-rest-api), [§8 updates and event policy](../Spawnpoint_SPEC.md#8-speicher-und-updates-ceph),
  [§11 Konventix](../Spawnpoint_SPEC.md#11-integration-mit-konventix) and
  [§12 security](../Spawnpoint_SPEC.md#12-sicherheit).

You do **not** need [`api/openapi/internal.yaml`](../api/openapi/internal.yaml); it is the
pod-internal token endpoint used by the game servers themselves.

## 1. What Spawnpoint is, from your side

Spawnpoint is a server provider, like a cloud API. You ask for a server of a **template** (for
example `cs2-competitive`) and get a **lease**: one dedicated CS2 server, yours until you release it
or its TTL runs out. Allocation is asynchronous: the lease starts in `Pending` and you are told by
webhook when it is `Ready`. You never see Kubernetes, Agones, pods or volumes.

```
Pending -> Allocating -> Ready -> Released     (you released it)
                     |         \-> Expired      (TTL ran out)
                     \-> Failed                 (no server within allocationDeadlineSeconds)
```

It maps onto `ServerProvider` like this:

| `ServerProvider` | Spawnpoint |
|-|-|
| `acquire(spec): Lease` | `POST /v1/leases`, then wait for `lease.ready` |
| `status(lease)` | `GET /v1/leases/{id}` |
| `release(lease)` | `DELETE /v1/leases/{id}` |

**Status.** The contract is versioned and stable enough to build against; the server is
implemented (REST API, leases, webhooks, token pool) and is being rolled out to the development
environment (game servers in `cs2-dev`, running since 2026-10-05; Spawnpoint itself moves to its
own namespace `spawnpoint-dev`, the base URL stays). Pin the git tag `api-v0.2.3` of this repository
for the contract (no breaking change since 0.2.0: 0.2.1 bounds the webhook retries, section 6; 0.2.2
lists the ingress base URLs, section 3; 0.2.3 adds `413 payload-too-large` for request bodies above
64 KiB and documents short list pages, unpromotable builds and the end of SSE streams) and develop
against a mock (below).
Breaking changes bump the contract version and get a new tag.

## 2. Client, mock and contract tests

Generate the PHP client from the pinned contract, for example with OpenAPI Generator:

```sh
npx @openapitools/openapi-generator-cli generate \
  -i spawnpoint.yaml -g php -o packages/spawnpoint-client \
  --additional-properties=invokerPackage='Konventix\Spawnpoint\Client'
```

Any generator that handles OpenAPI 3.0.3 is fine; a thin hand-written Guzzle client is too, the
API is small.

Run a mock server from the same file with Prism:

```sh
npx @stoplight/prism-cli mock api/openapi/spawnpoint.yaml    # http://localhost:4010
```

The mock returns the examples from the contract and validates your requests against it (send any
`Authorization: Bearer <something>` header; without one it answers `401`, the token itself is not
checked). It picks the lowest success code by default (`200` for `POST /v1/leases`, i.e. the
replay case); force a specific response with the `Prefer` header, e.g. `Prefer: code=202`,
`Prefer: code=409` or `Prefer: code=422`. The mock is stateless, so phases do not advance. Webhooks are not
mocked; post the example in section 6 to your own endpoint.

**Contract tests.** Validate the requests your driver sends and the responses it handles against
`spawnpoint.yaml` in your test suite (for example with `league/openapi-psr7-validator` in PHPUnit),
and run your driver tests against Prism in CI. When you bump the pinned tag, these tests tell you
what changed.

## 3. Authentication

Authentik is the only token issuer. Konventix uses the OIDC **client-credentials** flow against
Authentik's token endpoint and sends the access token as `Authorization: Bearer <token>` on every
`/v1` call. Spawnpoint validates the token locally (signature via Authentik's JWKS, `iss`, `aud`,
`exp`); Authentik never calls Spawnpoint, and Spawnpoint never calls Konventix for auth.

```http
POST https://idp.sxcs.de/application/o/token/
Content-Type: application/x-www-form-urlencoded

grant_type=client_credentials&client_id=uGq5BGQNR6DRejYJo92Sxoz1zeEjW13rA2aqeSML
&username=spawnpoint-konventix&password=<app password token>
&scope=spawnpoint:leases spawnpoint:credentials
```

Authentik setup (done, 2026-10-05):

| | |
|---|---|
| Token endpoint | `https://idp.sxcs.de/application/o/token/` |
| Issuer (`iss`) | `https://idp.sxcs.de/application/o/spawnpoint/` |
| Client id = audience (`aud`) | `uGq5BGQNR6DRejYJo92Sxoz1zeEjW13rA2aqeSML` (not secret) |
| Credential | Authentik service account `spawnpoint-konventix` and its app password token (Authentik ties client credentials to a service account: send `username` + `password` as above) |
| Signing | RS256 |
| Credentials in OpenBAO | `kv/rke2/prod/workloads/konventix/spawnpoint`, fields `client_id`, `username`, `password` — readable by Konventix's ESO identity (`workloads/konventix/*`) |

- Scopes Konventix needs: `spawnpoint:leases` (templates, capacity, builds, all lease operations,
  SSE) and `spawnpoint:credentials` (`GET /v1/leases/{id}/credentials`). Not `spawnpoint:builds`
  (promote is an operator action, see section 10).
- The token's `aud` is the client id above; Spawnpoint rejects tokens for any other audience.
- Cache the token and reuse it until shortly before `expires_in` runs out (e.g. 60 s early), then
  fetch a new one. On a `401` fetch a new token once and retry; a second `401` is a config error.
- `403` with type `.../insufficient-scope` means your token lacks the scope named in the
  `WWW-Authenticate` header. That is a configuration problem, do not retry.

**Base URL** (make it configurable). Konventix reaches Spawnpoint through the internal ingress
(`nginx` on 10.97.142.200, only 10.0.0.0/8 allowed), with TLS:

| Instance | Base URL |
|---|---|
| Production (Spawnpoint in `spawnpoint`, game servers in `cs2`, the LAN) | `https://spawnpoint-api.cloud.sxcs.de` |
| Development (`spawnpoint-dev`, game servers in `cs2-dev`) | `https://spawnpoint-api-dev.cloud.sxcs.de` |
| Local mock (Prism) | `http://localhost:4010` |

Only `/v1/...` is routed through the ingress; authentication is unchanged (Authentik bearer token on
every call). The in-cluster Service (`http://spawnpoint-api.<release namespace>.svc.cluster.local`) is not
for Konventix.

## 4. The match flow

```
Konventix                       Spawnpoint                    TMT2
   | POST /v1/leases  ------------->|                            |
   |<------------ 202 Pending       |                            |
   |<------------ webhook lease.ready                            |
   | GET /v1/leases/{id} ---------->|  (endpoint)                |
   | GET /v1/leases/{id}/credentials>|  (rconPassword)           |
   | create match (ip, port, rconPassword) --------------------->|
   |<------------------------------------------- MATCH_END ------|
   | DELETE /v1/leases/{id} ------->|                            |
   |<------------ 202, later webhook lease.released              |
```

### 4.1 Acquire

`Idempotency-Key` is required; use the Konventix match id (e.g. `konventix-match-4711`). The lease
id is derived from it (`lease-` + first 8 bytes of SHA-256 of the key, hex), so you can compute it
yourself.

```http
POST /v1/leases
Idempotency-Key: konventix-match-4711
Content-Type: application/json

{
  "template": "cs2-competitive",
  "ttlSeconds": 7200,
  "labels": { "konventix.match-id": "4711" }
}
```

```http
HTTP/1.1 202 Accepted
Location: /v1/leases/lease-d74377905d39a64b

{
  "id": "lease-d74377905d39a64b",
  "template": "cs2-competitive",
  "phase": "Pending",
  "labels": { "konventix.match-id": "4711" },
  "ttlSeconds": 7200,
  "createdAt": "2026-10-04T17:59:58Z"
}
```

- `ttlSeconds` is optional (template default otherwise), `allocationDeadlineSeconds` defaults to
  300 (10 to 3600). `placement` must be absent.
- **Retries are safe.** Same key and same body: `200` with the existing lease in whatever phase
  it is now. So on a timeout or 5xx just send the identical request again.
- Same key, different body: `422 idempotency-key-mismatch`. Build the body deterministically from
  the match (same TTL, same labels) so a retry is byte-for-byte equivalent.
- Same key while that lease is being released: `409 lease-releasing`. After the release has
  finished the key is free again and creates a new lease with the same id (its events get new
  event ids, so your dedupe does not swallow them).

### 4.2 Wait for Ready

Wait for the `lease.ready` webhook (section 6); it corresponds to the GameOps event
`ServerAssigned`. Fallbacks: poll `GET /v1/leases/{id}` (every few seconds; allocation typically
takes seconds when a server is ready, longer if one has to start) or watch the SSE stream
`GET /v1/events` (best effort, no replay; not a replacement for webhooks; the stream ends when your
access token expires, reconnect with a fresh one; `503` with `Retry-After` when the replica has no
free stream slot).

```json
{
  "id": "lease-d74377905d39a64b",
  "template": "cs2-competitive",
  "phase": "Ready",
  "build": "cs2-12345678",
  "endpoint": { "host": "10.99.142.111", "port": 27015, "tvPort": 27020 },
  "labels": { "konventix.match-id": "4711" },
  "ttlSeconds": 7200,
  "createdAt": "2026-10-04T17:59:58Z",
  "allocatedAt": "2026-10-04T18:00:00Z",
  "expiresAt": "2026-10-04T20:00:00Z"
}
```

The webhook only carries the lease id and labels, so fetch the lease for `endpoint` and
`expiresAt`.

### 4.3 Credentials

```http
GET /v1/leases/lease-d74377905d39a64b/credentials

HTTP/1.1 200 OK
Cache-Control: no-store

{ "rconPassword": "c2VjcmV0LXJjb24tcGFzc3dvcmQ", "serverPassword": "sxlan-4711" }
```

- Only in phase `Ready`, otherwise `409 lease-not-ready`.
- Every call is audited on the Spawnpoint side. Fetch them when you need them, hand them to TMT2,
  and do not log them, put them in exceptions or job payloads, or persist them longer than the
  match needs. `serverPassword` is an empty string when the server has none.

### 4.4 Create the TMT2 match

Map the lease onto the TMT2 match:

| TMT2 | Spawnpoint |
|-|-|
| `gameServer.ip` | `endpoint.host` |
| `gameServer.port` | `endpoint.port` (27015) |
| `gameServer.rconPassword` | `rconPassword` |

- Players and TMT2 use the same address: a per-server LAN IP with game port 27015 (players
  `connect 10.99.142.111:27015`, plus `password <serverPassword>` if set). CSTV is on `tvPort`
  27020.
- TMT2's log address is already configured per instance (`http://tmt2.tmt2.svc.cluster.local:8080`, dev `tmt2.tmt2-dev`),
  you do not need to set it per match. TMT2 registers it on the server itself via RCON.
- Spawnpoint knows nothing about TMT2 or matches; everything match-specific is your side.

### 4.5 Release

On TMT2 `MATCH_END` (or when a match is cancelled, or a lease becomes `Ready` for a match you no
longer need):

```http
DELETE /v1/leases/lease-d74377905d39a64b
```

- `202` if the lease exists (any phase, also if a release is already running), `204` if it does
  not exist anymore. Both mean "done from your side"; retrying is always safe.
- A lease released from `Pending`, `Allocating` or `Ready` ends in `Released` and emits
  `lease.released`. Releasing an `Expired` or `Failed` lease only removes the record, no event.
  Spawnpoint also removes `Expired` and `Failed` records by itself 72 h after they ended (`404`
  afterwards), so a `404` for a lease you never released is not an error.
- Afterwards `GET` briefly shows the old phase, then `Released`, then `404`.

### 4.6 TMT2 match handling (MatchHandler)

TMT2's own contract is its `backend/swagger.json` (you get it separately); these are the points
where it meets Spawnpoint. Field names below are from `IMatchCreateDto`.

**Where TMT2 runs.** Two instances from `kubernetes/fleet-workloads` (Rancher project TMT2):

| Instance | Namespace | In-cluster | Ingress (10/8 only) |
|---|---|---|---|
| Production | `tmt2` | `http://tmt2.tmt2.svc.cluster.local:8080` | `https://tmt.cloud.sxcs.de` |
| Development (pairs with Spawnpoint dev) | `tmt2-dev` | `http://tmt2.tmt2-dev.svc.cluster.local:8080` | `https://tmt-dev.cloud.sxcs.de` |

Auth is a TMT2 access token as `Authorization: Bearer` (TMT2 keeps its tokens in
`storage/access_tokens.json` on its volume). Konventix gets a dedicated token per instance in
OpenBAO: `kv/rke2/prod/workloads/konventix/tmt2` and `.../konventix/tmt2-dev`, field `token`
(created by the operator, readable by Konventix's ESO identity).

**Creating the match** (`POST /api/matches`):

| TMT2 field | Value |
|-|-|
| `gameServer` | `{ip: endpoint.host, port: endpoint.port, rconPassword: <credentials.rconPassword>}` from the Ready lease (section 4.3). Always pass the server explicitly; do **not** use TMT2's own server pool (`/api/gameservers`) — Spawnpoint owns the servers. |
| `matchEndAction` | **`NONE`**. Not `QUIT_SERVER`: an exiting server process looks like a crash to Agones, the lease would fail with `GameServerLost` (`lease.failed`) instead of being released cleanly. `KICK_ALL` is harmless but unnecessary, the release replaces the server anyway. |
| `tmtLogAddress` | Leave unset: each instance's `TMT_LOG_ADDRESS` (`http://tmt2.tmt2(-dev).svc.cluster.local:8080`) is what the game server pods can reach. |
| `webhookUrl` / `webhookHeaders` | Konventix's endpoint for TMT2 events (separate from Spawnpoint's webhooks), with a header secret of your choice so you can authenticate TMT2. |
| `passthrough` | The Spawnpoint lease id (and/or your match id), so every TMT2 event can be mapped back to the lease without a lookup. |
| `mode` | `SINGLE` for tournament matches. |
| `teamA`, `teamB`, `mapPool`, `electionSteps` | From Competition; no Spawnpoint involvement. |

**Events → lease actions:**

| Event | Action |
|-|-|
| TMT2 `MATCH_END` | `DELETE /v1/leases/{id}` (section 4.5). |
| TMT2 `MATCH_STOP` (match stopped/aborted in TMT2) | Same: release the lease. |
| Spawnpoint `lease.expired` or `lease.failed` while the TMT2 match runs | The server is gone. Stop the TMT2 match, then decide in Competition (new lease + new TMT2 match, possibly from TMT2's round backups via `/api/matches/{id}/server/round_backups`). |
| Match runs longer than planned (overtime, technical pause) | Renew the lease before `expiresAt` (section 5); a simple rule is "renew to `now + 1 h` whenever less than 30 min remain while the match is live". |

**Match chat (lobby).** Chat comes from TMT2, not from Spawnpoint: TMT2 parses the server log of
every match and posts a `CHAT` event to the match's `webhookUrl` (`ChatEvent` in TMT2's
`swagger.json`): `message`, `timestamp`, `matchId`, `matchPassthrough`, `player` (`steamId64`,
`name`; `null` for console/RCON lines), `isTeamChat`, `playerTeam`, `teamString`. To post from the
lobby into the game, call TMT2 `POST /api/matches/{id}/server/rcon` with `["say <text>"]` (players
see TMT2's `[TMT]` prefix).

- Team chat (`isTeamChat: true`) is for that team only; never show it to the other team.
- A lobby message sent via `say` comes back as a `CHAT` event with `player: null`; filter or mark
  it, so it does not appear twice.
- Every chat line is one webhook POST: answer fast, process asynchronously, authenticate TMT2 with
  the header secret set in `webhookHeaders`.

**Order of operations.** Lease `Ready` → credentials → create TMT2 match. Never create the TMT2
match before the lease is Ready: the address and RCON password only exist then. On every exit path
(end, stop, abort, error in Konventix) release the lease; an unreleased lease blocks a server
until its TTL runs out.

**Network.** Today `cs2` has no NetworkPolicies. When they come (Spawnpoint spec §12), they will
allow `konventix` → TMT2 (`:8080`) and TMT2 → `konventix` (your TMT2 webhook); tell the operator
the webhook Service/port so it can be listed.

## 5. TTL and renew

- The TTL is the **total** lifetime counted from `allocatedAt`: `expiresAt = allocatedAt +
  ttlSeconds`. When it runs out the server is deleted, even mid-match (`lease.expired`).
- Defaults and limits come from the template: `GET /v1/templates/{name}` returns
  `defaultTTLSeconds` and `maxTTLSeconds`. Above `maxTTLSeconds`: `422 ttl-exceeds-max` (rejected,
  not capped).
- For long matches renew before `expiresAt`, e.g. when less than 30 minutes remain and the match is
  still running:

```http
POST /v1/leases/lease-d74377905d39a64b/renew
Content-Type: application/json

{ "ttlSeconds": 10800 }
```

- `ttlSeconds` is the new total, not an increment. It can only grow (`422 ttl-decrease`),
  renewing the same value again is a no-op. The `expiresAt` in the response may still be the old
  one for a moment.
- Terminal or releasing lease: `409 lease-terminal`.
- Choose the initial TTL generously (match length plus buffer), the maximum is a hard limit.

## 6. Webhooks

Konventix exposes one HTTP endpoint (in-cluster; you choose the path and tell the Spawnpoint side the full Service URL), Spawnpoint `POST`s every event
there. It is also described as `x-webhooks` in the contract.

```http
POST /<agreed path>
Content-Type: application/json
X-Spawnpoint-Event-Id: evt-4d626fb99c8e25d5
X-Spawnpoint-Signature: sha256=635b6e21cbe98fa77a2d08ca9a5f35f409fdde04a1cf49084e6c6cc429ee0d27

{"id":"evt-4d626fb99c8e25d5","type":"lease.ready","occurredAt":"2026-10-04T18:00:03Z","lease":"lease-d74377905d39a64b","labels":{"konventix.match-id":"4711"}}
```

(The signature above is for exactly this body with the test secret `example-secret`; use it as a
unit test fixture.)

Receiving:

1. Verify the signature over the **raw** body before parsing: `sha256=` + lowercase hex
   HMAC-SHA256 with the shared secret, compared in constant time
   (`hash_equals('sha256='.hash_hmac('sha256', $raw, $secret), $header)`). The secret lives in
   OpenBAO at `kv/rke2/prod/workloads/spawnpoint/webhook`, field `hmac` (readable by Konventix's
   ESO identity; Spawnpoint reads the same path). Invalid signature: `401`, do not process.
2. Deduplicate by `X-Spawnpoint-Event-Id` (same as `id` in the body), e.g. a unique index on a
   processed-events table. Duplicates still get `2xx`.
3. Respond `2xx` fast (well under the 10 s timeout) and process asynchronously (queue a job).

Delivery semantics:

- At least once, retried with exponential backoff (1 s, doubling, at most 5 min apart) on non-2xx,
  timeout or connection error, for up to 1 h (configurable in Spawnpoint) after the phase
  transition. After that the event is given up; if your endpoint was down that long, resync
  (section 7).
- Only for the **current** phase: if a lease moves on before an event was acknowledged, the older
  event is skipped. You can get `lease.expired` or `lease.released` without ever having seen
  `lease.ready`. Treat events as "this lease changed, here is its new phase" and, when in doubt,
  `GET` the lease.
- No ordering across leases. Events never contain credentials.

What to do per event type:

| Event | Meaning | Konventix |
|-|-|-|
| `lease.ready` | Server allocated and playable | GameOps `ServerAssigned`: fetch lease and credentials, create the TMT2 match. If the match is gone meanwhile, release the lease |
| `lease.failed` | No server within `allocationDeadlineSeconds` | Surface it to the organisers; retry later. A replay of the same key returns the `Failed` lease, so `DELETE` it first (wait for `204`/`404`), then `POST` again |
| `lease.expired` | TTL ran out, the server is gone, possibly mid-match | Must be handled: mark the match as interrupted, notify, acquire a new server if needed. Avoid it via renew |
| `lease.released` | Release finished | Mark the server as returned |
| `build.verified`, `build.failed` | A new game build was built and checked | Informational only (for an admin view); no action needed |

## 7. Resync

After a Konventix outage, a webhook endpoint outage or on startup, reconcile your state with
Spawnpoint instead of trusting that you saw every event:

```http
GET /v1/leases?label=konventix.match-id=4711
GET /v1/leases?phase=Allocating&phase=Ready&limit=100
```

```json
{ "items": [ { "id": "lease-d74377905d39a64b", "phase": "Ready", "...": "..." } ], "continue": "eyJ2IjoxfQ" }
```

- `label` is an equality-only label selector (`k=v[,k2=v2]`, all must match); `phase` can be
  repeated. All existing leases are listed, including `Expired` and `Failed` ones.
- Pagination is optional: without `limit` you get everything. With `limit`, pass `continue` back
  unchanged (with the same filters) until the response has none; a page can be shorter than `limit`
  (even empty) and still have `continue`. `410 continue-expired` means start over.
- Reconcile both ways: a lease that is `Ready` but whose match is finished or unknown to you ->
  `DELETE` it; a match that should have a server but whose lease is `Expired`, `Failed` or missing
  -> handle as in section 6.

## 8. Labels

`labels` are free key/value pairs, copied onto the server and echoed in every lease event and in
`GET` responses. Use them for your own correlation, at least `konventix.match-id`; others like
`konventix.tournament-id` are fine.

- Kubernetes label syntax: key optionally `prefix/` + name of at most 63 chars
  (`[A-Za-z0-9._-]`, alphanumeric at both ends), values at most 63 chars of the same set (may be
  empty). At most 32 labels.
- Reserved prefixes (`422 reserved-label`): `spawnpoint.sxcs.de/`, `agones.dev/`,
  `kubernetes.io/`, `k8s.io/` and their subdomains.
- Labels are fixed at creation; they are part of the idempotency check.

## 9. Errors

All errors are `application/problem+json`. Branch on `type`
(`https://spawnpoint.sxcs.de/problems/<name>`), not on `title` or `detail`:

| Status | `type` | Typical cause | Do |
|-|-|-|-|
| 400 | `idempotency-key-missing` | Header missing or malformed | Bug |
| 400 | `invalid-label-selector`, `invalid-continue` | Bad list query | Bug |
| 401 | `about:blank` | Token missing, expired, invalid | Refresh token once, retry |
| 403 | `insufficient-scope` | Token lacks the scope | Config, no retry |
| 404 | `about:blank` | Lease does not exist | For `status`: treat as released |
| 409 | `lease-not-ready` | Credentials before `Ready` | Wait for `lease.ready` |
| 409 | `lease-releasing` | Same key while releasing | Retry after a few seconds |
| 409 | `lease-terminal` | Renew of a finished lease | Stop renewing |
| 410 | `continue-expired` | Old pagination token | Restart the list |
| 413 | `payload-too-large` | Request body above 64 KiB | Bug, no retry |
| 422 | `idempotency-key-mismatch` | Same key, different body | Bug (non-deterministic body or key reuse) |
| 422 | `unknown-template` | Template name wrong | Config |
| 422 | `ttl-exceeds-max`, `ttl-decrease` | TTL outside limits | Clamp to the template |
| 422 | `reserved-label`, `placement-unsupported`, `validation` | Bad body (`invalidParams` lists fields) | Bug |
| 503 | `about:blank` | Spawnpoint cannot reach Kubernetes | Retry after `Retry-After` seconds |

There is no rate limiting (no `429`). Because create (same body), release, renew (same value) and
all reads are idempotent, every call can be retried safely after a timeout or `503`.

## 10. Builds and events

Valve ships CS2 updates without notice, and players with an updated client usually cannot join
servers still running the old build. Spawnpoint builds and verifies new versions automatically.
Outside events, templates switch to a new build automatically; during events they use
`buildPolicy: manual` and an operator activates the build with `POST /v1/builds/{name}/promote`
(scope `spawnpoint:builds`, which Konventix does not get by default). Running matches keep their
server; only free servers are replaced. See [spec §8](../Spawnpoint_SPEC.md#8-speicher-und-updates-ceph).

For Konventix this means: `build.*` events and `GET /v1/builds`, `GET /v1/builds/{name}`,
`GET /v1/templates/{name}` (`activeBuild`) and the lease's `build` field are informational, useful
in an admin view ("new CS2 update verified, not yet active"). If players report they cannot join
after a Valve update, that is the likely cause.

## 11. To agree with the Spawnpoint side

Settled (2026-10-05): Authentik client and scopes (section 3), OpenBAO path of the HMAC secret
(section 6), base URLs (section 3).

Still open:

- The webhook URL (Konventix Service URL and path in namespace `konventix`).
- Whether Konventix wants to set a server password per match (today the server's password is
  only read via `credentials`; there is no request field for it).
- Which labels Konventix sets (beyond `konventix.match-id`) and the Idempotency-Key format
  (proposal: `konventix-match-<match id>`).
- The URL of
  Konventix's TMT2 webhook endpoint (section 4.6).
- Template names and TTLs per match type. Proposal: one template `cs2-competitive` with
  `defaultTTLSeconds` 7200 and `maxTTLSeconds` 21600 (spec §5.1).
