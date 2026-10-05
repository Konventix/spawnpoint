#!/usr/bin/env bash
# Installs the Helm chart (charts/spawnpoint) into the kind cluster from hack/kind-up.sh and smokes
# the deployed release through its in-cluster Service. DEV ONLY, kind only.
#   1. builds the Spawnpoint image and a helper image (hack/apismoke) and loads both into kind,
#   2. runs the fake OIDC issuer and the webhook receiver as pods in the release namespace,
#   3. helm upgrade --install into the release namespace (spawnpoint) with gameNamespace cs2,
#      values-dev.yaml + hack/kind-deploy-values.yaml (CRDs from the chart, fake steamcmd and fake
#      game server flags),
#   4. checks: both Deployments ready, the controller holds the leader election Lease in the release
#      namespace, /readyz, /healthz and /metrics of the api and the controller through port-forwards,
#      auth (401/403), the api NetworkPolicy (REST port from namespace konventix only, internal claim
#      port from the game namespace only), every RoleBinding in place,
#      and the M7 flow through the Service: GameBuild -> Verified (webhook build.verified) ->
#      ServerTemplate with a ready server -> POST /v1/leases -> Ready (webhook lease.ready) ->
#      credentials -> status UI (hack/kind-ui-smoke.sh) -> DELETE -> 404 (webhook lease.released),
#      no RBAC errors in the controller log.
# The release stays installed; the smoke objects are removed. `make kind-undeploy` (this script
# with argument undeploy) removes the release, the helpers and the CRDs again. The other
# kind-*-smoke targets run their own controller and need the release gone first.
set -euo pipefail

KUBECTL="${KUBECTL:-kubectl}"
HELM="${HELM:-helm}"
KIND="${KIND:-kind}"
DOCKER="${CONTAINER_TOOL:-docker}"
DISTROLESS_IMAGE="${DISTROLESS_IMAGE:-gcr.io/distroless/static:nonroot}"
KIND_CLUSTER="${KIND_CLUSTER:-spawnpoint-dev}"
# The game namespace (CRs, game servers, golden PVC) and the release namespace (the chart's own
# objects, helpers, Secrets it consumes), both created by hack/kind-up.sh.
NS="${GAMESERVER_NAMESPACE:-cs2}"
RNS="${RELEASE_NAMESPACE:-spawnpoint}"
RELEASE="${RELEASE:-spawnpoint}"
TIMEOUT="${TIMEOUT:-300s}"
API_PORT="${API_PORT:-18080}"
ISSUER_PORT="${ISSUER_PORT:-18090}"
METRICS_PORT="${METRICS_PORT:-18082}"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export KUBECONFIG="${KIND_KUBECONFIG:-$REPO_ROOT/bin/kind.kubeconfig}"
CTX="kind-${KIND_CLUSTER}"
k() { "$KUBECTL" --context "$CTX" -n "$NS" "$@"; }
r() { "$KUBECTL" --context "$CTX" -n "$RNS" "$@"; }
h() { "$HELM" --kube-context "$CTX" -n "$RNS" "$@"; }

GOLDEN=kind-deploy-golden
ISSUER_URL="http://fake-issuer.${RNS}.svc.cluster.local:8080"
RECEIVER_URL="http://webhook-receiver.${RNS}.svc.cluster.local:8080/spawnpoint"

undeploy() {
  echo "--- uninstall release $RELEASE and the dev helpers from $RNS, leftovers from $NS"
  h uninstall "$RELEASE" --wait --timeout 120s >/dev/null 2>&1 || true
  r delete deployment,service fake-issuer webhook-receiver --ignore-not-found >/dev/null
  r delete secret spawnpoint-webhook --ignore-not-found >/dev/null
  r delete lease f059856e.sxcs.de --ignore-not-found >/dev/null
  k delete configmap spawnpoint-cs2-entry --ignore-not-found >/dev/null
  local pv
  pv="$(k get pvc "$GOLDEN" -o jsonpath='{.spec.volumeName}' 2>/dev/null || true)"
  k delete pvc "$GOLDEN" --ignore-not-found --wait=true --timeout=120s >/dev/null
  [ -z "$pv" ] || "$KUBECTL" --context "$CTX" delete pv "$pv" --ignore-not-found >/dev/null
  # The chart keeps its CRDs on uninstall (helm.sh/resource-policy: keep). On kind they go as well,
  # so the other smoke scripts start from the CRDs of their own checkout.
  "$KUBECTL" --context "$CTX" delete crd -l app.kubernetes.io/instance="$RELEASE",app.kubernetes.io/name=spawnpoint \
    --ignore-not-found >/dev/null
}

