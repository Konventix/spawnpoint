#!/usr/bin/env bash
# Smoke test for the lease controller (spec §6.1, M6) on the kind cluster from hack/kind-up.sh
# (Agones, snapshots, MetalLB pool "gameserver"). Builds on hack/kind-template-smoke.sh: runs the
# real controller locally with the fake CS2 and the sidecar in the fleet, and checks with the real
# Agones GameServerAllocation API (the api role runs in the cluster for its internal endpoints,
# hack/kind-internal-api.sh: the sidecars store their RCON passwords there):
#   1. a ServerLease created with kubectl goes Ready on a Ready GameServer of the template's fleet,
#      with the GameServer's MetalLB IP as endpoint and a credentials Secret whose rconPassword
#      equals the GameServer's Secret <gameserver>-rcon and logs into the server's RCON (a pod with
#      the Spawnpoint image as RCON client); kubectl get gameserver -o yaml shows no password,
#   2. renew (raising spec.ttlSeconds) moves expiresAt to allocatedAt + ttlSeconds,
#   3. a second lease gets another GameServer; deleting the first lease deletes its GameServer and
#      Secret and the fleet replaces the server,
#   4. the second lease (short TTL) expires: Expired, GameServer and Secret gone,
#   5. a lease above maxTTLSeconds and one for a missing template fail at once, and both are deleted
#      by the controller once --lease-retention (here LEASE_RETENTION, 45s) has passed.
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
# TTL of the lease that is left to expire.
SHORT_TTL="${SHORT_TTL:-60}"
# --lease-retention of the controller: finished leases are deleted this long after they ended.
LEASE_RETENTION="${LEASE_RETENTION:-45}"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export KUBECONFIG="${KIND_KUBECONFIG:-$REPO_ROOT/bin/kind.kubeconfig}"
CTX="kind-${KIND_CLUSTER}"
k() { "$KUBECTL" --context "$CTX" -n "$NS" "$@"; }
# shellcheck source=hack/kind-internal-api.sh
. "$REPO_ROOT/hack/kind-internal-api.sh"

GOLDEN=smoke-lease-golden
TPL=smoke-lease
BUILD="$(date +%s)"
GB="cs2-${BUILD}"
LEASE_A=smoke-lease-a
LEASE_B=smoke-lease-b
LEASE_BAD_TTL=smoke-lease-bad-ttl
LEASE_NO_TPL=smoke-lease-no-template
LEASES="$LEASE_A $LEASE_B $LEASE_BAD_TTL $LEASE_NO_TPL"
RCON_POD=smoke-lease-rcon
WORK="$(mktemp -d)"
LOG="$WORK/controller.log"
CONTROLLER_PID=""
CRDS_EXISTED=true
"$KUBECTL" --context "$CTX" get crd gamebuilds.spawnpoint.sxcs.de servertemplates.spawnpoint.sxcs.de \
  serverleases.spawnpoint.sxcs.de >/dev/null 2>&1 || CRDS_EXISTED=false
IMAGE="spawnpoint:smoke-${BUILD}"
ENTRY_CM=spawnpoint-cs2-entry
ENTRY_CM_EXISTED=true
k get configmap "$ENTRY_CM" >/dev/null 2>&1 || ENTRY_CM_EXISTED=false

