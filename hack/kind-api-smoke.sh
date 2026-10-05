#!/usr/bin/env bash
# Smoke test for the REST API, auth, webhooks and SSE (spec §7, M7) on the kind cluster from
# hack/kind-up.sh. Builds on hack/kind-lease-smoke.sh: runs the real controller and the api role
# locally against kind, plus two DEV-ONLY helpers from hack/apismoke: a fake OIDC issuer that mints
# tokens with scopes, and a webhook receiver that verifies the HMAC signature (and fails the first
# delivery on purpose, so the retry is exercised). Flow:
#   1. GameBuild (fake steamcmd) -> Verified -> webhook build.verified (after one failed attempt),
#      ServerTemplate -> Ready GameServer (fake CS2 + sidecar, MetalLB IP; the sidecar stores its
#      RCON password at a second api instance IN the cluster, hack/kind-internal-api.sh, because
#      the internal endpoints need the pods' projected tokens and a Service),
#   2. auth: 401 without token, 403 for credentials without spawnpoint:credentials,
#   3. POST /v1/leases (202, replay 200, other body 422) -> webhook lease.ready -> GET (endpoint)
#      -> credentials (equal to the lease's Secret, Cache-Control no-store) -> renew -> list by label,
#   4. DELETE (202) -> webhook lease.released -> GET 404, DELETE 204,
#   5. the SSE stream saw lease.ready and lease.released with the webhook's event ids, and no
#      credentials ended up in any log.
# Cleans up everything it created. Only ever talks to the kind cluster's own kubeconfig.
set -euo pipefail

KUBECTL="${KUBECTL:-kubectl}"
KIND="${KIND:-kind}"
DOCKER="${CONTAINER_TOOL:-docker}"
DISTROLESS_IMAGE="${DISTROLESS_IMAGE:-gcr.io/distroless/static:nonroot}"
KIND_CLUSTER="${KIND_CLUSTER:-spawnpoint-dev}"
NS="${GAMESERVER_NAMESPACE:-cs2}"
BUSYBOX_IMAGE="${BUSYBOX_IMAGE:-busybox:1.37}"
TIMEOUT="${TIMEOUT:-300s}"
API_ADDR="${API_ADDR:-127.0.0.1:18080}"
ISSUER_ADDR="${ISSUER_ADDR:-127.0.0.1:18090}"
RECEIVER_ADDR="${RECEIVER_ADDR:-127.0.0.1:18091}"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export KUBECONFIG="${KIND_KUBECONFIG:-$REPO_ROOT/bin/kind.kubeconfig}"
CTX="kind-${KIND_CLUSTER}"
k() { "$KUBECTL" --context "$CTX" -n "$NS" "$@"; }
# shellcheck source=hack/kind-internal-api.sh
. "$REPO_ROOT/hack/kind-internal-api.sh"

GOLDEN=smoke-api-golden
TPL=smoke-api
BUILD="$(date +%s)"
GB="cs2-${BUILD}"
KEY="smoke-api-${BUILD}"
API="http://${API_ADDR}"
ISSUER="http://${ISSUER_ADDR}"
WORK="$(mktemp -d)"
CONTROLLER_LOG="$WORK/controller.log"
API_LOG="$WORK/api.log"
EVENTS="$WORK/events.jsonl"
SSE="$WORK/sse.txt"
PIDS=()
CRDS_EXISTED=true
"$KUBECTL" --context "$CTX" get crd gamebuilds.spawnpoint.sxcs.de servertemplates.spawnpoint.sxcs.de \
  serverleases.spawnpoint.sxcs.de >/dev/null 2>&1 || CRDS_EXISTED=false
IMAGE="spawnpoint:smoke-${BUILD}"
ENTRY_CM=spawnpoint-cs2-entry
ENTRY_CM_EXISTED=true
k get configmap "$ENTRY_CM" >/dev/null 2>&1 || ENTRY_CM_EXISTED=false
LEASE=""

