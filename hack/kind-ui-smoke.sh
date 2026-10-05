#!/usr/bin/env bash
# Checks the status UI (role ui, docs/ui.md) of the release that `make kind-deploy` installed into
# kind. DEV ONLY, kind only. hack/kind-deploy.sh calls it while its smoke lease is Ready (LEASE set);
# `make kind-ui-smoke` runs it on its own against the installed release.
#   - Deployment spawnpoint-ui ready, /healthz and /readyz through a port-forward to the Service,
#   - every page and /api/ui/summary answer 200 with the security headers (CSP without
#     unsafe-inline, X-Frame-Options DENY, Referrer-Policy no-referrer), static assets load,
#   - read-only: POST/PUT/DELETE answer 405,
#   - the summary sees the controller leader and the ready api; with LEASE the lease is on /leases,
#   - no value of any Secret in either namespace (credentials, webhook HMAC secret, GSLTs) and no
#     RCON password annotation appears on any page,
#   - NetworkPolicy: a pod labelled like RKE2's ingress-nginx in kube-system reaches the page,
#     a pod in default does not (kindnet enforces policies),
#   - no RBAC errors in the ui log.
set -euo pipefail

KUBECTL="${KUBECTL:-kubectl}"
KIND_CLUSTER="${KIND_CLUSTER:-spawnpoint-dev}"
# The game namespace (what the page shows) and the release namespace (where the ui runs).
NS="${GAMESERVER_NAMESPACE:-cs2}"
RNS="${RELEASE_NAMESPACE:-spawnpoint}"
RELEASE="${RELEASE:-spawnpoint}"
UI_PORT="${UI_PORT:-18085}"
LEASE="${LEASE:-}"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export KUBECONFIG="${KIND_KUBECONFIG:-$REPO_ROOT/bin/kind.kubeconfig}"
CTX="kind-${KIND_CLUSTER}"
k() { "$KUBECTL" --context "$CTX" -n "$NS" "$@"; }
r() { "$KUBECTL" --context "$CTX" -n "$RNS" "$@"; }

WORK="$(mktemp -d)"
PF=""
cleanup() {
  local rc=$?
  set +e
  if [ "$rc" -ne 0 ]; then
    echo "--- ui state at failure" >&2
    r get deploy,pods,svc,networkpolicy -l app.kubernetes.io/component=ui -o wide >&2
    r logs deployment/spawnpoint-ui --tail=30 >&2
  fi
  [ -z "$PF" ] || { kill "$PF" 2>/dev/null; wait "$PF" 2>/dev/null; }
  rm -rf "$WORK"
  exit "$rc"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

wait_for() {
  local what="$1" limit="$2"
  shift 2
  local start
  start=$(date +%s)
  until "$@" >/dev/null 2>&1; do
    [ $(($(date +%s) - start)) -lt "$limit" ] || fail "timed out after ${limit}s waiting for $what"
    sleep 2
  done
  echo "$what after $(($(date +%s) - start))s"
}

r get deployment spawnpoint-ui >/dev/null 2>&1 || fail "no Deployment spawnpoint-ui in $RNS: run make kind-deploy (values-dev.yaml enables ui)"
r rollout status deployment/spawnpoint-ui --timeout=120s >/dev/null

echo "--- status UI through a port-forward to Service spawnpoint-ui"
"$KUBECTL" --context "$CTX" -n "$RNS" port-forward svc/spawnpoint-ui "${UI_PORT}:80" >"$WORK/pf.log" 2>&1 &
PF=$!
UI="http://127.0.0.1:${UI_PORT}"
wait_for "ui /readyz" 30 curl -sf "$UI/readyz"
curl -sf "$UI/healthz" >/dev/null || fail "/healthz"

# get <path> <file>: GET with headers into $WORK/<file>.h and body into $WORK/<file>, prints the status.
get() { curl -s -o "$WORK/$2" -D "$WORK/$2.h" -w '%{http_code}' "$UI$1"; }
header() { grep -i "^$1:" "$WORK/$2.h" | head -n1 | cut -d' ' -f2- | tr -d '\r'; }

for page in / /servers /leases /builds /steam /api/ui/summary; do
  f="page$(echo "$page" | tr '/' '_')"
  code="$(get "$page" "$f")"
  [ "$code" = 200 ] || fail "GET $page: $code"
  csp="$(header Content-Security-Policy "$f")"
  case "$csp" in
    "default-src 'self'"*) ;;
    *) fail "GET $page: CSP '$csp'" ;;
  esac
  ! grep -q unsafe-inline <<<"$csp" || fail "GET $page: CSP allows unsafe-inline"
  [ "$(header X-Frame-Options "$f")" = DENY ] || fail "GET $page: X-Frame-Options"
  [ "$(header Referrer-Policy "$f")" = no-referrer ] || fail "GET $page: Referrer-Policy"
