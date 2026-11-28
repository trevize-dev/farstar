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

{{/* ServiceAccount of one mode. Pass (dict "root" $ "component" "relay"). */}}
{{- define "farstar.serviceAccountName" -}}
{{- $root := .root -}}
{{- if $root.Values.serviceAccount.name }}
{{- $root.Values.serviceAccount.name }}
{{- else if $root.Values.serviceAccount.create }}
{{- printf "%s-%s" (include "farstar.fullname" $root) .component }}
{{- else }}
{{- "default" }}
{{- end }}
{{- end }}

{{/* Secret one mode reads. Pass (dict "root" $ "component" "relay"). */}}
{{- define "farstar.secretName" -}}
{{- $root := .root -}}
{{- $own := index $root.Values.secrets.existingSecrets .component | default "" }}
{{- if $own }}
{{- $own }}
{{- else if $root.Values.secrets.existingSecret }}
{{- $root.Values.secrets.existingSecret }}
{{- else }}
{{- printf "%s-%s" (include "farstar.fullname" $root) .component }}
{{- end }}
{{- end }}

{{/* Whether the chart creates the Secret of one mode: "true" or "". */}}
{{- define "farstar.chartSecret" -}}
{{- $root := .root -}}
{{- $own := index $root.Values.secrets.existingSecrets .component | default "" }}
{{- if and (not $own) (not $root.Values.secrets.existingSecret) }}true{{ end }}
{{- end }}

{{/*
stringData of the chart-managed Secret of one mode: only the keys that mode
reads. Its hash is the mode's checksum/secret annotation, so a change
restarts only the modes that read the changed value.
*/}}
{{- define "farstar.secretData" -}}
{{- $root := .root -}}
{{- $s := $root.Values.secrets -}}
{{- $missing := "(or set secrets.existingSecret or secrets.existingSecrets)" -}}
{{- if eq .component "control" }}
signing-key: {{ required (printf "secrets.signingKey is required %s" $missing) $s.signingKey | quote }}
{{- end }}
{{- if or (eq .component "relay") (eq .component "egress") }}
verify-key: {{ required (printf "secrets.verifyKey is required %s" $missing) $s.verifyKey | quote }}
{{- end }}
{{- if or (eq .component "control") (eq .component "egress") }}
{{- if not (or $s.encryptionKeys $s.encryptionKey) }}
{{- fail (printf "secrets.encryptionKeys (or the legacy secrets.encryptionKey) is required %s" $missing) }}
{{- end }}
{{- with $s.encryptionKeys }}
encryption-keys: {{ . | quote }}
{{- end }}
{{- with $s.encryptionKey }}
encryption-key: {{ . | quote }}
{{- end }}
database-url: {{ required (printf "secrets.databaseUrl is required %s" $missing) $s.databaseUrl | quote }}
{{- end }}
{{- if and (eq .component "relay") $root.Values.relay.peers.enabled }}
relay-peer-key: {{ required (printf "secrets.relayPeerKey is required while relay.peers.enabled %s" $missing) $s.relayPeerKey | quote }}
{{- end }}
{{- end }}

{{/* The headless Service that lists every relay pod. */}}
{{- define "farstar.relayPeersService" -}}
{{- printf "%s-relay-peers" (include "farstar.fullname" .) }}
{{- end }}

{{- define "farstar.image" -}}
{{- $repo := required "image.repository is required: the Farstar server image in a registry your cluster can pull from" .Values.image.repository }}
{{- printf "%s:%s" $repo (default .Chart.AppVersion .Values.image.tag) }}
{{- end }}

{{/* An env entry read from a mode's Secret. Pass (dict "root" $ "component" "relay" "name" "FARSTAR_X" "key" "x" "optional" false). */}}
{{- define "farstar.secretEnv" -}}
- name: {{ .name }}
  valueFrom:
    secretKeyRef:
      name: {{ include "farstar.secretName" (dict "root" .root "component" .component) }}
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


{{/* Environment of one mode. Pass (dict "root" $ "component" "relay"). */}}
{{- define "farstar.env" -}}
{{- $root := .root -}}
{{- $c := .component -}}
{{- $cfg := $root.Values.config -}}
- name: FARSTAR_MODES
  value: {{ $c | quote }}
- name: FARSTAR_LOG_LEVEL
  value: {{ $cfg.logLevel | quote }}
{{- if eq $c "control" }}
- name: FARSTAR_CONTROL_ADDR
  value: ":8080"
- name: FARSTAR_RELAY_PUBLIC_URL
  value: {{ include "farstar.relayPublicUrl" $root | quote }}
{{- with $cfg.egressPublicUrl }}
- name: FARSTAR_EGRESS_PUBLIC_URL
  value: {{ . | quote }}
{{- end }}
{{- with $cfg.previewDomain }}
- name: FARSTAR_PREVIEW_DOMAIN
  value: {{ . | quote }}
{{- end }}
{{- with $cfg.machineProviders }}
- name: FARSTAR_MACHINE_PROVIDERS
  value: {{ . | quote }}
{{- end }}
{{ include "farstar.secretEnv" (dict "root" $root "component" $c "name" "FARSTAR_DATABASE_URL" "key" "database-url") }}
{{ include "farstar.secretEnv" (dict "root" $root "component" $c "name" "FARSTAR_SIGNING_KEY" "key" "signing-key") }}
{{- else if eq $c "relay" }}
- name: FARSTAR_RELAY_ADDR
  value: ":8081"
{{- with $cfg.previewDomain }}
- name: FARSTAR_PREVIEW_DOMAIN
  value: {{ . | quote }}
{{- end }}
{{ include "farstar.secretEnv" (dict "root" $root "component" $c "name" "FARSTAR_VERIFY_KEY" "key" "verify-key") }}
{{- if $root.Values.relay.peers.enabled }}
- name: FARSTAR_RELAY_PEER_DNS
  value: {{ printf "%s.%s.svc" (include "farstar.relayPeersService" $root) $root.Release.Namespace | quote }}
{{ include "farstar.secretEnv" (dict "root" $root "component" $c "name" "FARSTAR_RELAY_PEER_KEY" "key" "relay-peer-key") }}
{{- end }}
{{- else if eq $c "egress" }}
- name: FARSTAR_EGRESS_ADDR
  value: ":8082"
{{ include "farstar.secretEnv" (dict "root" $root "component" $c "name" "FARSTAR_DATABASE_URL" "key" "database-url") }}
{{ include "farstar.secretEnv" (dict "root" $root "component" $c "name" "FARSTAR_VERIFY_KEY" "key" "verify-key") }}
{{- end }}
{{- if or (eq $c "control") (eq $c "egress") }}
{{- /* Either may be missing: the server needs at least one and says so. */}}
{{ include "farstar.secretEnv" (dict "root" $root "component" $c "name" "FARSTAR_ENCRYPTION_KEYS" "key" "encryption-keys" "optional" true) }}
{{ include "farstar.secretEnv" (dict "root" $root "component" $c "name" "FARSTAR_ENCRYPTION_KEY" "key" "encryption-key" "optional" true) }}
{{- if $cfg.secretStoreAllowPrivate }}
- name: FARSTAR_SECRET_STORE_ALLOW_PRIVATE
  value: "true"
{{- end }}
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