cleanup() {
  local rc=$?
  set +e
  if [ "$rc" -ne 0 ]; then
    echo "--- state at failure" >&2
    k get serverlease,servertemplate,gamebuild,fleet,gameserver,svc,secret -o wide >&2
  fi
  # Leases first, while the controller runs: its finalizer releases the GameServers.
  [ -z "$LEASE" ] || k delete serverlease "$LEASE" --ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1
  k delete servertemplate "$TPL" --ignore-not-found --wait=true >/dev/null 2>&1
  k wait --for=delete fleet/"$TPL" --timeout=60s >/dev/null 2>&1
  k delete gameservers -l "agones.dev/fleet=$TPL" --ignore-not-found --wait=true --timeout=120s >/dev/null 2>&1
  k wait --for=delete pod -l "spawnpoint.sxcs.de/template=$TPL" --timeout=120s >/dev/null 2>&1
  for pid in "${PIDS[@]}"; do
    kill "$pid" 2>/dev/null
    wait "$pid" 2>/dev/null
  done
  if [ "$rc" -ne 0 ]; then
    echo "--- in-cluster api (tail)" >&2
    internal_api_logs 40 >&2
  fi
  internal_api_down
  if [ -n "$LEASE" ]; then
    k patch serverlease "$LEASE" --type=merge -p '{"metadata":{"finalizers":null}}' >/dev/null 2>&1
    k delete secret "${LEASE}-credentials" --ignore-not-found >/dev/null 2>&1
  fi
  if [ "$rc" -ne 0 ]; then
    for f in "$CONTROLLER_LOG" "$API_LOG" "$WORK/receiver.log" "$WORK/issuer.log"; do
      [ -f "$f" ] && { echo "--- $(basename "$f") (tail)" >&2; tail -n 40 "$f" >&2; }
    done
    [ -f "$EVENTS" ] && { echo "--- webhook events" >&2; cat "$EVENTS" >&2; }
  fi
  k delete gamebuild "$GB" --ignore-not-found --wait=true >/dev/null 2>&1
  k delete job "${GB}-build" --ignore-not-found --cascade=foreground --wait=true >/dev/null 2>&1
  k delete pod "${GB}-verify" --ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1
  k delete secret "${GB}-verify" --ignore-not-found >/dev/null 2>&1
  k delete volumesnapshot "$GB" --ignore-not-found --wait=true --timeout=120s >/dev/null 2>&1
  [ "$ENTRY_CM_EXISTED" = true ] || k delete configmap "$ENTRY_CM" --ignore-not-found >/dev/null 2>&1
  "$DOCKER" rmi "$IMAGE" >/dev/null 2>&1
  local pv
  pv="$(k get pvc "$GOLDEN" -o jsonpath='{.spec.volumeName}' 2>/dev/null)"
  k delete pvc "$GOLDEN" --ignore-not-found --wait=true --timeout=120s >/dev/null 2>&1
  [ -z "$pv" ] || "$KUBECTL" --context "$CTX" delete pv "$pv" --ignore-not-found >/dev/null 2>&1
  if [ "$CRDS_EXISTED" = false ]; then
    "$KUBECTL" --context "$CTX" delete -f "$REPO_ROOT/config/crd/bases/" --ignore-not-found >/dev/null 2>&1
  fi
  rm -rf "$WORK"
  exit "$rc"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# wait_for <description> <timeout seconds> <command...>: retries the command every 2s.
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

# token <scopes>: a bearer token from the fake issuer.
token() { curl -sf "$ISSUER/token?scope=$(printf '%s' "$1" | jq -sRr @uri)" | jq -r .access_token; }

# call <method> <path> <token> [body] [extra curl args...]: writes the body to $WORK/body and the
# headers to $WORK/headers, prints the status code.
call() {
  local method="$1" path="$2" tok="$3" body="${4:-}"
  shift 4 || shift $#
  local args=(-s -o "$WORK/body" -D "$WORK/headers" -w '%{http_code}' -X "$method" "$API$path")
  [ -z "$tok" ] || args+=(-H "Authorization: Bearer $tok")
  [ -z "$body" ] || args+=(-H 'Content-Type: application/json' --data "$body")
  curl "${args[@]}" "$@"
}
expect_status() {
  local want="$1" got="$2" what="$3"
  [ "$got" = "$want" ] || fail "$what: status $got, want $want: $(cat "$WORK/body")"
}
body() { jq -r "$1" "$WORK/body"; }
header() { grep -i "^$1:" "$WORK/headers" | head -n1 | cut -d' ' -f2- | tr -d '\r'; }
webhook_event() { [ -f "$EVENTS" ] && jq -e --arg t "$1" --arg s "$2" 'select(.type == $t and (.lease == $s or .build == $s))' "$EVENTS" >/dev/null; }

echo "--- CRDs, MetalLB pool and golden PVC"
"$KUBECTL" --context "$CTX" apply --server-side -f "$REPO_ROOT/config/crd/bases/" >/dev/null
"$KUBECTL" --context "$CTX" wait --for=condition=Established crd/gamebuilds.spawnpoint.sxcs.de \
  crd/servertemplates.spawnpoint.sxcs.de crd/serverleases.spawnpoint.sxcs.de --timeout=60s >/dev/null
"$KUBECTL" --context "$CTX" -n metallb-system get ipaddresspool gameserver >/dev/null 2>&1 ||
  fail "MetalLB address pool 'gameserver' missing, run make kind-up"
others="$(k get gamebuilds,servertemplates,serverleases -o name)"
[ -z "$others" ] || fail "namespace $NS already has GameBuilds, ServerTemplates or ServerLeases, the controller would act on them too: $others"
k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: ${GOLDEN}}
spec: {accessModes: [ReadWriteOnce], storageClassName: ceph-rbd-retain, resources: {requests: {storage: 1Gi}}}
EOF

