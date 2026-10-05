# shellcheck shell=bash
# Sourced by the kind smokes whose game server pods need the api role's internal endpoints (spec §7):
# the sidecar of every GameServer stores its RCON password there (POST /internal/v1/rcon-password),
# token-claim claims its GSLT there. Both authenticate with a projected ServiceAccount token that
# the api checks by TokenReview, so the api has to run IN the cluster (namespace $NS, its generated
# Role and ClusterRole from config/rbac/api/role.yaml) and be reachable through a Service. A
# dev-only fake OIDC issuer (hack/apismoke, /apismoke in the image) runs next to it because the REST
# listener needs one.
#
# Needs: KUBECTL, CTX, NS, REPO_ROOT, and an image with /manager and /apismoke loaded into kind.
#   internal_api_up <image> [name]  deploy and wait; sets INTERNAL_API_URL (for --internal-api-url)
#   internal_api_logs [lines]       tail of the api container's log
#   internal_api_down               remove everything internal_api_up created

INTERNAL_API_NAME="${INTERNAL_API_NAME:-spawnpoint-api-smoke}"
INTERNAL_API_URL=""
INTERNAL_API_RBAC_EXISTED=""

_iapi() { "$KUBECTL" --context "$CTX" -n "$NS" "$@"; }

internal_api_up() {
  local image="$1"
  INTERNAL_API_NAME="${2:-$INTERNAL_API_NAME}"
  local api="$INTERNAL_API_NAME"
  INTERNAL_API_RBAC_EXISTED=true
  "$KUBECTL" --context "$CTX" get clusterrole spawnpoint-api >/dev/null 2>&1 || INTERNAL_API_RBAC_EXISTED=false
  "$KUBECTL" --context "$CTX" apply -f "$REPO_ROOT/config/rbac/api/role.yaml" >/dev/null
  _iapi apply -f - >/dev/null <<EOF
apiVersion: v1
kind: ServiceAccount
metadata: {name: ${api}}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: ${api}}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: spawnpoint-api}
subjects: [{kind: ServiceAccount, name: ${api}, namespace: ${NS}}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: ${api}}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: spawnpoint-api}
subjects: [{kind: ServiceAccount, name: ${api}, namespace: ${NS}}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: ${api}}
spec:
  replicas: 1
  selector: {matchLabels: {app: ${api}}}
  template:
    metadata: {labels: {app: ${api}}}
    spec:
      serviceAccountName: ${api}
      securityContext: {runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
      containers:
      - name: api
        image: ${image}
        args: ["--role=api", "--namespace=${NS}", "--api-bind-address=:8080", "--internal-bind-address=:8082",
               "--oidc-issuer-url=http://127.0.0.1:8090", "--oidc-audience=spawnpoint"]
        ports: [{name: http, containerPort: 8080}, {name: internal, containerPort: 8082}]
        readinessProbe: {httpGet: {path: /readyz, port: 8080}, periodSeconds: 2}
        securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
      - name: fake-issuer
        image: ${image}
        command: ["/apismoke", "fake-issuer", "--listen", "127.0.0.1:8090"]
        securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
---
apiVersion: v1
kind: Service
metadata: {name: ${api}}
spec:
  selector: {app: ${api}}
  ports: [{name: internal, port: 8082, targetPort: internal}]
EOF
  if ! _iapi rollout status "deploy/$api" --timeout=120s >/dev/null; then
    internal_api_logs 40 >&2
    echo "FAIL: api Deployment $api not ready" >&2
    return 1
  fi
  INTERNAL_API_URL="http://${api}.${NS}.svc.cluster.local:8082"
}

internal_api_logs() {
  _iapi logs "deploy/$INTERNAL_API_NAME" -c api --tail="${1:-40}" 2>/dev/null
}

internal_api_down() {
  local api="$INTERNAL_API_NAME"
  _iapi delete deploy "$api" --ignore-not-found --wait=true >/dev/null 2>&1
  _iapi delete svc "$api" --ignore-not-found >/dev/null 2>&1
  _iapi delete rolebinding "$api" --ignore-not-found >/dev/null 2>&1
  _iapi delete serviceaccount "$api" --ignore-not-found >/dev/null 2>&1
  "$KUBECTL" --context "$CTX" delete clusterrolebinding "$api" --ignore-not-found >/dev/null 2>&1
  if [ "$INTERNAL_API_RBAC_EXISTED" = false ]; then
    "$KUBECTL" --context "$CTX" delete -f "$REPO_ROOT/config/rbac/api/role.yaml" --ignore-not-found >/dev/null 2>&1
  fi
}

# rcon_secret_password <gameserver>: the RCON password the api stored for the GameServer (stdout).
rcon_secret_password() {
  _iapi get secret "$1-rcon" -o jsonpath='{.data.rconPassword}' | base64 -d
}

# assert_no_password_annotation <gameserver> <password>: no annotation of the GameServer holds the
# password, and the legacy annotation is gone (spec §19). Prints nothing, fails with a message.
assert_no_password_annotation() {
  local gs="$1" pw="$2" yaml
  yaml="$(_iapi get gameserver "$gs" -o yaml)"
  if grep -qF "$pw" <<<"$yaml"; then
    echo "FAIL: kubectl get gameserver $gs -o yaml contains its RCON password" >&2
    return 1
  fi
  if grep -q 'agones.dev/sdk-rcon-password' <<<"$yaml"; then
    echo "FAIL: GameServer $gs still has the annotation agones.dev/sdk-rcon-password" >&2
    return 1
  fi
}
