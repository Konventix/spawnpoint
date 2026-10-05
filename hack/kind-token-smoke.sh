#!/usr/bin/env bash
# Smoke test for the GSLT token pool (spec §6.5, §7, §9, M8) on the kind cluster from hack/kind-up.sh.
# The controller runs locally against a DEV-ONLY fake Steam Web API (hack/tokensmoke, the stateful
# fake of internal/steam/steamtest) with a dummy key. The api role runs IN the cluster (namespace
# cs2, its generated Role and ClusterRole from config/rbac/api/role.yaml), because the token-claim
# init container of the game server pods calls its internal listener through a Service, and its
# TokenReview must see real projected ServiceAccount tokens. A dev-only fake OIDC issuer runs next
# to it (the REST listener needs one). Flow:
#   1. GameBuild (fake steamcmd) -> Verified, ServerTemplate (bufferSize 1, steamToken required)
#      -> the pool grows to its target (max(--fleet-max-replicas 2, 1) + reserve 1 = 3) with Steam
#      accounts in the fake and token Secrets,
#   2. the GameServer's token-claim claims an account, the GameServer becomes Ready (fake CS2 +
#      sidecar), the account is Assigned to it, and the fake CS2 got exactly that token: its RCON
#      "version" answer carries the token's SHA-256, compared with the Secret's, never the token,
#   3. bufferSize 0 deletes the GameServer -> the account is Free again,
#   4. no token in any log (controller, api, token-claim) or event.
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
STEAM_ADDR="${STEAM_ADDR:-127.0.0.1:18092}"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export KUBECONFIG="${KIND_KUBECONFIG:-$REPO_ROOT/bin/kind.kubeconfig}"
CTX="kind-${KIND_CLUSTER}"
k() { "$KUBECTL" --context "$CTX" -n "$NS" "$@"; }
kc() { "$KUBECTL" --context "$CTX" "$@"; }

GOLDEN=smoke-token-golden
TPL=smoke-token
BUILD="$(date +%s)"
GB="cs2-${BUILD}"
API=spawnpoint-api-smoke
RCON_POD=smoke-token-rcon
STEAM="http://${STEAM_ADDR}"
WORK="$(mktemp -d)"
CONTROLLER_LOG="$WORK/controller.log"
PIDS=()
CRDS_EXISTED=true
kc get crd gamebuilds.spawnpoint.sxcs.de servertemplates.spawnpoint.sxcs.de serverleases.spawnpoint.sxcs.de \
  steamserveraccounts.spawnpoint.sxcs.de >/dev/null 2>&1 || CRDS_EXISTED=false
IMAGE="spawnpoint:smoke-${BUILD}"
ENTRY_CM=spawnpoint-cs2-entry
ENTRY_CM_EXISTED=true
k get configmap "$ENTRY_CM" >/dev/null 2>&1 || ENTRY_CM_EXISTED=false
API_RBAC_EXISTED=true
kc get clusterrole spawnpoint-api >/dev/null 2>&1 || API_RBAC_EXISTED=false

