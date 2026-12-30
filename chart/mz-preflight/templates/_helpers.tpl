{{- define "mz-preflight.name" -}}
{{- .Release.Name | trunc 45 | trimSuffix "-" -}}
{{- end -}}
{{- define "mz-preflight.job" -}}
{{- $id := .Values.runId | default .Release.Revision | toString -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]{0,14}[a-z0-9])?$" $id) -}}
{{- fail (printf "runId %q must be at most 16 lower-case letters, digits and dashes" $id) -}}
{{- end -}}
{{ include "mz-preflight.name" . }}-{{ $id }}
{{- end -}}
{{- define "mz-preflight.serviceAccount" -}}
{{- .Values.serviceAccount.name | default (ternary (include "mz-preflight.name" .) "default" .Values.serviceAccount.create) -}}
{{- end -}}
{{- define "mz-preflight.image" -}}
{{- with .Values.image.registry }}{{ trimSuffix "/" . }}/{{ end }}{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end -}}
{{- define "mz-preflight.labels" -}}
app.kubernetes.io/name: mz-preflight
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end -}}
