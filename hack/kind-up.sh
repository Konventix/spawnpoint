#!/usr/bin/env bash
# Creates a local kind cluster that mirrors the parts of the RKE2 cluster Spawnpoint depends on:
#   - Kubernetes 1.35 (RKE2 runs 1.35.7)
#   - Agones 1.61.0, game servers in namespace cs2, allocator and ping disabled
#   - VolumeSnapshot CRDs + snapshot-controller and csi-driver-host-path as a stand-in for ceph-csi-rbd,
#     exposed under the same class names the cluster uses (ceph-rbd, ceph-rbd-retain, csi-rbd-snap)
#   - an untainted worker for system workloads (like rke2-agent-1..5) and a worker labelled and
#     tainted like rke2-agent-gs-1 (sxcs.de/workload=gameserver)
#
# Difference to Ceph: hostpath volumes are node-local. The CSI plugin is pinned to the gameserver
# node and the StorageClasses only allow that node (allowedTopologies), so the scheduler places every
# pod that mounts a volume (golden PVC, build job, clones) there. Such pods must tolerate the
# gameserver taint; Spawnpoint's game server and build pods do.
#
# Idempotent: re-running skips what already exists. Never point this at a real cluster.
set -euo pipefail

KIND="${KIND:-kind}"
KUBECTL="${KUBECTL:-kubectl}"
HELM="${HELM:-helm}"
KIND_CLUSTER="${KIND_CLUSTER:-spawnpoint-dev}"
KIND_NODE_IMAGE="${KIND_NODE_IMAGE:-kindest/node:v1.35.8}"
AGONES_VERSION="${AGONES_VERSION:-1.61.0}"
SNAPSHOTTER_VERSION="${SNAPSHOTTER_VERSION:-v8.6.0}"
HOSTPATH_VERSION="${HOSTPATH_VERSION:-v1.18.0}"
GAMESERVER_NAMESPACE="${GAMESERVER_NAMESPACE:-cs2}"
# CI only: with docker:dind the kind API server runs inside the dind service, not on localhost.
# Set to the service's hostname ("docker") to bind 0.0.0.0, add it to the API server cert and
# point the kubeconfig at it.
KIND_API_SERVER_HOST="${KIND_API_SERVER_HOST:-}"

CTX="kind-${KIND_CLUSTER}"
# Own kubeconfig so nothing here can touch ~/.kube or a real cluster.
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export KUBECONFIG="${KIND_KUBECONFIG:-$REPO_ROOT/bin/kind.kubeconfig}"
mkdir -p "$(dirname "$KUBECONFIG")"
k() { "$KUBECTL" --context "$CTX" "$@"; }

if "$KIND" get clusters 2>/dev/null | grep -qx "$KIND_CLUSTER"; then
  echo "kind cluster '$KIND_CLUSTER' exists, skipping creation"
else
  api_networking=""
  api_patch=""
  if [ -n "$KIND_API_SERVER_HOST" ]; then
    api_networking=$'networking:\n  apiServerAddress: "0.0.0.0"'
    api_patch=$'    kubeadmConfigPatches:\n      - |\n        kind: ClusterConfiguration\n        apiServer:\n          certSANs: ["'"$KIND_API_SERVER_HOST"$'"]'
  fi
  "$KIND" create cluster --name "$KIND_CLUSTER" --image "$KIND_NODE_IMAGE" --wait 120s --config - <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
${api_networking}
nodes:
  - role: control-plane
${api_patch}
  - role: worker
  - role: worker
    labels:
      sxcs.de/workload: gameserver
    kubeadmConfigPatches:
      - |
        kind: JoinConfiguration
        nodeRegistration:
          taints:
            - key: sxcs.de/workload
              value: gameserver
              effect: NoSchedule
EOF
fi
if [ -n "$KIND_API_SERVER_HOST" ]; then
  sed -i -E "s#server: https://[^:]+:#server: https://${KIND_API_SERVER_HOST}:#" "$KUBECONFIG"
