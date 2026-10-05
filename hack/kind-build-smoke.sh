#!/usr/bin/env bash
# Smoke test for the build controller (spec §6.3, M3) on the kind cluster from hack/kind-up.sh:
# runs the real controller locally (go run ./cmd) with a fake download step (busybox writes an app
# manifest with the requested buildid instead of running steamcmd) against a golden PVC created
# here, and checks that a GameBuild reaches Verifying with a ready VolumeSnapshot.
# Cleans up everything it created. Only ever talks to the kind cluster's own kubeconfig.
set -euo pipefail

KUBECTL="${KUBECTL:-kubectl}"
KIND_CLUSTER="${KIND_CLUSTER:-spawnpoint-dev}"
NS="${GAMESERVER_NAMESPACE:-cs2}"
BUSYBOX_IMAGE="${BUSYBOX_IMAGE:-busybox:1.37}"
TIMEOUT="${TIMEOUT:-300s}"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export KUBECONFIG="${KIND_KUBECONFIG:-$REPO_ROOT/bin/kind.kubeconfig}"
CTX="kind-${KIND_CLUSTER}"
k() { "$KUBECTL" --context "$CTX" -n "$NS" "$@"; }

GOLDEN=smoke-build-golden
BUILD_ID="$(date +%s)"
GB="cs2-${BUILD_ID}"
WORK="$(mktemp -d)"
LOG="$WORK/controller.log"
CONTROLLER_PID=""
CRD=gamebuilds.spawnpoint.sxcs.de
CRD_EXISTED=true
"$KUBECTL" --context "$CTX" get crd "$CRD" >/dev/null 2>&1 || CRD_EXISTED=false

cleanup() {
  local rc=$?
  set +e
  if [ -n "$CONTROLLER_PID" ]; then
    kill "$CONTROLLER_PID" 2>/dev/null
    wait "$CONTROLLER_PID" 2>/dev/null
  fi
  if [ "$rc" -ne 0 ] && [ -f "$LOG" ]; then
    echo "--- controller log (tail)" >&2
    tail -n 40 "$LOG" >&2
  fi
  # The Job goes with the GameBuild (owner reference); the snapshot has none on purpose.
  k delete gamebuild "$GB" --ignore-not-found --wait=true >/dev/null 2>&1
  k delete job "${GB}-build" --ignore-not-found --cascade=foreground --wait=true >/dev/null 2>&1
  k delete volumesnapshot "$GB" --ignore-not-found --wait=true --timeout=120s >/dev/null
  local pv
  pv="$(k get pvc "$GOLDEN" -o jsonpath='{.spec.volumeName}' 2>/dev/null)"
  k delete pvc "$GOLDEN" --ignore-not-found --wait=true --timeout=120s >/dev/null
  # ceph-rbd-retain keeps the PV after the claim is gone
  [ -z "$pv" ] || "$KUBECTL" --context "$CTX" delete pv "$pv" --ignore-not-found >/dev/null
  if [ "$CRD_EXISTED" = false ]; then
    "$KUBECTL" --context "$CTX" delete -f "$REPO_ROOT/config/crd/bases/" --ignore-not-found >/dev/null
  fi
  rm -rf "$WORK"
  exit "$rc"
}
trap cleanup EXIT

echo "--- CRDs and golden PVC"
"$KUBECTL" --context "$CTX" apply --server-side -f "$REPO_ROOT/config/crd/bases/" >/dev/null
"$KUBECTL" --context "$CTX" wait --for=condition=Established "crd/$CRD" --timeout=60s >/dev/null
others="$(k get gamebuilds -o name)"
if [ -n "$others" ]; then
  echo "FAIL: namespace $NS already has GameBuilds, the controller would act on them too:" >&2
  echo "$others" >&2
  exit 1
fi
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

echo "--- controller (./cmd, built and run locally), log: $LOG"
# Built first instead of "go run", so the cleanup can stop the controller process itself.
(cd "$REPO_ROOT" && go build -o "$WORK/manager" ./cmd)
"$WORK/manager" \
  --namespace="$NS" \
  --golden-pvc="$GOLDEN" \
  --steamcmd-image="$BUSYBOX_IMAGE" \
  --build-download-script="$FAKE_DOWNLOAD" \
  --metrics-bind-address=0 \
  --health-probe-bind-address=0 \
  --leader-elect=false >"$LOG" 2>&1 &
CONTROLLER_PID=$!

echo "--- GameBuild $GB"
start=$(date +%s)
k apply -f - >/dev/null <<EOF
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: GameBuild
metadata: {name: ${GB}}
spec: {game: cs2, steamAppId: 730, branch: public, buildId: "${BUILD_ID}"}
EOF

if ! k wait --for=jsonpath='{.status.phase}'=Verifying "gamebuild/$GB" --timeout="$TIMEOUT"; then
  echo "FAIL: GameBuild did not reach Verifying" >&2
  k get gamebuild "$GB" -o yaml >&2
  exit 1
fi
echo "GameBuild Verifying after $(($(date +%s) - start))s"

snap="$(k get gamebuild "$GB" -o jsonpath='{.status.snapshotName}')"
ready="$(k get volumesnapshot "$snap" -o jsonpath='{.status.readyToUse}')"
[ "$ready" = true ] || { echo "FAIL: snapshot '$snap' readyToUse='$ready'" >&2; exit 1; }
owners="$(k get volumesnapshot "$snap" -o jsonpath='{.metadata.ownerReferences}')"
[ -z "$owners" ] || { echo "FAIL: snapshot has owner references: $owners" >&2; exit 1; }
job="$(k get gamebuild "$GB" -o jsonpath='{.status.jobName}')"
succeeded="$(k get job "$job" -o jsonpath='{.status.succeeded}')"
[ "$succeeded" = 1 ] || { echo "FAIL: job $job succeeded='$succeeded'" >&2; exit 1; }
pods="$(k get pods -l "batch.kubernetes.io/job-name=$job" -o name)"
[ -z "$pods" ] || { echo "FAIL: build pods left: $pods" >&2; exit 1; }
k get gamebuild "$GB" -o jsonpath='{range .status.conditions[*]}{.type}={.status} ({.reason}){"\n"}{end}'
echo "OK: $GB built by job $job, snapshot $snap ready"
