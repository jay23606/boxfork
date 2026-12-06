{{- define "boxfork.labels" -}}
app.kubernetes.io/name: boxfork
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "boxfork.selector" -}}
app.kubernetes.io/name: boxfork
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "boxfork.image" -}}
{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end -}}

{{- define "boxfork.apiKeySecret" -}}
{{ .Values.api.apiKey.existingSecret | default (printf "%s-api-key" .Release.Name) }}
{{- end -}}

{{- define "boxfork.securityContext" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
runAsNonRoot: true
capabilities:
  drop: [ALL]
{{- end -}}
