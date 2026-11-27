# Security policy

Spawnpoint hands out RCON passwords, holds a Steam Web API key and creates Steam game server login
tokens (GSLTs), so we treat security reports with priority.

## Supported versions

Spawnpoint is pre-1.0. Only the latest release (including release candidates) and `main` receive
security fixes.

## Reporting a vulnerability

**Please do not open a public issue for security problems.**

Report privately through GitHub: **Security → Report a vulnerability** on
<https://github.com/Konventix/spawnpoint/security/advisories/new>. If you cannot use GitHub, write to
[hello@konventix.de](mailto:hello@konventix.de) with "Spawnpoint security" in the subject.

Please include:

- the affected version or commit,
- the component (controller, api, ui, sidecar, token-claim, Helm chart, ...),
- steps to reproduce or a proof of concept,
- the impact you expect (for example: a pod reading another server's GSLT, credentials in a log line).

We aim to acknowledge a report within 5 working days and to agree on a disclosure date with you.
We credit reporters in the advisory unless you prefer otherwise.

## Scope

In scope, among others:

- the REST API (`/v1`) and its OIDC/JWT validation and scope checks,
- the internal endpoints (`/internal/v1/tokens/claim`, `/internal/v1/rcon-password`) and their
  TokenReview-based pod authentication,
- anything that leaks the Steam Web API key, a GSLT, an RCON or server password, or the webhook HMAC
  secret into logs, events, status fields, annotations or the status UI,
- RBAC in the Helm chart that grants more than the generated rules,
- the webhook signature (`X-Spawnpoint-Signature`).

Out of scope: vulnerabilities in CS2 itself, Agones, Kubernetes or the `joedwards32/cs2` image (please
report those upstream), and setups that deliberately disable the documented protections (for example
exposing the status UI or the internal port to the internet).

The security model is described in [docs/architecture.md](docs/architecture.md#security-model).