cleanup() {
  local rc=$?
  set +e
  if [ "$rc" -ne 0 ]; then
    echo "--- state at failure" >&2
    k get steamserveraccounts,servertemplate,gamebuild,fleet,gameserver,pod -o wide >&2
    k describe pod -l "spawnpoint.sxcs.de/template=$TPL" >&2 2>/dev/null | tail -n 40
    for f in "$CONTROLLER_LOG" "$WORK/steam.log"; do
      [ -f "$f" ] && { echo "--- $(basename "$f") (tail)" >&2; tail -n 40 "$f" >&2; }
    done
    echo "--- api (tail)" >&2
    k logs "deploy/$API" -c api --tail=40 >&2 2>/dev/null
  fi
  k delete servertemplate "$TPL" --ignore-not-found --wait=true >/dev/null 2>&1
  k wait --for=delete fleet/"$TPL" --timeout=60s >/dev/null 2>&1
  k delete gameservers -l "agones.dev/fleet=$TPL" --ignore-not-found --wait=true --timeout=120s >/dev/null 2>&1
  k wait --for=delete pod -l "spawnpoint.sxcs.de/template=$TPL" --timeout=120s >/dev/null 2>&1
  k delete pod "$RCON_POD" --ignore-not-found --wait=false >/dev/null 2>&1
  k delete secret "$RCON_POD" --ignore-not-found >/dev/null 2>&1
  # Accounts while the controller still runs: its finalizer deletes the Steam accounts in the fake.
  k delete steamserveraccounts --all --ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1
  for pid in "${PIDS[@]}"; do
    kill "$pid" 2>/dev/null
    wait "$pid" 2>/dev/null
  done
  for a in $(k get steamserveraccounts -o name 2>/dev/null); do
    k patch "$a" --type=merge -p '{"metadata":{"finalizers":null}}' >/dev/null 2>&1
  done
  k delete deploy "$API" --ignore-not-found --wait=true >/dev/null 2>&1
  k delete svc "$API" --ignore-not-found >/dev/null 2>&1
  k delete rolebinding "$API" --ignore-not-found >/dev/null 2>&1
  k delete serviceaccount "$API" --ignore-not-found >/dev/null 2>&1
  kc delete clusterrolebinding "$API" --ignore-not-found >/dev/null 2>&1
  if [ "$API_RBAC_EXISTED" = false ]; then
    kc delete -f "$REPO_ROOT/config/rbac/api/role.yaml" --ignore-not-found >/dev/null 2>&1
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
  [ -z "$pv" ] || kc delete pv "$pv" --ignore-not-found >/dev/null 2>&1
  if [ "$CRDS_EXISTED" = false ]; then
    kc delete -f "$REPO_ROOT/config/crd/bases/" --ignore-not-found >/dev/null 2>&1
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

accounts_json() { k get steamserveraccounts -o json; }
fake_accounts() { curl -sf "$STEAM/_fake/accounts"; }
# token_sha <account>: SHA-256 of the account's token from its Secret, never the token itself.
token_sha() { k get secret "$1-token" -o jsonpath='{.data.token}' | base64 -d | sha256sum | cut -d' ' -f1; }

echo "--- CRDs, MetalLB pool and golden PVC"
kc apply --server-side -f "$REPO_ROOT/config/crd/bases/" >/dev/null
kc wait --for=condition=Established crd/gamebuilds.spawnpoint.sxcs.de crd/servertemplates.spawnpoint.sxcs.de \
  crd/serverleases.spawnpoint.sxcs.de crd/steamserveraccounts.spawnpoint.sxcs.de --timeout=60s >/dev/null
kc -n metallb-system get ipaddresspool gameserver >/dev/null 2>&1 ||
  fail "MetalLB address pool 'gameserver' missing, run make kind-up"
k get serviceaccount agones-sdk >/dev/null 2>&1 || fail "ServiceAccount agones-sdk missing in $NS (Agones gameservers namespace), run make kind-up"
others="$(k get gamebuilds,servertemplates,serverleases,steamserveraccounts -o name)"
[ -z "$others" ] || fail "namespace $NS already has Spawnpoint resources, the controller would act on them too: $others"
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

echo "--- Spawnpoint image $IMAGE (with the dev-only fake issuer), loaded into kind; fake Steam"
(cd "$REPO_ROOT" && CGO_ENABLED=0 go build -o "$WORK/manager" ./cmd && CGO_ENABLED=0 go build -o "$WORK/apismoke" ./hack/apismoke &&
  go build -o "$WORK/tokensmoke" ./hack/tokensmoke)
"$DOCKER" build -q -t "$IMAGE" -f - "$WORK" >/dev/null <<EOF
FROM ${DISTROLESS_IMAGE}
COPY manager /manager
COPY apismoke /apismoke
USER 65532:65532
ENTRYPOINT ["/manager"]
EOF
"$KIND" load docker-image "$IMAGE" --name "$KIND_CLUSTER" >/dev/null
head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n' >"$WORK/steam-key"
"$WORK/tokensmoke" fake-steam --listen "$STEAM_ADDR" --key-file "$WORK/steam-key" >"$WORK/steam.log" 2>&1 &
PIDS+=($!)
wait_for "fake Steam at $STEAM" 20 curl -sf "$STEAM/_fake/accounts"

echo "--- api role in the cluster (Deployment $API, Role/ClusterRole spawnpoint-api)"
kc apply -f "$REPO_ROOT/config/rbac/api/role.yaml" >/dev/null
k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: ServiceAccount
metadata: {name: ${API}}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: ${API}}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: spawnpoint-api}
subjects: [{kind: ServiceAccount, name: ${API}, namespace: ${NS}}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: ${API}}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: spawnpoint-api}
subjects: [{kind: ServiceAccount, name: ${API}, namespace: ${NS}}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: ${API}}
spec:
  replicas: 1
  selector: {matchLabels: {app: ${API}}}
  template:
    metadata: {labels: {app: ${API}}}
    spec:
      serviceAccountName: ${API}
      securityContext: {runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
      containers:
      - name: api
        image: ${IMAGE}
        args: ["--role=api", "--namespace=${NS}", "--api-bind-address=:8080", "--internal-bind-address=:8082",
               "--oidc-issuer-url=http://127.0.0.1:8090", "--oidc-audience=spawnpoint"]
        ports: [{name: http, containerPort: 8080}, {name: internal, containerPort: 8082}]
        readinessProbe: {httpGet: {path: /readyz, port: 8080}, periodSeconds: 2}
        securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
      - name: fake-issuer
        image: ${IMAGE}
        command: ["/apismoke", "fake-issuer", "--listen", "127.0.0.1:8090"]
        securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
---
apiVersion: v1
kind: Service
metadata: {name: ${API}}
spec:
  selector: {app: ${API}}
  ports: [{name: internal, port: 8082, targetPort: internal}]
EOF
k rollout status "deploy/$API" --timeout=120s >/dev/null || fail "api Deployment not ready"

echo "--- controller (fake Steam, steamToken required by default), log: $CONTROLLER_LOG"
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
  --fleet-max-replicas=2 \
  --service-ip-timeout=60s \
  --steam-api-url="$STEAM" \
  --steam-api-key-file="$WORK/steam-key" \
  --steam-token=required \
  --steam-pool-reserve=1 \
  --steam-pool-shrink-delay=1h \
  --internal-api-url="http://${API}.${NS}.svc.cluster.local:8082" \
  --metrics-bind-address=127.0.0.1:18093 \
  --metrics-secure=false \
  --health-probe-bind-address=0 \
  --leader-elect=false >"$CONTROLLER_LOG" 2>&1 &
PIDS+=($!)

echo "--- GameBuild $GB -> Verified, ServerTemplate $TPL (bufferSize 1, steamToken required)"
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
  steamToken: required
  resources: {cpu: "1", memory: 128Mi}
EOF

echo "--- pool grows to 3 accounts with Steam accounts and token Secrets"
pool_ready() {
  [ "$(accounts_json | jq '[.items[] | select(.status.steamId != null and .status.steamId != "")] | length')" = 3 ]
}
wait_for "3 SteamServerAccounts with Steam accounts" 120 pool_ready
for a in $(accounts_json | jq -r '.items[].metadata.name'); do
  sid="$(k get steamserveraccount "$a" -o jsonpath='{.status.steamId}')"
  memo="$(fake_accounts | jq -r --arg s "$sid" '.[] | select(.steamid == $s and (.deleted | not)) | .memo')"
  [ "$memo" = "spawnpoint/$NS/$a" ] || fail "Steam account of $a has memo '$memo'"
  [ "$(fake_accounts | jq -r --arg s "$sid" '.[] | select(.steamid == $s) | .tokenSha256')" = "$(token_sha "$a")" ] ||
    fail "token Secret of $a differs from the Steam account's token"
done
echo "pool: $(accounts_json | jq -r '[.items[] | .metadata.name + "=" + (.status.phase // "")] | join(" ")')"

echo "--- GameServer claims a token and becomes Ready"
gs_ready() { [ -n "$(k get gameserver -l "agones.dev/fleet=$TPL" -o json | jq -r '.items[] | select(.status.state == "Ready") | .metadata.name' | head -n1)" ]; }
wait_for "a Ready GameServer of $TPL" 300 gs_ready
GS="$(k get gameserver -l "agones.dev/fleet=$TPL" -o json | jq -r '.items[] | select(.status.state == "Ready") | .metadata.name' | head -n1)"
ACCOUNT="$(accounts_json | jq -r --arg g "$GS" '.items[] | select(.status.assignedTo == $g) | .metadata.name')"
[ -n "$ACCOUNT" ] && [ "$(echo "$ACCOUNT" | wc -l)" = 1 ] || fail "GameServer $GS has accounts '$ACCOUNT'"
[ "$(k get steamserveraccount "$ACCOUNT" -o jsonpath='{.status.phase}')" = Assigned ] || fail "$ACCOUNT not Assigned"
k get pod "$GS" -o json | jq -e 'any(.spec.initContainers[]; .name == "token-claim")' >/dev/null || fail "pod has no token-claim"
k get pod "$GS" -o json | jq -e '.spec.serviceAccountName == "agones-sdk"' >/dev/null || fail "pod does not run as agones-sdk"
k logs "$GS" -c token-claim | grep -q 'Claimed the Steam token' || fail "token-claim did not log its claim"
echo "GameServer $GS Ready with account $ACCOUNT"

echo "--- the fake CS2 got exactly the token of $ACCOUNT (RCON version, SHA-256 only)"
ip="$(k get gameserver "$GS" -o jsonpath='{.metadata.annotations.spawnpoint\.sxcs\.de/public-address}')"
[ -n "$ip" ] || fail "GameServer $GS has no public address"
k get gameserver "$GS" -o jsonpath='{.metadata.annotations.agones\.dev/sdk-rcon-password}' |
  k create secret generic "$RCON_POD" --from-file=password=/dev/stdin >/dev/null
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
    args: ["--role=build-verifier", "--rcon-address=${ip}:27015", "--rcon-timeout=60s"]
    env:
    - name: SPAWNPOINT_RCON_PASSWORD
      valueFrom: {secretKeyRef: {name: ${RCON_POD}, key: password}}
    resources: {requests: {cpu: 50m, memory: 32Mi}, limits: {cpu: 50m, memory: 32Mi}}
EOF
rcon_done() { s="$(k get pod "$RCON_POD" -o jsonpath='{.status.phase}')"; [ "$s" = Succeeded ] || [ "$s" = Failed ]; }
wait_for "RCON version on $GS" 120 rcon_done
result="$(k get pod "$RCON_POD" -o jsonpath='{.status.containerStatuses[0].state.terminated.message}')"
seen="$(echo "$result" | jq -r .raw | sed -n 's/^SteamTokenSHA256: //p' | tr -d '\r')"
[ -n "$seen" ] || fail "the fake CS2 reports no token: $result"
[ "$seen" = "$(token_sha "$ACCOUNT")" ] || fail "the fake CS2 runs with another token than $ACCOUNT's"
echo "fake CS2 on $GS runs with the token of $ACCOUNT"
k delete pod "$RCON_POD" --wait=false >/dev/null
k delete secret "$RCON_POD" >/dev/null

echo "--- bufferSize 0: the GameServer goes away, $ACCOUNT is Free again"
k patch servertemplate "$TPL" --type=merge -p '{"spec":{"bufferSize":0}}' >/dev/null
wait_for "GameServer $GS gone" 120 sh -c "! $KUBECTL --context $CTX -n $NS get gameserver $GS >/dev/null 2>&1"
free_again() {
  [ "$(k get steamserveraccount "$ACCOUNT" -o jsonpath='{.status.phase}')" = Free ] &&
    [ -z "$(k get steamserveraccount "$ACCOUNT" -o jsonpath='{.status.assignedTo}')" ]
}
wait_for "$ACCOUNT Free again" 60 free_again
grep -q 'Released Steam account' "$CONTROLLER_LOG" || fail "no release in the controller log"

echo "--- no token in any log or event"
k logs "deploy/$API" -c api >"$WORK/api.log" 2>&1
for a in $(accounts_json | jq -r '.items[].metadata.name'); do
  tok="$(k get secret "$a-token" -o jsonpath='{.data.token}' | base64 -d)"
  [ "${#tok}" -ge 16 ] || fail "unexpected token length for $a"
  for f in "$CONTROLLER_LOG" "$WORK/api.log" "$WORK/steam.log"; do
    ! grep -qF "$tok" "$f" || fail "$(basename "$f") contains the token of $a"
  done
  ! k get events -o yaml | grep -qF "$tok" || fail "an event contains the token of $a"
done
key="$(cat "$WORK/steam-key")"
! grep -qF "$key" "$CONTROLLER_LOG" || fail "the controller log contains the Steam Web API key"
curl -sf "http://127.0.0.1:18093/metrics" | grep -q '^spawnpoint_steam_accounts{phase="Free"} 3' ||
  fail "spawnpoint_steam_accounts{phase=Free} is not 3"
if grep 'Reconciler error' "$CONTROLLER_LOG" | grep -q '"controller": "steamserveraccount"'; then
  grep 'Reconciler error' "$CONTROLLER_LOG" | head -n 5 >&2
  fail "token pool reconciler returned errors"
fi
echo "OK: pool of 3 Steam accounts (fake Steam) -> token-claim via TokenReview -> GameServer Ready with its own GSLT (verified by hash) -> released on GameServer deletion"
