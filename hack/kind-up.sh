#!/usr/bin/env bash
# Creates a local kind cluster that mirrors the parts of a production cluster Spawnpoint depends on:
#   - Kubernetes 1.35 (the version production runs)
#   - Agones 1.61.0, game servers in namespace cs2 (the game namespace), allocator and ping disabled
#   - namespace spawnpoint, the release namespace make kind-deploy installs the chart into
#   - VolumeSnapshot CRDs + snapshot-controller and csi-driver-host-path as a stand-in for a CSI block driver,
#     exposed under the same class names the cluster uses (block, block-retain, block-snap)
#   - MetalLB 0.16.1 (L2) with an address pool "gameserver" from the kind docker network, so the
#     per-GameServer LoadBalancer Services get IPs (autoAssign off: only Services naming the pool)
#   - an untainted worker for system workloads (like the production workers) and a worker labelled and
#     tainted like the production game server node (sxcs.de/workload=gameserver)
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
# Spawnpoint's own namespace (make kind-deploy); the game namespace above holds what it manages.
RELEASE_NAMESPACE="${RELEASE_NAMESPACE:-spawnpoint}"
# Same MetalLB version as production. The pool has the cluster's name; its range comes from
# the kind docker network unless METALLB_RANGE is set ("first-last").
METALLB_VERSION="${METALLB_VERSION:-v0.16.1}"
METALLB_POOL="${METALLB_POOL:-gameserver}"
METALLB_RANGE="${METALLB_RANGE:-}"
DOCKER="${CONTAINER_TOOL:-docker}"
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

echo "--- StorageClasses and VolumeSnapshotClass named like a production cluster"
GS_NODE="$(k get nodes -l sxcs.de/workload=gameserver -o jsonpath='{.items[0].metadata.name}')"
# allowedTopologies is immutable; recreate the classes if they differ (they hold no state).
for sc in block block-retain; do
  current="$(k get sc "$sc" -o jsonpath='{.allowedTopologies[0].matchLabelExpressions[0].values[0]}' 2>/dev/null || true)"
  [ "$current" = "$GS_NODE" ] || k delete sc "$sc" --ignore-not-found
done
k apply -f - <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: block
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
  name: block-retain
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
  name: block-snap
driver: hostpath.csi.k8s.io
deletionPolicy: Delete
EOF

echo "--- Agones $AGONES_VERSION"
"$HELM" repo add agones https://agones.dev/chart/stable >/dev/null 2>&1 || true
"$HELM" repo update agones >/dev/null
k create namespace "$GAMESERVER_NAMESPACE" --dry-run=client -o yaml | k apply -f -
k create namespace "$RELEASE_NAMESPACE" --dry-run=client -o yaml | k apply -f -
"$HELM" --kube-context "$CTX" upgrade --install agones agones/agones \
  --version "$AGONES_VERSION" -n agones-system --create-namespace \
  --set "gameservers.namespaces={${GAMESERVER_NAMESPACE}}" \
  --set agones.ping.install=false \
  --set agones.allocator.install=false \
  --wait --timeout 10m

echo "--- MetalLB $METALLB_VERSION, address pool $METALLB_POOL"
k apply -f "https://raw.githubusercontent.com/metallb/metallb/${METALLB_VERSION}/config/manifests/metallb-native.yaml"
# Like the production game server node, the tainted gameserver node announces the Service IPs of its pods
# (externalTrafficPolicy: Local), so the speaker must run there.
if [ -z "$(k -n metallb-system get daemonset speaker -o jsonpath='{.spec.template.spec.tolerations[?(@.key=="sxcs.de/workload")].key}')" ]; then
  k -n metallb-system patch daemonset speaker --type json -p \
    '[{"op":"add","path":"/spec/template/spec/tolerations/-","value":{"key":"sxcs.de/workload","operator":"Equal","value":"gameserver","effect":"NoSchedule"}}]'
fi
k -n metallb-system rollout status deploy/controller --timeout=180s
k -n metallb-system rollout status daemonset/speaker --timeout=180s
if [ -z "$METALLB_RANGE" ]; then
  # The upper end of the kind docker network's IPv4 subnet (kind creates a /16).
  subnet="$("$DOCKER" network inspect kind -f '{{range .IPAM.Config}}{{.Subnet}} {{end}}' | tr ' ' '\n' | grep -F '.' | head -n1)"
  case "$subnet" in
    */16 | */12 | */8) ;;
    *) echo "unexpected kind network '$subnet', set METALLB_RANGE" >&2; exit 1 ;;
  esac
  base="$(echo "$subnet" | cut -d. -f1-2)"
  METALLB_RANGE="${base}.255.200-${base}.255.250"
fi
# The webhook of the freshly started controller may need a moment.
for i in $(seq 1 30); do
  if k apply -f - <<EOF
apiVersion: metallb.io/v1beta1
kind: IPAddressPool
metadata:
  name: ${METALLB_POOL}
  namespace: metallb-system
spec:
  addresses: ["${METALLB_RANGE}"]
  autoAssign: false
---
apiVersion: metallb.io/v1beta1
kind: L2Advertisement
metadata:
  name: ${METALLB_POOL}
  namespace: metallb-system
spec:
  ipAddressPools: ["${METALLB_POOL}"]
EOF
  then break; fi
  [ "$i" -lt 30 ] || exit 1
  sleep 2
done

echo "kind cluster '$KIND_CLUSTER' ready (context $CTX)"