# Stands in for steamcmd: writes an app manifest with the requested buildid onto the golden PVC.
FAKE_DOWNLOAD="$(cat <<'EOF'
mkdir -p "$SPAWNPOINT_INSTALL_DIR/steamapps"
printf '"AppState"\n{\n\t"appid"\t\t"%s"\n\t"buildid"\t\t"%s"\n}\n' "$SPAWNPOINT_APP_ID" "$SPAWNPOINT_BUILD_ID" \
  > "$SPAWNPOINT_INSTALL_DIR/steamapps/appmanifest_${SPAWNPOINT_APP_ID}.acf"
echo "fake download of buildid $SPAWNPOINT_BUILD_ID done"
EOF
)"

echo "--- Spawnpoint image $IMAGE, loaded into kind; dev helpers"
(cd "$REPO_ROOT" && CGO_ENABLED=0 go build -o "$WORK/manager" ./cmd && CGO_ENABLED=0 go build -o "$WORK/apismoke" ./hack/apismoke)
"$DOCKER" build -q -t "$IMAGE" -f - "$WORK" >/dev/null <<EOF
FROM ${DISTROLESS_IMAGE}
COPY manager /manager
COPY apismoke /apismoke
USER 65532:65532
ENTRYPOINT ["/manager"]
EOF
"$KIND" load docker-image "$IMAGE" --name "$KIND_CLUSTER" >/dev/null

echo "--- api role in the cluster for the internal endpoints (RCON passwords of the sidecars)"
internal_api_up "$IMAGE" || fail "api Deployment not ready"

echo "--- fake OIDC issuer at $ISSUER, webhook receiver at http://$RECEIVER_ADDR (fails the first delivery)"
head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' >"$WORK/webhook-secret"
"$WORK/apismoke" fake-issuer --listen "$ISSUER_ADDR" >"$WORK/issuer.log" 2>&1 &
PIDS+=($!)
"$WORK/apismoke" webhook-receiver --listen "$RECEIVER_ADDR" --secret-file "$WORK/webhook-secret" --out "$EVENTS" \
  --fail-first 1 >"$WORK/receiver.log" 2>&1 &
PIDS+=($!)
wait_for "fake issuer" 20 curl -sf "$ISSUER/.well-known/openid-configuration"

echo "--- controller (webhooks to the receiver), log: $CONTROLLER_LOG"
"$WORK/manager" \
  --namespace="$NS" \
  --golden-pvc="$GOLDEN" \
  --steamcmd-image="$BUSYBOX_IMAGE" \
  --build-download-script="$FAKE_DOWNLOAD" \
  --build-tolerations=sxcs.de/workload=gameserver:NoSchedule \
  --spawnpoint-image="$IMAGE" \
  --verify-fake-server \
  --verify-cpu=100m \
  --verify-memory=64Mi \
  --verify-timeout=5m \
  --fleet-fake-server \
  --steam-token=disabled \
  --internal-api-url="$INTERNAL_API_URL" \
  --service-ip-timeout=60s \
  --metrics-bind-address=0 \
  --health-probe-bind-address=0 \
  --webhook-url="http://$RECEIVER_ADDR/spawnpoint" \
  --webhook-secret-file="$WORK/webhook-secret" \
  --leader-elect=false >"$CONTROLLER_LOG" 2>&1 &
PIDS+=($!)

echo "--- api (role api), log: $API_LOG"
"$WORK/manager" --role=api \
  --namespace="$NS" \
  --api-bind-address="$API_ADDR" \
  --internal-bind-address= \
  --oidc-issuer-url="$ISSUER" \
  --oidc-audience=spawnpoint >"$API_LOG" 2>&1 &