cleanup() {
  local rc=$?
  set +e
  if [ "$rc" -ne 0 ]; then
    echo "--- state at failure" >&2
    k get serverlease,servertemplate,gamebuild,fleet,gameserver,svc,pod,secret -o wide >&2
    for l in $LEASES; do
      k get serverlease "$l" -o jsonpath='{.metadata.name}: {range .status.conditions[*]}{.type}={.status} ({.reason}): {.message}; {end}{"\n"}' >&2 2>/dev/null
    done
    k logs "$RCON_POD" --tail=20 >&2 2>/dev/null
  fi
  # Leases first, while the controller runs: its finalizer releases the GameServers.
  for l in $LEASES; do k delete serverlease "$l" --ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1; done
  k delete pod "$RCON_POD" --ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1
  k delete servertemplate "$TPL" --ignore-not-found --wait=true >/dev/null 2>&1
  k wait --for=delete fleet/"$TPL" --timeout=60s >/dev/null 2>&1
  k delete gameservers -l "agones.dev/fleet=$TPL" --ignore-not-found --wait=true --timeout=120s >/dev/null 2>&1
  k wait --for=delete pod -l "spawnpoint.sxcs.de/template=$TPL" --timeout=120s >/dev/null 2>&1
  if [ -n "$CONTROLLER_PID" ]; then
    kill "$CONTROLLER_PID" 2>/dev/null
    wait "$CONTROLLER_PID" 2>/dev/null
  fi
  if [ "$rc" -ne 0 ]; then
    echo "--- api (tail)" >&2
    internal_api_logs 40 >&2
  fi
  internal_api_down
  # Without the controller the finalizers would block; drop what is left.
  for l in $LEASES; do
    k patch serverlease "$l" --type=merge -p '{"metadata":{"finalizers":null}}' >/dev/null 2>&1
    k delete secret "${l}-credentials" --ignore-not-found >/dev/null 2>&1
  done
  if [ "$rc" -ne 0 ] && [ -f "$LOG" ]; then
    echo "--- controller log (tail)" >&2
    tail -n 80 "$LOG" >&2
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
  # ceph-rbd-retain keeps the PV after the claim is gone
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

echo "--- Spawnpoint image $IMAGE, loaded into kind"
(cd "$REPO_ROOT" && CGO_ENABLED=0 go build -o "$WORK/manager" ./cmd &&
  CGO_ENABLED=0 go build -o "$WORK/apismoke" ./hack/apismoke)
"$DOCKER" build -q -t "$IMAGE" -f - "$WORK" >/dev/null <<EOF
FROM ${DISTROLESS_IMAGE}
COPY manager /manager
COPY apismoke /apismoke
USER 65532:65532
ENTRYPOINT ["/manager"]
EOF
"$KIND" load docker-image "$IMAGE" --name "$KIND_CLUSTER" >/dev/null

echo "--- api role in the cluster (internal endpoints: the sidecars store their RCON passwords there)"
internal_api_up "$IMAGE" || fail "api Deployment not ready"

echo "--- controller (./cmd, run locally), log: $LOG"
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
  --lease-retention="${LEASE_RETENTION}s" \
  --leader-elect=false >"$LOG" 2>&1 &
CONTROLLER_PID=$!

lease_field() { k get serverlease "$1" -o jsonpath="{$2}"; }
lease_phase_is() { [ "$(lease_field "$1" .status.phase)" = "$2" ]; }
ready_gameservers() {
  k get gameservers -l "agones.dev/fleet=$TPL" \
    -o jsonpath='{range .items[?(@.status.state=="Ready")]}{.metadata.name}{"\n"}{end}'
}
has_ready_gameserver() { [ -n "$(ready_gameservers)" ]; }
gameserver_gone() { ! k get gameserver "$1" >/dev/null 2>&1; }
secret_gone() { ! k get secret "$1" >/dev/null 2>&1; }
lease_gone() { ! k get serverlease "$1" >/dev/null 2>&1; }

# new_lease <name> <ttl> [template]: a lease as a kubectl user would create it.
new_lease() {
  k apply -f - >/dev/null <<EOF
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: ServerLease
metadata: {name: $1}
spec:
  templateRef: ${3:-$TPL}
  idempotencyKey: $1
  ttlSeconds: $2
  allocationDeadlineSeconds: 120
  labels: {konventix.match-id: "$1"}
EOF
}

# check_ready_lease <lease>: endpoint, GameServer labels, Secret; prints the GameServer name.
check_ready_lease() {
  local l="$1" gs host ip secret port tv
  gs="$(lease_field "$l" .status.gameServerName)"
  host="$(lease_field "$l" .status.endpoint.host)"
  port="$(lease_field "$l" .status.endpoint.port)"
  tv="$(lease_field "$l" .status.endpoint.tvPort)"
  secret="$(lease_field "$l" .status.credentialsRef)"
  [ -n "$gs" ] || fail "lease $l has no gameServerName"
  ip="$(k get svc "$gs" -o jsonpath='{.status.loadBalancer.ingress[0].ip}')"
  [ -n "$ip" ] && [ "$host" = "$ip" ] || fail "lease $l endpoint host '$host', service IP of $gs '$ip'"
  [ "$port" = 27015 ] && [ "$tv" = 27020 ] || fail "lease $l ports $port/$tv"
  [ "$(k get gameserver "$gs" -o jsonpath='{.status.state}')" = Allocated ] || fail "GameServer $gs not Allocated"
  [ "$(k get gameserver "$gs" -o jsonpath='{.metadata.labels.spawnpoint\.sxcs\.de/lease}')" = "$l" ] ||
    fail "GameServer $gs lacks the lease label"
  [ "$(k get gameserver "$gs" -o jsonpath='{.metadata.labels.konventix\.match-id}')" = "$l" ] ||
    fail "GameServer $gs lacks spec.labels"
  [ "$(lease_field "$l" .status.build)" = "$GB" ] || fail "lease $l build is not $GB"
  [ "$secret" = "${l}-credentials" ] || fail "lease $l credentialsRef '$secret'"
  [ "$(k get secret "$secret" -o jsonpath='{.immutable}')" = true ] || fail "Secret $secret not immutable"
  [ "$(k get secret "$secret" -o jsonpath='{.metadata.ownerReferences[0].name}')" = "$l" ] ||
    fail "Secret $secret not owned by $l"
  echo "$gs"
}

# check_rcon <lease>: a pod logs into the lease's server with the rconPassword from its Secret and
# runs "version" (the Spawnpoint image in the build-verifier role is the RCON client).
check_rcon() {
  local l="$1" host phase
  host="$(lease_field "$l" .status.endpoint.host)"
  k delete pod "$RCON_POD" --ignore-not-found --wait=true >/dev/null
  k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: ${RCON_POD}}
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  containers:
  - name: rcon
    image: ${IMAGE}
    args: ["--role=build-verifier", "--rcon-address=${host}:27015", "--rcon-timeout=60s"]
    env:
    - name: SPAWNPOINT_RCON_PASSWORD
      valueFrom: {secretKeyRef: {name: ${l}-credentials, key: rconPassword}}
    resources: {requests: {cpu: 50m, memory: 32Mi}, limits: {cpu: 50m, memory: 32Mi}}
EOF
  wait_for "RCON login with the credentials of $l" 120 \
    sh -c "s=\$($KUBECTL --context $CTX -n $NS get pod $RCON_POD -o jsonpath='{.status.phase}'); [ \"\$s\" = Succeeded ] || [ \"\$s\" = Failed ]"
  phase="$(k get pod "$RCON_POD" -o jsonpath='{.status.phase}')"
  [ "$phase" = Succeeded ] || { k logs "$RCON_POD" >&2; fail "RCON login with the credentials of $l failed"; }
  k delete pod "$RCON_POD" --wait=false >/dev/null
}

