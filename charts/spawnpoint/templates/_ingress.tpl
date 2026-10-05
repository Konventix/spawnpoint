{{/* Ingress on the internal face (class nginx, 10.97.142.200, 10/8 whitelist), shared by the api
(only /v1) and the ui (everything). Input: (dict "root" $ "component" "api" "name" "spawnpoint-api"
"ingress" .Values.api.ingress "service" "spawnpoint-api" "paths" (list "/v1")). The backend is always
the Service port named http; no other port (the api's internal claim port) can be routed. */}}
{{- define "spawnpoint.internalIngress" -}}
{{- $i := .ingress -}}
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: {{ .name }}
  namespace: {{ .root.Release.Namespace }}
  labels:
    {{- include "spawnpoint.componentLabels" (dict "root" .root "component" .component) | nindent 4 }}
  {{- with $i.annotations }}
  annotations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
spec:
  ingressClassName: {{ required (printf "%s ingress className is required" .component) $i.className }}
  {{- if $i.tlsSecretName }}
  tls:
    - hosts: [{{ $i.host | quote }}]
      secretName: {{ $i.tlsSecretName }}
  {{- end }}
  rules:
    - host: {{ required (printf "%s ingress host is required" .component) $i.host | quote }}
      http:
        paths:
          {{- range .paths }}
          - path: {{ . }}
            pathType: Prefix
            backend:
              service:
                name: {{ $.service }}
                port:
                  name: http
          {{- end }}
{{- end -}}

{{/* NetworkPolicy peers of the internal ingress controller (networkPolicy.internalIngressFrom). */}}
{{- define "spawnpoint.internalIngressPeers" -}}
{{- range .Values.networkPolicy.internalIngressFrom }}
- namespaceSelector:
    matchLabels:
      kubernetes.io/metadata.name: {{ .namespace }}
  {{- with .podLabels }}
  podSelector:
    matchLabels:
      {{- toYaml . | nindent 6 }}
  {{- end }}
{{- end }}
{{- end -}}
