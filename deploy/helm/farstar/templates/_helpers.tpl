{{- define "farstar.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "farstar.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 55 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 55 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 55 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/* Labels for an object. Pass (dict "root" $ "component" "relay"); component is optional. */}}
{{- define "farstar.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .root.Chart.Name .root.Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "farstar.selectorLabels" . }}
app.kubernetes.io/version: {{ .root.Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
{{- end }}

{{- define "farstar.selectorLabels" -}}
app.kubernetes.io/name: {{ include "farstar.name" .root }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
{{- with .component }}
app.kubernetes.io/component: {{ . }}
{{- end }}
{{- end }}

{{- define "farstar.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "farstar.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "farstar.secretName" -}}
{{- default (include "farstar.fullname" .) .Values.secrets.existingSecret }}
{{- end }}

{{- define "farstar.image" -}}
{{- $repo := required "image.repository is required: the Farstar server image in a registry your cluster can pull from" .Values.image.repository }}
{{- printf "%s:%s" $repo (default .Chart.AppVersion .Values.image.tag) }}
{{- end }}

{{/* An env entry read from the Secret. Pass (dict "root" $ "name" "FARSTAR_X" "key" "x" "optional" false). */}}
{{- define "farstar.secretEnv" -}}
- name: {{ .name }}
  valueFrom:
    secretKeyRef:
      name: {{ include "farstar.secretName" .root }}
      key: {{ .key }}
      {{- if .optional }}
      optional: true
      {{- end }}
{{- end }}

{{- define "farstar.relayPublicUrl" -}}
{{- if .Values.config.relayPublicUrl }}
{{- .Values.config.relayPublicUrl }}
{{- else if and .Values.ingress.enabled .Values.ingress.relay.host }}
{{- printf "https://%s" .Values.ingress.relay.host }}
{{- else }}
{{- fail "config.relayPublicUrl is required (or enable the ingress and set ingress.relay.host)" }}
{{- end }}
{{- end }}

{{- define "farstar.egressPublicUrl" -}}
{{- if .Values.config.egressPublicUrl }}
{{- .Values.config.egressPublicUrl }}
{{- else if and .Values.ingress.enabled .Values.ingress.egress.enabled .Values.ingress.egress.host }}
{{- printf "https://%s" .Values.ingress.egress.host }}
{{- end }}
{{- end }}

{{/* Environment of one mode. Pass (dict "root" $ "component" "relay"). */}}
{{- define "farstar.env" -}}
{{- $root := .root -}}
- name: FARSTAR_MODES
  value: {{ .component | quote }}
- name: FARSTAR_LOG_LEVEL
  value: {{ $root.Values.config.logLevel | quote }}
{{- if eq .component "control" }}
- name: FARSTAR_CONTROL_ADDR
  value: ":8080"
- name: FARSTAR_RELAY_PUBLIC_URL
  value: {{ include "farstar.relayPublicUrl" $root | quote }}
{{- with (include "farstar.egressPublicUrl" $root) }}
- name: FARSTAR_EGRESS_PUBLIC_URL
  value: {{ . | quote }}
{{- end }}
{{- with $root.Values.config.previewDomain }}
- name: FARSTAR_PREVIEW_DOMAIN
  value: {{ . | quote }}
{{- end }}
{{ include "farstar.secretEnv" (dict "root" $root "name" "FARSTAR_DATABASE_URL" "key" "database-url") }}
{{ include "farstar.secretEnv" (dict "root" $root "name" "FARSTAR_SIGNING_KEY" "key" "signing-key") }}
{{ include "farstar.secretEnv" (dict "root" $root "name" "FARSTAR_ENCRYPTION_KEY" "key" "encryption-key") }}
{{ include "farstar.secretEnv" (dict "root" $root "name" "FARSTAR_CLICKHOUSE_URL" "key" "clickhouse-url" "optional" true) }}
{{- else if eq .component "relay" }}
- name: FARSTAR_RELAY_ADDR
  value: ":8081"
{{- with $root.Values.config.previewDomain }}
- name: FARSTAR_PREVIEW_DOMAIN
  value: {{ . | quote }}
{{- end }}
{{ include "farstar.secretEnv" (dict "root" $root "name" "FARSTAR_VERIFY_KEY" "key" "verify-key") }}
{{- else if eq .component "egress" }}
- name: FARSTAR_EGRESS_ADDR
  value: ":8082"
{{ include "farstar.secretEnv" (dict "root" $root "name" "FARSTAR_DATABASE_URL" "key" "database-url") }}
{{ include "farstar.secretEnv" (dict "root" $root "name" "FARSTAR_VERIFY_KEY" "key" "verify-key") }}
{{ include "farstar.secretEnv" (dict "root" $root "name" "FARSTAR_ENCRYPTION_KEY" "key" "encryption-key") }}
{{- end }}
{{- end }}

{{/* Container port of a mode. */}}
{{- define "farstar.containerPort" -}}
{{- get (dict "control" "8080" "relay" "8081" "egress" "8082") . }}
{{- end }}

{{/* One Ingress. Pass (dict "root" $ "component" "relay" "annotations" (dict) "hosts" (list (dict "host" "x" "tlsSecretName" "y"))). */}}
{{- define "farstar.ingress" -}}
{{- $root := .root -}}
{{- $svc := index $root.Values .component "service" }}
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: {{ include "farstar.fullname" $root }}-{{ .component }}
  labels:
    {{- include "farstar.labels" (dict "root" $root "component" .component) | nindent 4 }}
  {{- with .annotations }}
  annotations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
spec:
  {{- with $root.Values.ingress.className }}
  ingressClassName: {{ . }}
  {{- end }}
  {{- $tls := list }}
  {{- range .hosts }}
  {{- if .tlsSecretName }}
  {{- $tls = append $tls . }}
  {{- end }}
  {{- end }}
  {{- if $tls }}
  tls:
    {{- range $tls }}
    - hosts:
        - {{ .host | quote }}
      secretName: {{ .tlsSecretName }}
    {{- end }}
  {{- end }}
  rules:
    {{- range .hosts }}
    - host: {{ .host | quote }}
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: {{ include "farstar.fullname" $root }}-{{ $.component }}
                port:
                  number: {{ $svc.port }}
    {{- end }}
{{- end }}
