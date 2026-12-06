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

{{- /* The registry of the images of snapshots: the name the nodes pull it
       by, the address the agent pushes to, and the Secrets of its login. */}}
{{- define "boxfork.registryPull" -}}
{{- if .Values.snapshots.registry.create -}}
localhost:{{ .Values.snapshots.registry.nodePort }}
{{- else -}}
{{ required "snapshots.registry.pull is required with a registry of your own (snapshots.registry.create: false)" .Values.snapshots.registry.pull }}
{{- end -}}
{{- end -}}

{{- /* The namespace of the node agent and the registry: out of the reach
       of the API service's rights, which are in the release's namespace. */}}
{{- define "boxfork.systemNamespace" -}}
{{ .Values.snapshots.namespace.name | default (printf "%s-%s-system" .Release.Namespace .Release.Name) }}
{{- end -}}

{{- define "boxfork.registryEndpoint" -}}
{{- if .Values.snapshots.registry.create -}}
http://{{ .Release.Name }}-registry.{{ include "boxfork.systemNamespace" . }}.svc:5000
{{- else -}}
{{ .Values.snapshots.registry.endpoint }}
{{- end -}}
{{- end -}}

{{- define "boxfork.registryLoginSecret" -}}
{{- if .Values.snapshots.registry.create -}}
{{ .Release.Name }}-registry-login
{{- else -}}
{{ .Values.snapshots.registry.loginSecret }}
{{- end -}}
{{- end -}}

{{- define "boxfork.registryPullSecret" -}}
{{- if .Values.snapshots.registry.create -}}
{{ .Release.Name }}-registry-pull
{{- else -}}
{{ .Values.snapshots.registry.pullSecret }}
{{- end -}}
{{- end -}}