PIDS+=($!)
wait_for "API ready" 60 curl -sf "$API/readyz"
curl -sf "$API/healthz" >/dev/null || fail "healthz"
curl -sf "$API/metrics" | grep -q spawnpoint_api_requests_total || fail "metrics"

LEASES_TOKEN="$(token 'spawnpoint:leases')"
ALL_TOKEN="$(token 'spawnpoint:leases spawnpoint:credentials spawnpoint:builds')"
curl -sN -H "Authorization: Bearer $LEASES_TOKEN" "$API/v1/events" >"$SSE" 2>/dev/null &
PIDS+=($!)

echo "--- GameBuild $GB -> build.verified, ServerTemplate $TPL"
k apply -f - >/dev/null <<EOF
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: GameBuild
metadata: {name: ${GB}}
spec: {game: cs2, steamAppId: 730, branch: public, buildId: "${BUILD}"}
EOF
k wait --for=jsonpath='{.status.phase}'=Verified "gamebuild/$GB" --timeout="$TIMEOUT" >/dev/null ||
  fail "GameBuild $GB did not reach Verified"
wait_for "webhook build.verified (after a failed first attempt)" 60 webhook_event build.verified "$GB"
[ "$(k get gamebuild "$GB" -o jsonpath='{.status.notifiedPhase}')" = Verified ] || fail "GameBuild notifiedPhase not Verified"
grep -q 'Webhook delivery failed, retrying' "$CONTROLLER_LOG" || fail "the failed first delivery was not retried"
code="$(call GET "/v1/builds/$GB" "$LEASES_TOKEN")"
expect_status 200 "$code" "GET build"
[ "$(body .phase)" = Verified ] || fail "build phase $(body .phase)"
k apply -f - >/dev/null <<EOF
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: ServerTemplate
metadata: {name: ${TPL}}
spec:
  game: cs2
  bufferSize: 1
  defaultTTLSeconds: 600
  maxTTLSeconds: 900
  resources: {cpu: "1", memory: 128Mi}
EOF
ready_servers() { [ "$(call GET "/v1/templates/$TPL" "$LEASES_TOKEN")" = 200 ] && [ "$(body .readyServers)" -ge 1 ]; }
wait_for "template $TPL with a ready server (GET /v1/templates)" 300 ready_servers
[ "$(body .activeBuild)" = "$GB" ] || fail "activeBuild $(body .activeBuild)"