echo "--- GameBuild $GB and ServerTemplate $TPL"
k apply -f - >/dev/null <<EOF
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: GameBuild
metadata: {name: ${GB}}
spec: {game: cs2, steamAppId: 730, branch: public, buildId: "${BUILD}"}
EOF
k wait --for=jsonpath='{.status.phase}'=Verified "gamebuild/$GB" --timeout="$TIMEOUT" >/dev/null ||
  fail "GameBuild $GB did not reach Verified"
k apply -f - >/dev/null <<EOF
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: ServerTemplate
metadata: {name: ${TPL}}
spec:
  game: cs2
  bufferSize: 1
  defaultTTLSeconds: 60
  maxTTLSeconds: 900
  resources: {cpu: "1", memory: 128Mi}
EOF
wait_for "Ready GameServer in fleet $TPL" 300 has_ready_gameserver

echo "--- lease $LEASE_A"
new_lease "$LEASE_A" 600
wait_for "lease $LEASE_A Ready" 120 lease_phase_is "$LEASE_A" Ready
GS_A="$(check_ready_lease "$LEASE_A")"
echo "lease $LEASE_A on GameServer $GS_A at $(lease_field "$LEASE_A" .status.endpoint.host):27015"
check_rcon "$LEASE_A"
PW_A="$(k get secret "${LEASE_A}-credentials" -o jsonpath='{.data.rconPassword}' | base64 -d)"
[ "$PW_A" = "$(rcon_secret_password "$GS_A")" ] || fail "credentials of $LEASE_A differ from the Secret $GS_A-rcon"
assert_no_password_annotation "$GS_A" "$PW_A" || exit 1
k get events --field-selector "involvedObject.name=$LEASE_A,reason=LeaseReady" -o name | grep -q . ||
  fail "no LeaseReady event for $LEASE_A"

echo "--- renew $LEASE_A to 900s"
allocated="$(date -d "$(lease_field "$LEASE_A" .status.allocatedAt)" +%s)"
k patch serverlease "$LEASE_A" --type=merge -p '{"spec":{"ttlSeconds":900}}' >/dev/null
expires_is() { [ "$(date -d "$(lease_field "$LEASE_A" .status.expiresAt)" +%s)" = "$((allocated + 900))" ]; }
wait_for "expiresAt = allocatedAt + 900s" 30 expires_is
k patch serverlease "$LEASE_A" --type=merge -p '{"spec":{"ttlSeconds":600}}' >/dev/null 2>&1 &&
  fail "shortening ttlSeconds was accepted"

