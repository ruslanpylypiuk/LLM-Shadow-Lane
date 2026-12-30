{{- define "shadowlane.name" -}}
{{- .Release.Name | trunc 50 | trimSuffix "-" -}}
{{- end -}}

{{- define "shadowlane.image" -}}
{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end -}}

{{- define "shadowlane.labels" -}}
app.kubernetes.io/name: shadowlane
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end -}}

{{- define "shadowlane.selector" -}}
app.kubernetes.io/name: shadowlane
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "shadowlane.databaseSecret" -}}
{{- if .Values.demo.enabled -}}
{{ include "shadowlane.name" . }}-demo-database
{{- else -}}
{{ required "database.existingSecret is required: a Secret with key `url`" .Values.database.existingSecret }}
{{- end -}}
{{- end -}}

{{/* The Secret a long-running role reads: its own if set, the demo's scoped user, or the owner's. */}}
{{- define "shadowlane.roleDatabaseSecret" -}}
{{- if .root.Values.demo.enabled -}}
{{ include "shadowlane.name" .root }}-demo-database-{{ .role }}
{{- else -}}
{{ .own | default (include "shadowlane.databaseSecret" .root) }}
{{- end -}}
{{- end -}}

{{/* Environment shared by every shadowlane container. */}}
{{- define "shadowlane.env" -}}
- name: SHADOWLANE_CONFIG
  value: /etc/shadowlane/config.yaml
- name: SHADOWLANE_DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ .secret }}
      key: url
{{- end -}}

{{- define "shadowlane.tracingEnv" -}}
{{- with .Values.tracing.endpoint }}
- name: OTEL_EXPORTER_OTLP_ENDPOINT
  value: {{ . | quote }}
- name: OTEL_TRACES_SAMPLER
  value: {{ $.Values.tracing.sampler | quote }}
{{- with $.Values.tracing.samplerArg }}
- name: OTEL_TRACES_SAMPLER_ARG
  value: {{ . | quote }}
{{- end }}
{{- end }}
{{- end -}}

{{- define "shadowlane.dnsEgress" -}}
- to:
    - namespaceSelector:
        matchLabels: {kubernetes.io/metadata.name: kube-system}
  ports:
    - {protocol: UDP, port: 53}
    - {protocol: TCP, port: 53}
{{- end -}}