echo "--- auth"
expect_status 401 "$(call GET /v1/templates "")" "no token"
header WWW-Authenticate | grep -q '^Bearer' || fail "no WWW-Authenticate on 401"
expect_status 401 "$(call GET /v1/templates "garbage")" "invalid token"
expect_status 403 "$(call GET /v1/leases/lease-0000000000000000/credentials "$LEASES_TOKEN")" "credentials without scope"
[ "$(body .type)" = https://spawnpoint.sxcs.de/problems/insufficient-scope ] || fail "403 type $(body .type)"

echo "--- POST /v1/leases"
REQ="{\"template\":\"$TPL\",\"ttlSeconds\":600,\"labels\":{\"konventix.match-id\":\"$BUILD\"}}"
code="$(call POST /v1/leases "$LEASES_TOKEN" "$REQ" -H "Idempotency-Key: $KEY")"
expect_status 202 "$code" "create lease"
LEASE="$(body .id)"
[ "$(header Location)" = "/v1/leases/$LEASE" ] || fail "Location $(header Location)"
expect_status 200 "$(call POST /v1/leases "$LEASES_TOKEN" "$REQ" -H "Idempotency-Key: $KEY")" "replay"
expect_status 422 "$(call POST /v1/leases "$LEASES_TOKEN" "{\"template\":\"$TPL\"}" -H "Idempotency-Key: $KEY")" "other body"
[ "$(body .type)" = https://spawnpoint.sxcs.de/problems/idempotency-key-mismatch ] || fail "422 type $(body .type)"
wait_for "webhook lease.ready" 120 webhook_event lease.ready "$LEASE"
code="$(call GET "/v1/leases/$LEASE" "$LEASES_TOKEN")"
expect_status 200 "$code" "GET lease"
[ "$(body .phase)" = Ready ] || fail "lease phase $(body .phase)"
HOST="$(body .endpoint.host)"
GS="$(k get serverlease "$LEASE" -o jsonpath='{.status.gameServerName}')"
[ "$HOST" = "$(k get svc "$GS" -o jsonpath='{.status.loadBalancer.ingress[0].ip}')" ] || fail "endpoint $HOST is not the service IP"
echo "lease $LEASE Ready on $GS at $HOST:$(body .endpoint.port)"

echo "--- credentials"
code="$(call GET "/v1/leases/$LEASE/credentials" "$ALL_TOKEN")"
expect_status 200 "$code" "credentials"
PW="$(body .rconPassword)"
[ "$PW" = "$(k get secret "${LEASE}-credentials" -o jsonpath='{.data.rconPassword}' | base64 -d)" ] ||
  fail "credentials differ from the lease's Secret"
[ "$(header Cache-Control)" = no-store ] || fail "Cache-Control $(header Cache-Control)"
grep -q 'Credentials requested' "$API_LOG" || fail "no audit log line"
[ "$PW" = "$(rcon_secret_password "$GS")" ] || fail "credentials differ from the GameServer's Secret $GS-rcon"
assert_no_password_annotation "$GS" "$PW" || exit 1

echo "--- renew to 900s, 901s is rejected"
allocated="$(date -d "$(k get serverlease "$LEASE" -o jsonpath='{.status.allocatedAt}')" +%s)"
expect_status 200 "$(call POST "/v1/leases/$LEASE/renew" "$LEASES_TOKEN" '{"ttlSeconds":900}')" "renew"
expect_status 422 "$(call POST "/v1/leases/$LEASE/renew" "$LEASES_TOKEN" '{"ttlSeconds":901}')" "renew above max"
expires_is() { [ "$(call GET "/v1/leases/$LEASE" "$LEASES_TOKEN")" = 200 ] && [ "$(date -d "$(body .expiresAt)" +%s)" = "$((allocated + 900))" ]; }
wait_for "expiresAt = allocatedAt + 900s" 30 expires_is

echo "--- list by label"
code="$(call GET "/v1/leases?label=konventix.match-id%3D$BUILD" "$LEASES_TOKEN")"
expect_status 200 "$code" "list"
[ "$(body '.items | length')" = 1 ] && [ "$(body '.items[0].id')" = "$LEASE" ] || fail "list: $(cat "$WORK/body")"

echo "--- DELETE -> lease.released"
expect_status 202 "$(call DELETE "/v1/leases/$LEASE" "$LEASES_TOKEN")" "release"
wait_for "webhook lease.released" 60 webhook_event lease.released "$LEASE"
gone() { [ "$(call GET "/v1/leases/$LEASE" "$LEASES_TOKEN")" = 404 ]; }
wait_for "lease gone (404)" 60 gone
expect_status 204 "$(call DELETE "/v1/leases/$LEASE" "$LEASES_TOKEN")" "release again"
wait_for "GameServer $GS gone" 120 sh -c "! $KUBECTL --context $CTX -n $NS get gameserver $GS >/dev/null 2>&1"

echo "--- SSE and event ids"
for type in lease.ready lease.released; do
  id="$(jq -r --arg t "$type" --arg l "$LEASE" 'select(.type == $t and .lease == $l) | .id' "$EVENTS" | head -n1)"
  [ -n "$id" ] || fail "no webhook $type"
  grep -q "^id: $id\$" "$SSE" || fail "SSE stream lacks $type ($id): $(cat "$SSE")"
  grep -q "^event: $type\$" "$SSE" || fail "SSE stream lacks event: $type"
done
uid_events="$(jq -r --arg l "$LEASE" 'select(.lease == $l) | .id' "$EVENTS" | sort -u | wc -l)"
[ "$uid_events" = 2 ] || fail "expected 2 distinct lease event ids, got $uid_events"

# Credentials never in logs (spec §16 rule 10).
internal_api_logs 100000 >"$WORK/internal-api.log"
for f in "$CONTROLLER_LOG" "$API_LOG" "$WORK/receiver.log" "$WORK/internal-api.log"; do
  ! grep -qF "$PW" "$f" || fail "$(basename "$f") contains the RCON password"
done
if grep 'Reconciler error' "$CONTROLLER_LOG" | grep -q '"controller": "serverlease"'; then
  grep 'Reconciler error' "$CONTROLLER_LOG" | head -n 5 >&2
  fail "lease reconciler returned errors"
fi
echo "OK: REST lease via fake-issuer token -> webhook lease.ready -> credentials -> renew -> list -> release -> lease.released, SSE and build.verified with retry"
