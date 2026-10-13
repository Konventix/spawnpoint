{{/* Gateway API on the internal face (the SXCS platform's ADR-0038), the successor of
spawnpoint.internalIngress: one Gateway (HTTP + HTTPS listener for the host) and one HTTPRoute with
the same path prefixes. The 10/8 allowlist is the platform's entrypoint rule now, no per-route
policy. Input: (dict "root" $ "component" "ui" "name" "spawnpoint-ui" "gateway" .Values.ui.gateway
"service" .Values.ui.service.name "port" .Values.ui.service.port "paths" (list "/")). Gateway API
backendRefs take the Service port number. */}}
{{- define "spawnpoint.internalGateway" -}}
{{- $g := .gateway -}}
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: {{ .name }}
  namespace: {{ .root.Release.Namespace }}
  labels:
    {{- include "spawnpoint.componentLabels" (dict "root" .root "component" .component) | nindent 4 }}
  {{- with $g.clusterIssuer }}
  annotations:
    cert-manager.io/cluster-issuer: {{ . }}
  {{- end }}
spec:
  gatewayClassName: {{ required (printf "%s gateway className is required" .component) $g.className }}
  listeners:
    - name: http
      protocol: HTTP
      port: {{ $g.ports.http | default 8000 }}
      hostname: {{ required (printf "%s gateway host is required" .component) $g.host | quote }}
    - name: https
      protocol: HTTPS
      port: {{ $g.ports.https | default 8443 }}
      hostname: {{ $g.host | quote }}
      tls:
        certificateRefs:
          - name: {{ required (printf "%s gateway tlsSecretName is required" .component) $g.tlsSecretName }}
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: {{ .name }}
  namespace: {{ .root.Release.Namespace }}
  labels:
    {{- include "spawnpoint.componentLabels" (dict "root" .root "component" .component) | nindent 4 }}
spec:
  parentRefs:
    - name: {{ .name }}
  hostnames:
    - {{ $g.host | quote }}
  rules:
    {{- range .paths }}
    - matches:
        - path:
            type: PathPrefix
            value: {{ . }}
      backendRefs:
        - name: {{ $.service }}
          port: {{ $.port }}
    {{- end }}
{{- end -}}
