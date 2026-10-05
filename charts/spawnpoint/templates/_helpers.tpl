{{/* Object names are fixed (spawnpoint-<component>): the Service name is part of the API contract
(spawnpoint-api.<namespace>.svc.cluster.local) and one release per namespace is the model.

Two namespaces (spec §3, §5): the release namespace (.Release.Namespace: spawnpoint, spawnpoint-dev)
holds Spawnpoint itself (Deployments, Services, Ingresses, NetworkPolicies, monitoring objects, the
Secrets it consumes, the leader election Lease); the game namespace (gameNamespace: cs2, cs2-dev)
holds the CRs and everything the controller manages. The generated Roles are bound there. */}}

{{/* The game namespace (gameNamespace, required). */}}
{{- define "spawnpoint.gameNamespace" -}}
{{- required "gameNamespace is required: the namespace of the CRs and the game servers (cs2, cs2-dev)" .Values.gameNamespace -}}
{{- end -}}

{{- define "spawnpoint.labels" -}}
app.kubernetes.io/name: spawnpoint
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- with .Values.commonLabels }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{/* Selector labels of a component: (dict "root" $ "component" "controller") */}}
{{- define "spawnpoint.selectorLabels" -}}
app.kubernetes.io/name: spawnpoint
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "spawnpoint.componentLabels" -}}
{{ include "spawnpoint.labels" .root }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{/* The Spawnpoint image: repository:tag[@digest], tag defaults to appVersion. */}}
{{- define "spawnpoint.image" -}}
{{- $tag := .Values.image.tag | default .Chart.AppVersion -}}
{{- if .Values.image.digest -}}
{{- printf "%s:%s@%s" .Values.image.repository $tag .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository $tag -}}
{{- end -}}
{{- end -}}

{{- define "spawnpoint.logArgs" -}}
- --zap-devel=false
- --zap-log-level={{ .Values.log.level }}
- --zap-encoder={{ .Values.log.encoder }}
{{- end -}}

{{/* Restricted pod security (distroless nonroot). */}}
{{- define "spawnpoint.podSecurityContext" -}}
runAsNonRoot: true
runAsUser: 65532
runAsGroup: 65532
# Group of mounted Secret files (webhook HMAC secret, mode 0440).
fsGroup: 65532
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{- define "spawnpoint.containerSecurityContext" -}}
readOnlyRootFilesystem: true
allowPrivilegeEscalation: false
capabilities:
  drop: ["ALL"]
{{- end -}}

{{/* Cluster-scoped resources a generated rule may name. A Role cannot grant them, so
spawnpoint.splitRules moves them into a ClusterRole. Extend when a marker needs another one. */}}
{{- define "spawnpoint.clusterScopedResources" -}}
- authentication.k8s.io/tokenreviews
- authorization.k8s.io/subjectaccessreviews
- authorization.k8s.io/selfsubjectaccessreviews
- /nodes
- /namespaces
- /persistentvolumes
- storage.k8s.io/storageclasses
- snapshot.storage.k8s.io/volumesnapshotclasses
- snapshot.storage.k8s.io/volumesnapshotcontents
- apiextensions.k8s.io/customresourcedefinitions
- rbac.authorization.k8s.io/clusterroles
- rbac.authorization.k8s.io/clusterrolebindings
{{- end -}}

{{/* The marker namespace that stands for the release namespace: a Role controller-gen writes for
namespace=spawnpoint goes into .Release.Namespace, every other generated rule into the game namespace. */}}
{{- define "spawnpoint.releaseMarkerNamespace" -}}spawnpoint{{- end -}}

{{/* Splits the rules of a generated (Cluster)Role file into rules for the game namespace
(namespaced), cluster-scoped rules (cluster) and rules for the release namespace (release: the Role
documents of marker namespace spawnpoint). Input: the path below files/. Output: YAML
{namespaced: [...], cluster: [...], release: [...]}. */}}
{{- define "spawnpoint.splitRules" -}}
{{- /* controller-gen writes one document per scope (ClusterRole and one Role per namespace). */ -}}
{{- $rules := list -}}
{{- $release := list -}}
{{- $releaseMarker := include "spawnpoint.releaseMarkerNamespace" . -}}
{{- range $raw := regexSplit "(?m)^---\\s*$" (.root.Files.Get .file) -1 -}}
{{- $d := $raw | fromYaml -}}
{{- if $d.rules -}}
{{- if and (eq (toString $d.kind) "Role") (eq (toString (dig "metadata" "namespace" "" $d)) $releaseMarker) -}}
{{- $release = concat $release $d.rules -}}
{{- else -}}
{{- $rules = concat $rules $d.rules -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if not (or $rules $release) -}}{{- fail (printf "%s has no rules; run make manifests" .file) -}}{{- end -}}
{{- $doc := dict "rules" $rules -}}
{{- $clusterScoped := include "spawnpoint.clusterScopedResources" . | fromYamlArray -}}
{{- $namespaced := list -}}
{{- $cluster := list -}}
{{- range $rule := $doc.rules -}}
{{- $nsRes := list -}}
{{- $clRes := list -}}
{{- range $res := $rule.resources -}}
{{- $isCluster := false -}}
{{- range $g := $rule.apiGroups -}}
{{- if has (printf "%s/%s" $g (splitList "/" $res | first)) $clusterScoped -}}{{- $isCluster = true -}}{{- end -}}
{{- end -}}
{{- if $isCluster -}}{{- $clRes = append $clRes $res -}}{{- else -}}{{- $nsRes = append $nsRes $res -}}{{- end -}}
{{- end -}}
{{- if $nsRes -}}{{- $namespaced = append $namespaced (merge (dict "resources" $nsRes) (omit $rule "resources")) -}}{{- end -}}
{{- if $clRes -}}{{- $cluster = append $cluster (merge (dict "resources" $clRes) (omit $rule "resources")) -}}{{- end -}}
{{- end -}}
{{- toYaml (dict "namespaced" $namespaced "cluster" $cluster "release" $release) -}}
{{- end -}}