echo "--- lease $LEASE_B (ttl ${SHORT_TTL}s) on the replacement buffer server"
new_lease "$LEASE_B" "$SHORT_TTL"
wait_for "lease $LEASE_B Ready" 300 lease_phase_is "$LEASE_B" Ready
GS_B="$(check_ready_lease "$LEASE_B")"
[ "$GS_B" != "$GS_A" ] || fail "both leases got GameServer $GS_A"
echo "lease $LEASE_B on GameServer $GS_B"
check_rcon "$LEASE_B"
PW_B="$(k get secret "${LEASE_B}-credentials" -o jsonpath='{.data.rconPassword}' | base64 -d)"
[ "$PW_B" = "$(rcon_secret_password "$GS_B")" ] || fail "credentials of $LEASE_B differ from the Secret $GS_B-rcon"
assert_no_password_annotation "$GS_B" "$PW_B" || exit 1

echo "--- release $LEASE_A"
k delete serverlease "$LEASE_A" --wait=true --timeout=60s >/dev/null
wait_for "GameServer $GS_A gone" 120 gameserver_gone "$GS_A"
secret_gone "${LEASE_A}-credentials" || fail "Secret of $LEASE_A still exists"
wait_for "RCON Secret of $GS_A garbage-collected" 60 secret_gone "${GS_A}-rcon"
wait_for "a fresh Ready GameServer in fleet $TPL" 300 has_ready_gameserver

echo "--- lease $LEASE_B expires"
wait_for "lease $LEASE_B Expired" "$((SHORT_TTL + 60))" lease_phase_is "$LEASE_B" Expired
wait_for "GameServer $GS_B gone" 120 gameserver_gone "$GS_B"
secret_gone "${LEASE_B}-credentials" || fail "Secret of $LEASE_B still exists"
[ -z "$(lease_field "$LEASE_B" .status.credentialsRef)" ] || fail "Expired lease $LEASE_B still has a credentialsRef"
[ -n "$(lease_field "$LEASE_B" .status.finishedAt)" ] || fail "Expired lease $LEASE_B has no finishedAt"
k delete serverlease "$LEASE_B" --ignore-not-found --wait=true --timeout=60s >/dev/null
lease_gone "$LEASE_B" || fail "lease $LEASE_B not deleted"

echo "--- leases that cannot be served"
new_lease "$LEASE_BAD_TTL" 901
new_lease "$LEASE_NO_TPL" 600 smoke-lease-missing
wait_for "lease $LEASE_BAD_TTL Failed" 30 lease_phase_is "$LEASE_BAD_TTL" Failed
wait_for "lease $LEASE_NO_TPL Failed" 30 lease_phase_is "$LEASE_NO_TPL" Failed
[ "$(lease_field "$LEASE_BAD_TTL" '.status.conditions[?(@.type=="Ready")].reason')" = TTLExceedsMax ] ||
  fail "lease $LEASE_BAD_TTL did not fail with TTLExceedsMax"
[ "$(lease_field "$LEASE_NO_TPL" '.status.conditions[?(@.type=="Ready")].reason')" = TemplateNotFound ] ||
  fail "lease $LEASE_NO_TPL did not fail with TemplateNotFound"
[ -n "$(lease_field "$LEASE_BAD_TTL" .status.finishedAt)" ] || fail "lease $LEASE_BAD_TTL has no finishedAt"
wait_for "Failed leases deleted after the ${LEASE_RETENTION}s retention" "$((LEASE_RETENTION + 30))" \
  sh -c "! $KUBECTL --context $CTX -n $NS get serverlease $LEASE_BAD_TTL $LEASE_NO_TPL -o name 2>/dev/null | grep -q ."

# Credentials never in the controller log or in events (spec §16 rule 10).
internal_api_logs 100000 >"$WORK/api.log"
grep -q 'RCON password stored' "$WORK/api.log" || fail "no audit line of the RCON passwords in the api log"
for pw in "$PW_A" "$PW_B"; do
  [ "${#pw}" = 32 ] || fail "unexpected RCON password length ${#pw}"
  ! grep -qF "$pw" "$LOG" || fail "controller log contains an RCON password"
  ! k get events -o yaml | grep -qF "$pw" || fail "an event contains an RCON password"
  ! grep -qF "$pw" "$WORK/api.log" || fail "the api log contains an RCON password"
done
if grep 'Reconciler error' "$LOG" | grep -q '"controller": "serverlease"'; then
  grep 'Reconciler error' "$LOG" | grep '"controller": "serverlease"' | head -n 5 >&2
  fail "lease reconciler returned errors"
fi
allocations="$(grep -cP '\tAllocated GameServer\t' "$LOG" || true)"
[ "$allocations" = 2 ] || fail "controller allocated $allocations times, want 2"
echo "OK: leases Ready via GameServerAllocation with MetalLB endpoint and working RCON credentials, renew, release and expiry"
