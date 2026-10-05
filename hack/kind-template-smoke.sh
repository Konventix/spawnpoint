#!/usr/bin/env bash
# Smoke test for the template controller (spec §6.2, §9, M5) on the kind cluster from
# hack/kind-up.sh (Agones, snapshots, MetalLB pool "gameserver"). Runs the real controller locally,
# like hack/kind-build-smoke.sh, and checks:
#   1. a fake GameBuild goes Pending -> Verified (fake steamcmd, fake CS2 in the test pod),
#   2. a ServerTemplate gets a Fleet on that build's snapshot, its GameServer gets a LoadBalancer
#      Service with an IP from MetalLB, the controller publishes the IP on the GameServer, and the
#      sidecar marks the GameServer Ready after RCON "status" (fake CS2, role fake-cs2), once it
#      stored the RCON password at the api role's internal endpoint (Secret <gameserver>-rcon, owned
#      by the GameServer; the api runs in the cluster, hack/kind-internal-api.sh), and publishes
#      the address; no annotation holds the password,
#   3. a second, newer build makes the controller patch the Fleet, and a new GameServer becomes
#      Ready on a clone of the new snapshot while the old one goes away.
# The local Spawnpoint image (verifier, rcon-init, sidecar, fake CS2) is loaded into kind under a
# unique tag. Cleans up everything it created. Only ever talks to the kind cluster's own kubeconfig.
set -euo pipefail

KUBECTL="${KUBECTL:-kubectl}"
KIND="${KIND:-kind}"
DOCKER="${CONTAINER_TOOL:-docker}"
DISTROLESS_IMAGE="${DISTROLESS_IMAGE:-gcr.io/distroless/static:nonroot}"
KIND_CLUSTER="${KIND_CLUSTER:-spawnpoint-dev}"
NS="${GAMESERVER_NAMESPACE:-cs2}"
BUSYBOX_IMAGE="${BUSYBOX_IMAGE:-busybox:1.37}"
TIMEOUT="${TIMEOUT:-300s}"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export KUBECONFIG="${KIND_KUBECONFIG:-$REPO_ROOT/bin/kind.kubeconfig}"
CTX="kind-${KIND_CLUSTER}"
k() { "$KUBECTL" --context "$CTX" -n "$NS" "$@"; }
# shellcheck source=hack/kind-internal-api.sh
. "$REPO_ROOT/hack/kind-internal-api.sh"

GOLDEN=smoke-template-golden
TPL=smoke-template
BUILD_A="$(date +%s)"
BUILD_B="$((BUILD_A + 1))"
GB_A="cs2-${BUILD_A}"
GB_B="cs2-${BUILD_B}"
WORK="$(mktemp -d)"
LOG="$WORK/controller.log"
CONTROLLER_PID=""
CRDS_EXISTED=true
"$KUBECTL" --context "$CTX" get crd gamebuilds.spawnpoint.sxcs.de servertemplates.spawnpoint.sxcs.de >/dev/null 2>&1 || CRDS_EXISTED=false
IMAGE="spawnpoint:smoke-${BUILD_A}"
ENTRY_CM=spawnpoint-cs2-entry
ENTRY_CM_EXISTED=true
k get configmap "$ENTRY_CM" >/dev/null 2>&1 || ENTRY_CM_EXISTED=false

