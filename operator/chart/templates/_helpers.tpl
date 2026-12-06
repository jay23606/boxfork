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
{{ .Values.snapshots.registry.loginSecret | default (printf "%s-registry-login" .Release.Name) }}
{{- else -}}
{{ .Values.snapshots.registry.loginSecret }}
{{- end -}}
{{- end -}}

{{- define "boxfork.registryPullSecret" -}}
{{- if .Values.snapshots.registry.create -}}
{{ .Values.snapshots.registry.pullSecret | default (printf "%s-registry-pull" .Release.Name) }}
{{- else -}}
{{ .Values.snapshots.registry.pullSecret }}
{{- end -}}
{{- end -}}

{{- /* The pull login of the chart's registry, which its read-only registry
       checks: a Secret with the key htpasswd. */}}
{{- define "boxfork.registryPullLoginSecret" -}}
{{ .Values.snapshots.registry.pullLoginSecret | default (printf "%s-registry-pull-login" .Release.Name) }}
{{- end -}}

{{- /* The settings of the chart's two registries, on the same files. The
       push registry takes the agent's pushes and deletes. The pull
       registry is read-only: it has no method to change or delete an
       image, and mounts the files read-only. It reads each blob from the
       disk, with no cache, as the push registry deletes. */}}
{{- define "boxfork.registryConfig" -}}
push.yml: |
  version: 0.1
  log:
    fields: {service: registry-push}
  storage:
    filesystem: {rootdirectory: /var/lib/registry}
    delete: {enabled: true}
    cache: {blobdescriptor: inmemory}
  http:
    addr: ":5000"
    headers:
      X-Content-Type-Options: [nosniff]
  auth:
    htpasswd: {realm: boxfork, path: /auth/push/htpasswd}
pull.yml: |
  version: 0.1
  log:
    fields: {service: registry-pull}
  storage:
    filesystem: {rootdirectory: /var/lib/registry}
    maintenance:
      readonly: {enabled: true}
      uploadpurging: {enabled: false}
  http:
    addr: ":5001"
    headers:
      X-Content-Type-Options: [nosniff]
  auth:
    htpasswd: {realm: boxfork, path: /auth/pull/htpasswd}
{{- end -}}
