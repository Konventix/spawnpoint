#!/usr/bin/env bash
# Smoke test for the build controller (spec §6.3, M3 and M4) on the kind cluster from
# hack/kind-up.sh: runs the real controller locally with a fake download step (busybox writes an
# app manifest with the requested buildid instead of running steamcmd) against a golden PVC created
# here, and checks that a GameBuild goes Pending -> Verified:
#   build Job -> VolumeSnapshot -> test pod on a clone of it -> verifier answers RCON "version".
# The test pod's game server is the Spawnpoint image in the fake-cs2 role (--verify-fake-server):
# it reads the buildid from the clone and reports it as version 1.0.0.<buildid>, which proves the
# test pod got the right snapshot. The verifier container is the same locally built image, loaded
# into kind under a unique tag (never :latest).
# Cleans up everything it created. Only ever talks to the kind cluster's own kubeconfig.
set -euo pipefail

KUBECTL="${KUBECTL:-kubectl}"
KIND="${KIND:-kind}"
DOCKER="${CONTAINER_TOOL:-docker}"
# Same runtime base as the Dockerfile.
DISTROLESS_IMAGE="${DISTROLESS_IMAGE:-gcr.io/distroless/static:nonroot}"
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
IMAGE="spawnpoint:smoke-${BUILD_ID}"
ENTRY_CM=spawnpoint-cs2-entry
ENTRY_CM_EXISTED=true
k get configmap "$ENTRY_CM" >/dev/null 2>&1 || ENTRY_CM_EXISTED=false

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
  # The Job, test pod and RCON Secret go with the GameBuild (owner references); the snapshot has
  # none on purpose.
  k delete gamebuild "$GB" --ignore-not-found --wait=true >/dev/null 2>&1
  k delete job "${GB}-build" --ignore-not-found --cascade=foreground --wait=true >/dev/null 2>&1
  k delete pod "${GB}-verify" --ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1
  k delete secret "${GB}-verify" --ignore-not-found >/dev/null 2>&1
  [ "$ENTRY_CM_EXISTED" = true ] || k delete configmap "$ENTRY_CM" --ignore-not-found >/dev/null 2>&1
  "$DOCKER" rmi "$IMAGE" >/dev/null 2>&1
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

echo "--- Spawnpoint image $IMAGE (verifier and fake game server), loaded into kind"
# Built first instead of "go run", so the cleanup can stop the controller process itself. Static,
# so the same binary runs locally as controller and in the image.
(cd "$REPO_ROOT" && CGO_ENABLED=0 go build -o "$WORK/manager" ./cmd)
"$DOCKER" build -q -t "$IMAGE" -f - "$WORK" >/dev/null <<EOF
FROM ${DISTROLESS_IMAGE}
COPY manager /manager
USER 65532:65532
ENTRYPOINT ["/manager"]
EOF
"$KIND" load docker-image "$IMAGE" --name "$KIND_CLUSTER" >/dev/null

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
if ! k wait --for=jsonpath='{.status.phase}'=Verified "gamebuild/$GB" --timeout="$TIMEOUT"; then
  echo "FAIL: GameBuild did not reach Verified" >&2
  k get gamebuild "$GB" -o yaml >&2
  k describe pod "${GB}-verify" >&2 || true
  k logs "${GB}-verify" --all-containers >&2 || true
  exit 1
fi
echo "GameBuild Verified after $(($(date +%s) - start))s"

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
version="$(k get gamebuild "$GB" -o jsonpath='{.status.reportedVersion}')"
[ "$version" = "1.0.0.${BUILD_ID}" ] || { echo "FAIL: reportedVersion '$version', want 1.0.0.${BUILD_ID}" >&2; exit 1; }
finished="$(k get gamebuild "$GB" -o jsonpath='{.status.finishedAt}')"
[ -n "$finished" ] || { echo "FAIL: finishedAt not set" >&2; exit 1; }
k wait --for=delete "pod/${GB}-verify" --timeout=60s >/dev/null 2>&1 || true
left="$(k get pod,secret -l "spawnpoint.sxcs.de/gamebuild=$GB,app.kubernetes.io/component=gamebuild-verify" -o name)"
[ -z "$left" ] || { echo "FAIL: test pod or secret left: $left" >&2; exit 1; }
k get configmap "$ENTRY_CM" >/dev/null || { echo "FAIL: ConfigMap $ENTRY_CM missing" >&2; exit 1; }
k get gamebuild "$GB" -o jsonpath='{range .status.conditions[*]}{.type}={.status} ({.reason}): {.message}{"\n"}{end}'
echo "OK: $GB built by job $job, snapshot $snap ready, verified with reported version $version"