cleanup() {
  local rc=$?
  set +e
  if [ "$rc" -ne 0 ]; then
    echo "--- state at failure" >&2
    k get servertemplate,gamebuild,fleet,gameserver,svc,pod -o wide >&2
    for gs in $(k get gameservers -l "agones.dev/fleet=$TPL" -o name 2>/dev/null); do
      k describe "$gs" | tail -n 20 >&2
      k logs "${gs#*/}" -c sidecar --tail=20 >&2
    done
  fi
  # The template takes Fleet, autoscaler, GameServers (and their Services) with it while the
  # controller still runs; Agones removes the pods.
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
  if [ "$rc" -ne 0 ] && [ -f "$LOG" ]; then
    echo "--- controller log (tail)" >&2
    tail -n 60 "$LOG" >&2
  fi
  for gb in "$GB_A" "$GB_B"; do
    k delete gamebuild "$gb" --ignore-not-found --wait=true >/dev/null 2>&1
    k delete job "${gb}-build" --ignore-not-found --cascade=foreground --wait=true >/dev/null 2>&1
    k delete pod "${gb}-verify" --ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1
    k delete secret "${gb}-verify" --ignore-not-found >/dev/null 2>&1
    k delete volumesnapshot "$gb" --ignore-not-found --wait=true --timeout=120s >/dev/null 2>&1
  done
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
  crd/servertemplates.spawnpoint.sxcs.de --timeout=60s >/dev/null
"$KUBECTL" --context "$CTX" -n metallb-system get ipaddresspool gameserver >/dev/null 2>&1 ||
  fail "MetalLB address pool 'gameserver' missing, run make kind-up"
others="$(k get gamebuilds,servertemplates -o name)"
[ -z "$others" ] || fail "namespace $NS already has GameBuilds or ServerTemplates, the controller would act on them too: $others"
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
  --leader-elect=false >"$LOG" 2>&1 &
CONTROLLER_PID=$!

new_build() {
  k apply -f - >/dev/null <<EOF
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: GameBuild
metadata: {name: cs2-$1}
spec: {game: cs2, steamAppId: 730, branch: public, buildId: "$1"}
EOF
  k wait --for=jsonpath='{.status.phase}'=Verified "gamebuild/cs2-$1" --timeout="$TIMEOUT" >/dev/null ||
    { k get gamebuild "cs2-$1" -o yaml >&2; fail "GameBuild cs2-$1 did not reach Verified"; }
  echo "GameBuild cs2-$1 Verified"
}

# ready_gameserver <build>: name of a Ready GameServer of the template running <build>.
ready_gameserver() {
  k get gameservers -l "agones.dev/fleet=$TPL,spawnpoint.sxcs.de/gamebuild=cs2-$1" \
    -o jsonpath='{range .items[?(@.status.state=="Ready")]}{.metadata.name}{"\n"}{end}' | head -n1
}
has_ready_gameserver() { [ -n "$(ready_gameserver "$1")" ]; }
no_gameserver_of() { [ -z "$(k get gameservers -l "agones.dev/fleet=$TPL,spawnpoint.sxcs.de/gamebuild=cs2-$1" -o name)" ]; }

# check_gameserver <gs> <build>: Service with IP, annotations, clone of the build's snapshot.
check_gameserver() {
  local gs="$1" build="$2" ip published sdkaddr pw pvc_source
  ip="$(k get svc "$gs" -o jsonpath='{.status.loadBalancer.ingress[0].ip}')"
  [ -n "$ip" ] || fail "service $gs has no IP"
  [ "$(k get svc "$gs" -o jsonpath='{.spec.externalTrafficPolicy}')" = Local ] || fail "service $gs not Local"
  published="$(k get gameserver "$gs" -o jsonpath='{.metadata.annotations.spawnpoint\.sxcs\.de/public-address}')"
  [ "$published" = "$ip" ] || fail "GameServer $gs public-address '$published', service IP '$ip'"
  sdkaddr="$(k get gameserver "$gs" -o jsonpath='{.metadata.annotations.agones\.dev/sdk-public-address}')"
  [ "$sdkaddr" = "$ip:27015" ] || fail "GameServer $gs sdk-public-address '$sdkaddr'"
  pw="$(rcon_secret_password "$gs")"
  [ "${#pw}" = 32 ] || fail "GameServer $gs has no RCON password Secret"
  [ "$(k get secret "$gs-rcon" -o jsonpath='{.immutable}')" = true ] || fail "Secret $gs-rcon not immutable"
  [ "$(k get secret "$gs-rcon" -o jsonpath='{.metadata.ownerReferences[0].kind}/{.metadata.ownerReferences[0].name}')" = "GameServer/$gs" ] ||
    fail "Secret $gs-rcon not owned by GameServer $gs"
  assert_no_password_annotation "$gs" "$pw" || exit 1
  pvc_source="$(k get pvc "${gs}-cs2-data" -o jsonpath='{.spec.dataSource.name}')"
  [ "$pvc_source" = "cs2-$build" ] || fail "GameServer $gs clones '$pvc_source', want cs2-$build"
  echo "GameServer $gs Ready on cs2-$build, service IP $ip"
}

echo "--- GameBuild $GB_A"
new_build "$BUILD_A"

echo "--- ServerTemplate $TPL"
k apply -f - >/dev/null <<EOF
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: ServerTemplate
metadata: {name: ${TPL}}
spec:
  game: cs2
  bufferSize: 1
  resources: {cpu: "1", memory: 128Mi}
  env: {CS2_SERVERNAME: spawnpoint-smoke}
EOF
wait_for "Fleet $TPL" 60 k get fleet "$TPL"
[ "$(k get servertemplate "$TPL" -o jsonpath='{.status.activeBuild}')" = "$GB_A" ] || fail "activeBuild is not $GB_A"
wait_for "Ready GameServer on $GB_A" 300 has_ready_gameserver "$BUILD_A"
GS_A="$(ready_gameserver "$BUILD_A")"
check_gameserver "$GS_A" "$BUILD_A"
wait_for "template status readyReplicas=1" 60 \
  test "$(k get servertemplate "$TPL" -o jsonpath='{.status.readyReplicas}')" = 1

echo "--- GameBuild $GB_B, the fleet follows"
new_build "$BUILD_B"
wait_for "activeBuild $GB_B" 60 \
  test "$(k get servertemplate "$TPL" -o jsonpath='{.status.activeBuild}')" = "$GB_B"
wait_for "Ready GameServer on $GB_B" 300 has_ready_gameserver "$BUILD_B"
check_gameserver "$(ready_gameserver "$BUILD_B")" "$BUILD_B"
wait_for "old GameServer on $GB_A gone" 180 no_gameserver_of "$BUILD_A"
wait_for "RCON Secret of the old GameServer garbage-collected" 60 \
  sh -c "! $KUBECTL --context $CTX -n $NS get secret $GS_A-rcon >/dev/null 2>&1"

k get servertemplate "$TPL" -o jsonpath='{range .status.conditions[*]}{.type}={.status} ({.reason}): {.message}{"\n"}{end}'
for c in Ready BuildSelected; do
  [ "$(k get servertemplate "$TPL" -o jsonpath="{.status.conditions[?(@.type==\"$c\")].status}")" = True ] ||
    fail "condition $c is not True"
done
[ "$(k get servertemplate "$TPL" -o jsonpath='{.status.conditions[?(@.type=="PoolExhausted")].status}')" = False ] ||
  fail "PoolExhausted is not False"
# Idempotency against the real Agones webhooks (defaults must not cause update loops): the fleet
# was updated exactly once (the build switch), Services and the autoscaler never.
fleet_updates="$(grep -cP '\tUpdated Fleet\t' "$LOG" || true)"
[ "$fleet_updates" = 1 ] || fail "fleet updated $fleet_updates times, want 1"
if grep -qP '\tUpdated (Service for GameServer|FleetAutoscaler)\t' "$LOG"; then
  fail "Service or FleetAutoscaler updated without a change"
fi
echo "OK: fleet $TPL followed $GB_A -> $GB_B, GameServers Ready via sidecar with MetalLB IPs"