if [ "${1:-}" = undeploy ]; then
  undeploy
  exit 0
fi

BUILD="$(date +%s)"
TAG="kind-${BUILD}"
IMAGE="spawnpoint:${TAG}"
HELPER_IMAGE="spawnpoint-devhelpers:${TAG}"
GB="cs2-${BUILD}"
TPL=smoke-deploy
KEY="smoke-deploy-${BUILD}"
WORK="$(mktemp -d)"
PIDS=()
LEASE=""

cleanup() {
  local rc=$?
  set +e
  if [ "$rc" -ne 0 ]; then
    echo "--- state at failure" >&2
    r get deploy,pods,svc,lease -o wide >&2
    k get pods,svc,lease,serverlease,servertemplate,gamebuild,gameserver -o wide >&2
    for d in spawnpoint-controller spawnpoint-api webhook-receiver; do
      echo "--- logs deployment/$d (tail)" >&2
      r logs "deployment/$d" --tail=30 >&2
    done
  fi
  [ -z "$LEASE" ] || k delete serverlease "$LEASE" --ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1
  k delete servertemplate "$TPL" --ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1
  k wait --for=delete fleet/"$TPL" --timeout=60s >/dev/null 2>&1
  k wait --for=delete pod -l "spawnpoint.sxcs.de/template=$TPL" --timeout=120s >/dev/null 2>&1
  k delete gamebuild "$GB" --ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1
  k delete job "${GB}-build" --ignore-not-found --cascade=foreground --wait=true >/dev/null 2>&1
  k delete pod "${GB}-verify" --ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1
  k delete volumesnapshot "$GB" --ignore-not-found --wait=true --timeout=120s >/dev/null 2>&1
  for pid in "${PIDS[@]}"; do
    kill "$pid" 2>/dev/null
    wait "$pid" 2>/dev/null
  done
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

API="http://127.0.0.1:${API_PORT}"
token() { curl -sf "http://127.0.0.1:${ISSUER_PORT}/token?scope=$(printf '%s' "$1" | jq -sRr @uri)" | jq -r .access_token; }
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
# The receiver logs every accepted event as "accepted <json>".
webhook_event() {
  r logs deployment/webhook-receiver 2>/dev/null | sed -n 's/.*accepted //p' |
    jq -e --arg t "$1" --arg s "$2" 'select(.type == $t and (.lease == $s or .build == $s))' >/dev/null
}
port_forward() {
  local target="$1" ports="$2"
  "$KUBECTL" --context "$CTX" -n "$RNS" port-forward "$target" "$ports" >"$WORK/pf-${target//\//-}.log" 2>&1 &
  PIDS+=($!)
}

others="$(k get gamebuilds,servertemplates,serverleases -o name 2>/dev/null || true)"
[ -z "$others" ] || fail "namespace $NS already has GameBuilds, ServerTemplates or ServerLeases (another smoke running?): $others"
"$KUBECTL" --context "$CTX" -n metallb-system get ipaddresspool gameserver >/dev/null 2>&1 ||
  fail "MetalLB address pool 'gameserver' missing, run make kind-up"
"$KUBECTL" --context "$CTX" get namespace "$RNS" >/dev/null 2>&1 ||
  fail "release namespace $RNS missing, run make kind-up"

echo "--- images $IMAGE and $HELPER_IMAGE, loaded into kind"
(cd "$REPO_ROOT" && CGO_ENABLED=0 go build -o "$WORK/manager" ./cmd && CGO_ENABLED=0 go build -o "$WORK/apismoke" ./hack/apismoke)
"$DOCKER" build -q -t "$IMAGE" -f - "$WORK" >/dev/null <<EOF
FROM ${DISTROLESS_IMAGE}
COPY manager /manager
USER 65532:65532
ENTRYPOINT ["/manager"]
EOF
"$DOCKER" build -q -t "$HELPER_IMAGE" -f - "$WORK" >/dev/null <<EOF
FROM ${DISTROLESS_IMAGE}
COPY apismoke /apismoke
USER 65532:65532
ENTRYPOINT ["/apismoke"]
EOF
"$KIND" load docker-image "$IMAGE" "$HELPER_IMAGE" --name "$KIND_CLUSTER" >/dev/null
"$DOCKER" rmi "$IMAGE" "$HELPER_IMAGE" >/dev/null 2>&1 || true

echo "--- dev helpers in $RNS: fake OIDC issuer ($ISSUER_URL), webhook receiver (fails the first delivery)"
head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' >"$WORK/webhook-secret"
r create secret generic spawnpoint-webhook --from-file=secret="$WORK/webhook-secret" \
  --dry-run=client -o yaml | r apply -f - >/dev/null
r apply -f - >/dev/null <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: fake-issuer, labels: {app: fake-issuer}}
spec:
  selector: {matchLabels: {app: fake-issuer}}
  template:
    metadata: {labels: {app: fake-issuer}}
    spec:
      securityContext: {runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
      containers:
        - name: issuer
          image: ${HELPER_IMAGE}
          args: [fake-issuer, --listen=:8080, --issuer-url=${ISSUER_URL}]
          ports: [{name: http, containerPort: 8080}]
          readinessProbe: {httpGet: {path: /.well-known/openid-configuration, port: http}, periodSeconds: 2}
          securityContext: {readOnlyRootFilesystem: true, allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
---
apiVersion: v1
kind: Service
metadata: {name: fake-issuer}
spec:
  selector: {app: fake-issuer}
  ports: [{name: http, port: 8080, targetPort: http}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: webhook-receiver, labels: {app: webhook-receiver}}
spec:
  selector: {matchLabels: {app: webhook-receiver}}
  template:
    metadata: {labels: {app: webhook-receiver}}
    spec:
      securityContext: {runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
      containers:
        - name: receiver
          image: ${HELPER_IMAGE}
          args: [webhook-receiver, --listen=:8080, --secret-file=/secret/secret, --out=/tmp/events.jsonl, --fail-first=1]
          ports: [{name: http, containerPort: 8080}]
          securityContext: {readOnlyRootFilesystem: true, allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
          volumeMounts: [{name: secret, mountPath: /secret, readOnly: true}, {name: tmp, mountPath: /tmp}]
      volumes:
        - {name: secret, secret: {secretName: spawnpoint-webhook}}
        - {name: tmp, emptyDir: {}}
---
apiVersion: v1
kind: Service
metadata: {name: webhook-receiver}
spec:
  selector: {app: webhook-receiver}
  ports: [{name: http, port: 8080, targetPort: http}]
EOF
r rollout status deployment/fake-issuer deployment/webhook-receiver --timeout=120s >/dev/null

echo "--- golden PVC $GOLDEN in the game namespace $NS"
k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: ${GOLDEN}}
spec: {accessModes: [ReadWriteOnce], storageClassName: ceph-rbd-retain, resources: {requests: {storage: 1Gi}}}
EOF

echo "--- helm upgrade --install $RELEASE into $RNS, gameNamespace $NS (values-dev.yaml + hack/kind-deploy-values.yaml)"
h upgrade --install "$RELEASE" "$REPO_ROOT/charts/spawnpoint" \
  -f "$REPO_ROOT/charts/spawnpoint/values-dev.yaml" \
  -f "$REPO_ROOT/hack/kind-deploy-values.yaml" \
  --set gameNamespace="$NS" \
  --set image.repository=spawnpoint \
  --set image.tag="$TAG" \
  --set api.oidc.issuerURL="$ISSUER_URL" \
  --set controller.webhook.url="$RECEIVER_URL" \
  --wait --timeout "$TIMEOUT" >/dev/null
r rollout status deployment/spawnpoint-controller deployment/spawnpoint-api deployment/spawnpoint-ui --timeout="$TIMEOUT"
[ "$(r get deployment spawnpoint-api -o jsonpath='{.status.readyReplicas}')" = 2 ] || fail "api not 2/2 ready"
r get pdb spawnpoint-api >/dev/null || fail "no PodDisruptionBudget for the api"
echo "--- namespaces: Spawnpoint in $RNS, its Roles for the managed objects in $NS"
for rb in spawnpoint-controller spawnpoint-api spawnpoint-ui; do
  [ "$(k get rolebinding "$rb" -o jsonpath='{.subjects[0].namespace}')" = "$RNS" ] ||
    fail "RoleBinding $rb in $NS does not bind the ServiceAccount in $RNS"
done
r get rolebinding spawnpoint-leader-election spawnpoint-ui-release >/dev/null || fail "release namespace RoleBindings missing"
[ -z "$(k get deploy,svc -l app.kubernetes.io/instance="$RELEASE" -o name)" ] || fail "release objects in the game namespace $NS"
for crd in gamebuilds servertemplates serverleases steamserveraccounts; do
  [ "$("$KUBECTL" --context "$CTX" get crd "$crd.spawnpoint.sxcs.de" -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-name}')" = "$RELEASE" ] ||
    fail "CRD $crd not installed by the release"
done

echo "--- leader election"
CONTROLLER_POD="$(r get pod -l app.kubernetes.io/component=controller,app.kubernetes.io/instance="$RELEASE" -o jsonpath='{.items[0].metadata.name}')"
holder() { r get lease f059856e.sxcs.de -o jsonpath='{.spec.holderIdentity}' | grep -q "^${CONTROLLER_POD}_"; }
wait_for "controller $CONTROLLER_POD holds Lease f059856e.sxcs.de in $RNS" 60 holder
! k get lease f059856e.sxcs.de >/dev/null 2>&1 || fail "leader election Lease in the game namespace $NS"

echo "--- probes and metrics through port-forwards"
port_forward svc/spawnpoint-api "${API_PORT}:80"
port_forward svc/fake-issuer "${ISSUER_PORT}:8080"
port_forward svc/spawnpoint-controller-metrics "${METRICS_PORT}:8080"
wait_for "api /readyz through the Service" 30 curl -sf "$API/readyz"
curl -sf "$API/healthz" >/dev/null || fail "api /healthz"
# Into a file, not curl | grep -q: grep exits at the first match, curl then dies of SIGPIPE (23) and
# pipefail fails the line, depending on timing.
curl -sf "$API/metrics" -o "$WORK/api-metrics" && grep -q '^go_goroutines' "$WORK/api-metrics" || fail "api /metrics"
wait_for "controller /metrics" 30 sh -c "curl -sf http://127.0.0.1:${METRICS_PORT}/metrics | grep -q '^controller_runtime_reconcile_total'"

echo "--- auth"
wait_for "fake issuer" 30 curl -sf "http://127.0.0.1:${ISSUER_PORT}/.well-known/openid-configuration"
expect_status 401 "$(call GET /v1/templates "")" "no token"
LEASES_TOKEN="$(token 'spawnpoint:leases')"
ALL_TOKEN="$(token 'spawnpoint:leases spawnpoint:credentials spawnpoint:builds')"
expect_status 200 "$(call GET /v1/templates "$LEASES_TOKEN")" "templates"
expect_status 403 "$(call GET /v1/leases/lease-0000000000000000/credentials "$LEASES_TOKEN")" "credentials without scope"

echo "--- NetworkPolicy: the api answers pods in namespace konventix, not in default (kindnet enforces policies)"
probe() {
  "$KUBECTL" --context "$CTX" -n "$1" run "np-probe-${BUILD}" --rm -i --restart=Never --image="${BUSYBOX_IMAGE:-busybox:1.37}" \
    -- wget -q -T 5 -O- "http://spawnpoint-api.${RNS}.svc.cluster.local/healthz" 2>/dev/null | grep -q '^ok'
}
# probe_internal <namespace> [attempts]: TCP connect to the internal claim port (token-claim of the
# game server pods). kindnet programs the policy for a fresh source pod with a short delay.
probe_internal() {
  local out
  out="$("$KUBECTL" --context "$CTX" -n "$1" run "np-internal-${BUILD}-$RANDOM" --rm -i --restart=Never \
    --image="${BUSYBOX_IMAGE:-busybox:1.37}" -- sh -c \
    "for i in \$(seq ${2:-1}); do nc -z -w 5 spawnpoint-api.${RNS}.svc.cluster.local 8082 && echo open && exit 0; sleep 2; done; exit 1" \
    2>/dev/null || true)"
  grep -q '^open' <<<"$out"
}
KONVENTIX_NS_EXISTED=true
"$KUBECTL" --context "$CTX" get namespace konventix >/dev/null 2>&1 || KONVENTIX_NS_EXISTED=false
"$KUBECTL" --context "$CTX" create namespace konventix --dry-run=client -o yaml | "$KUBECTL" --context "$CTX" apply -f - >/dev/null
probe konventix || fail "api not reachable from namespace konventix"
! probe default || fail "api reachable from namespace default despite the NetworkPolicy"
[ "$KONVENTIX_NS_EXISTED" = true ] || "$KUBECTL" --context "$CTX" delete namespace konventix --wait=false >/dev/null
echo "--- NetworkPolicy: the internal claim port answers the game namespace $NS, not default"
probe_internal "$NS" 6 || fail "internal claim port not reachable from the game namespace $NS"
! probe_internal default || fail "internal claim port reachable from namespace default despite the NetworkPolicy"

echo "--- GameBuild $GB -> Verified (webhook build.verified)"
k apply -f - >/dev/null <<EOF
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: GameBuild
metadata: {name: ${GB}}
spec: {game: cs2, steamAppId: 730, branch: public, buildId: "${BUILD}"}
EOF
k wait --for=jsonpath='{.status.phase}'=Verified "gamebuild/$GB" --timeout="$TIMEOUT" >/dev/null ||
  fail "GameBuild $GB did not reach Verified"
wait_for "webhook build.verified (after a failed first attempt)" 90 webhook_event build.verified "$GB"

echo "--- ServerTemplate $TPL -> ready server"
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
wait_for "template $TPL with a ready server" 300 ready_servers

echo "--- lease through the Service"
REQ="{\"template\":\"$TPL\",\"ttlSeconds\":600}"
expect_status 202 "$(call POST /v1/leases "$LEASES_TOKEN" "$REQ" -H "Idempotency-Key: $KEY")" "create lease"
LEASE="$(body .id)"
lease_ready() { [ "$(call GET "/v1/leases/$LEASE" "$LEASES_TOKEN")" = 200 ] && [ "$(body .phase)" = Ready ]; }
wait_for "lease $LEASE Ready" 120 lease_ready
wait_for "webhook lease.ready" 60 webhook_event lease.ready "$LEASE"
expect_status 200 "$(call GET "/v1/leases/$LEASE/credentials" "$ALL_TOKEN")" "credentials"
PW="$(body .rconPassword)"
[ -n "$PW" ] || fail "empty rconPassword"
# The sidecar stored the password through the internal endpoint (spec §7, §9): Secret
# <gameserver>-rcon owned by the GameServer, never an annotation.
GS="$(k get serverlease "$LEASE" -o jsonpath='{.status.gameServerName}')"
[ "$PW" = "$(k get secret "$GS-rcon" -o jsonpath='{.data.rconPassword}' | base64 -d)" ] ||
  fail "credentials of $LEASE differ from the Secret $GS-rcon"
[ "$(k get secret "$GS-rcon" -o jsonpath='{.metadata.ownerReferences[0].kind}/{.metadata.ownerReferences[0].name}')" = "GameServer/$GS" ] ||
  fail "Secret $GS-rcon is not owned by GameServer $GS"
k get gameservers -o yaml >"$WORK/gameservers.yaml"
! grep -qF "$PW" "$WORK/gameservers.yaml" || fail "kubectl get gameserver -o yaml contains the RCON password of $GS"
! grep -q 'agones.dev/sdk-rcon-password' "$WORK/gameservers.yaml" || fail "a GameServer has the annotation agones.dev/sdk-rcon-password"
r logs -l app.kubernetes.io/component=api,app.kubernetes.io/instance="$RELEASE" --tail=-1 >"$WORK/api-rcon.log"
grep -q 'RCON password stored' "$WORK/api-rcon.log" || fail "no audit line of the RCON password in the api logs"
! grep -qF "$PW" "$WORK/api-rcon.log" || fail "the api logs contain the RCON password"
echo "--- status UI (hack/kind-ui-smoke.sh) while lease $LEASE is Ready"
LEASE="$LEASE" KUBECTL="$KUBECTL" KIND_CLUSTER="$KIND_CLUSTER" GAMESERVER_NAMESPACE="$NS" RELEASE_NAMESPACE="$RNS" RELEASE="$RELEASE" \
  "$REPO_ROOT/hack/kind-ui-smoke.sh"
expect_status 202 "$(call DELETE "/v1/leases/$LEASE" "$LEASES_TOKEN")" "release"
gone() { [ "$(call GET "/v1/leases/$LEASE" "$LEASES_TOKEN")" = 404 ]; }
wait_for "lease gone (404)" 90 gone
wait_for "webhook lease.released" 60 webhook_event lease.released "$LEASE"

if r logs deployment/spawnpoint-controller | grep -iE 'forbidden|cannot (list|watch|get|create)' | head -n 5 >&2; then
  fail "the controller hit RBAC errors (namespace-scoped Role incomplete?)"
fi
if r logs -l app.kubernetes.io/component=api,app.kubernetes.io/instance="$RELEASE" --tail=-1 | grep -iE 'forbidden' | head -n 5 >&2; then
  fail "the api hit RBAC errors"
fi
echo "OK: chart installed in $RNS with game namespace $NS (release $RELEASE): controller leader, api 2/2 behind Service spawnpoint-api," \
  "build -> template -> lease -> release through the Service, webhooks delivered. Remove with: make kind-undeploy"