fi

echo "--- VolumeSnapshot CRDs and snapshot-controller ($SNAPSHOTTER_VERSION)"
SNAP_RAW="https://raw.githubusercontent.com/kubernetes-csi/external-snapshotter/${SNAPSHOTTER_VERSION}"
for crd in volumesnapshotclasses volumesnapshotcontents volumesnapshots; do
  k apply -f "${SNAP_RAW}/client/config/crd/snapshot.storage.k8s.io_${crd}.yaml"
done
k apply -f "${SNAP_RAW}/deploy/kubernetes/snapshot-controller/rbac-snapshot-controller.yaml"
k apply -f "${SNAP_RAW}/deploy/kubernetes/snapshot-controller/setup-snapshot-controller.yaml"
k -n kube-system rollout status deploy/snapshot-controller --timeout=180s

echo "--- csi-driver-host-path ($HOSTPATH_VERSION)"
if k get csidriver hostpath.csi.k8s.io >/dev/null 2>&1; then
  echo "hostpath CSI driver already installed"
else
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  git clone --quiet --depth 1 --branch "$HOSTPATH_VERSION" https://github.com/kubernetes-csi/csi-driver-host-path.git "$tmp/hostpath"
  # deploy.sh uses the current context of $KUBECONFIG, which only holds the kind cluster
  "$tmp/hostpath/deploy/kubernetes-latest/deploy.sh"
fi
k patch statefulset csi-hostpathplugin --type merge -p '{"spec":{"template":{"spec":{
  "nodeSelector":{"sxcs.de/workload":"gameserver"},
  "tolerations":[{"key":"sxcs.de/workload","operator":"Equal","value":"gameserver","effect":"NoSchedule"}]}}}}'
k rollout status statefulset/csi-hostpathplugin --timeout=180s

echo "--- StorageClasses and VolumeSnapshotClass named like the RKE2 cluster"
GS_NODE="$(k get nodes -l sxcs.de/workload=gameserver -o jsonpath='{.items[0].metadata.name}')"
# allowedTopologies is immutable; recreate the classes if they differ (they hold no state).
for sc in ceph-rbd ceph-rbd-retain; do
  current="$(k get sc "$sc" -o jsonpath='{.allowedTopologies[0].matchLabelExpressions[0].values[0]}' 2>/dev/null || true)"
  [ "$current" = "$GS_NODE" ] || k delete sc "$sc" --ignore-not-found
done
k apply -f - <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: ceph-rbd
provisioner: hostpath.csi.k8s.io
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
allowVolumeExpansion: true
allowedTopologies:
  - matchLabelExpressions:
      - key: topology.hostpath.csi/node
        values: ["${GS_NODE}"]
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: ceph-rbd-retain
provisioner: hostpath.csi.k8s.io
reclaimPolicy: Retain
volumeBindingMode: WaitForFirstConsumer
allowVolumeExpansion: true
allowedTopologies:
  - matchLabelExpressions:
      - key: topology.hostpath.csi/node
        values: ["${GS_NODE}"]
---
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshotClass
metadata:
  name: csi-rbd-snap
driver: hostpath.csi.k8s.io
deletionPolicy: Delete
EOF

echo "--- Agones $AGONES_VERSION"
"$HELM" repo add agones https://agones.dev/chart/stable >/dev/null 2>&1 || true
"$HELM" repo update agones >/dev/null
k create namespace "$GAMESERVER_NAMESPACE" --dry-run=client -o yaml | k apply -f -
"$HELM" --kube-context "$CTX" upgrade --install agones agones/agones \
  --version "$AGONES_VERSION" -n agones-system --create-namespace \
  --set "gameservers.namespaces={${GAMESERVER_NAMESPACE}}" \
  --set agones.ping.install=false \
  --set agones.allocator.install=false \
  --wait --timeout 10m

echo "kind cluster '$KIND_CLUSTER' ready (context $CTX)"