done
for asset in /static/style.css /static/app.js /static/light-ok.svg; do
  [ "$(get "$asset" asset)" = 200 ] || fail "GET $asset"
done
for method in POST PUT DELETE; do
  code="$(curl -s -o /dev/null -w '%{http_code}' -X "$method" "$UI/")"
  [ "$code" = 405 ] || fail "$method /: $code, want 405 (read-only)"
done
echo "pages, summary, assets and security headers ok; writes refused"

summary() { curl -sf "$UI/api/ui/summary"; }
check_ok() { summary | jq -e --arg c "$1" '.health.checks[] | select(.name == $c and .status == "ok")' >/dev/null; }
wait_for "summary: controller leader ok" 30 check_ok controller
wait_for "summary: api ok" 30 check_ok api
if [ -n "$LEASE" ]; then
  lease_listed() { curl -sf "$UI/leases?phase=Ready" | grep -q "id=\"$LEASE\""; }
  wait_for "lease $LEASE on /leases?phase=Ready" 30 lease_listed
  summary | jq -e '[.leasesByPhase[] | select(.phase == "Ready")][0].count >= 1' >/dev/null || fail "summary has no Ready lease"
fi
summary | jq -c '{health: .health.status, checks: [.health.checks[] | {(.name): .status}] | add}'

echo "--- no Secret value and no RCON password on any page"
for page in / /servers /leases /builds /steam /api/ui/summary; do
  curl -sf "$UI$page" >>"$WORK/all-pages"
done
secrets=0
while IFS= read -r value; do
  [ "${#value}" -ge 8 ] || continue
  secrets=$((secrets + 1))
  ! grep -qF -- "$value" "$WORK/all-pages" || fail "a Secret value of namespace $NS or $RNS appears on a page"
done < <({ k get secrets -o json; r get secrets -o json; } | jq -r '.items[].data // {} | .[]' |
  while IFS= read -r b64; do printf '%s' "$b64" | base64 -d 2>/dev/null; echo; done)
while IFS= read -r value; do
  [ -z "$value" ] || ! grep -qF -- "$value" "$WORK/all-pages" || fail "an RCON password annotation appears on a page"
done < <(k get gameservers -o json | jq -r '.items[].metadata.annotations["agones.dev/sdk-rcon-password"] // empty')
! grep -q 'agones.dev/sdk-rcon-password' "$WORK/all-pages" || fail "the RCON annotation key appears on a page"
echo "checked $secrets Secret values: none on the pages"

echo "--- NetworkPolicy: only the internal ingress controller reaches the ui"
# probe <namespace> <labels> [attempts]: a busybox pod fetches /healthz. kindnet programs the policy
# for a fresh source pod with a short delay, so the allowed case retries inside the pod.
probe() {
  local ns="$1" labels="$2" attempts="${3:-1}" out
  # Output first, then grep: grep -q closing the pipe would kill kubectl (pipefail).
  out="$("$KUBECTL" --context "$CTX" -n "$ns" run "ui-probe-$(date +%s)-$RANDOM" --rm -i --restart=Never \
    --image="${BUSYBOX_IMAGE:-busybox:1.37}" --labels="$labels" -- sh -c \
    "for i in \$(seq $attempts); do wget -q -T 5 -O- http://spawnpoint-ui.${RNS}.svc.cluster.local/healthz && exit 0; sleep 2; done; exit 1" \
    2>/dev/null || true)"
  grep -q '^ok' <<<"$out"
}
probe kube-system "app.kubernetes.io/name=rke2-ingress-nginx,app.kubernetes.io/component=controller" 6 ||
  fail "ui not reachable from a pod labelled like rke2-ingress-nginx in kube-system"
! probe default "app=ui-probe" || fail "ui reachable from namespace default despite the NetworkPolicy"
! probe kube-system "app=ui-probe" || fail "ui reachable from an unlabelled pod in kube-system"

if r logs deployment/spawnpoint-ui --tail=-1 | grep -iE 'forbidden|cannot (list|watch|get)' | head -n 5 >&2; then
  fail "the ui hit RBAC errors"
fi
echo "OK: status UI in $RNS for game namespace $NS (release $RELEASE): pages, summary, headers, read-only, no secrets, NetworkPolicy"
