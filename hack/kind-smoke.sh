#!/usr/bin/env bash
# Smoke test for the kind cluster from hack/kind-up.sh: the storage path Spawnpoint relies on
# (spec §8) and Agones together.
#   golden PVC <- writer Job, VolumeSnapshot of it, Agones GameServer whose pod mounts a clone of
#   the snapshot as a generic ephemeral volume; the GameServer must reach Ready and see the file.
# Pods only tolerate the gameserver taint; the StorageClass topology must place them on that node.
set -euo pipefail

KUBECTL="${KUBECTL:-kubectl}"
KIND_CLUSTER="${KIND_CLUSTER:-spawnpoint-dev}"
NS="${GAMESERVER_NAMESPACE:-cs2}"
SIMPLE_GAME_SERVER_IMAGE="${SIMPLE_GAME_SERVER_IMAGE:-us-docker.pkg.dev/agones-images/examples/simple-game-server:0.44}"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export KUBECONFIG="${KIND_KUBECONFIG:-$REPO_ROOT/bin/kind.kubeconfig}"
k() { "$KUBECTL" --context "kind-${KIND_CLUSTER}" -n "$NS" "$@"; }

cleanup() {
  # Wait, so the clone PVC is gone and a re-run never applies onto a terminating GameServer.
  k delete gameserver smoke-gs --ignore-not-found --timeout=180s >/dev/null
  k delete job smoke-writer --ignore-not-found >/dev/null
  k delete volumesnapshot smoke-snap --ignore-not-found >/dev/null
  local pv
  pv="$(k get pvc smoke-golden -o jsonpath='{.spec.volumeName}' 2>/dev/null || true)"
  k delete pvc smoke-golden --ignore-not-found >/dev/null
  # ceph-rbd-retain keeps the PV after the claim is gone
  [ -z "$pv" ] || k delete pv "$pv" --ignore-not-found 2>/dev/null >/dev/null
}
cleanup # leftovers of an interrupted run
trap cleanup EXIT

TOLERATION='[{key: sxcs.de/workload, operator: Equal, value: gameserver, effect: NoSchedule}]'
BUILD="smoke-$(date +%s)"

echo "--- golden PVC and writer job"
k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: smoke-golden}
spec: {accessModes: [ReadWriteOnce], storageClassName: ceph-rbd-retain, resources: {requests: {storage: 1Gi}}}
---
apiVersion: batch/v1
kind: Job
metadata: {name: smoke-writer}
spec:
  backoffLimit: 0
  template:
    spec:
      restartPolicy: Never
      tolerations: ${TOLERATION}
      containers:
        - {name: w, image: busybox:1.37, command: [sh, -c, "echo ${BUILD} > /data/steam.inf"], volumeMounts: [{name: d, mountPath: /data}]}
      volumes: [{name: d, persistentVolumeClaim: {claimName: smoke-golden}}]
EOF
k wait --for=condition=complete job/smoke-writer --timeout=180s
# The snapshot must be taken with the volume unmounted, as the build controller will do.
k delete job smoke-writer --wait=true >/dev/null

echo "--- snapshot"
k apply -f - >/dev/null <<EOF
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata: {name: smoke-snap}
spec: {volumeSnapshotClassName: csi-rbd-snap, source: {persistentVolumeClaimName: smoke-golden}}
EOF
k wait --for=jsonpath='{.status.readyToUse}'=true volumesnapshot/smoke-snap --timeout=180s

echo "--- GameServer with cloned volume"
start=$(date +%s)
k apply -f - >/dev/null <<EOF
apiVersion: agones.dev/v1
kind: GameServer
metadata: {name: smoke-gs}
spec:
  container: simple-game-server
  ports: [{name: default, portPolicy: Dynamic, containerPort: 7654, protocol: UDP}]
  template:
    spec:
      tolerations: ${TOLERATION}
      containers:
        - name: simple-game-server
          image: ${SIMPLE_GAME_SERVER_IMAGE}
          volumeMounts: [{name: game, mountPath: /game, readOnly: true}]
        # simple-game-server has no shell; a reader sidecar checks the clone.
        - {name: reader, image: busybox:1.37, command: [sleep, "3600"], volumeMounts: [{name: game, mountPath: /game, readOnly: true}]}
      volumes:
        - name: game
          ephemeral:
            volumeClaimTemplate:
              spec:
                accessModes: [ReadWriteOnce]
                storageClassName: ceph-rbd
                dataSource: {apiGroup: snapshot.storage.k8s.io, kind: VolumeSnapshot, name: smoke-snap}
                resources: {requests: {storage: 1Gi}}
EOF
k wait --for=jsonpath='{.status.state}'=Ready gameserver/smoke-gs --timeout=300s
echo "GameServer Ready after $(($(date +%s) - start))s"

got="$(k exec smoke-gs -c reader -- cat /game/steam.inf)"
[ "$got" = "$BUILD" ] || { echo "FAIL: clone contains '$got', expected '$BUILD'" >&2; exit 1; }
echo "OK: clone on $(k get pod smoke-gs -o jsonpath='{.spec.nodeName}') contains '$got'"
