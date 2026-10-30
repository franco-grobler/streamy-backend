{{- define "loadtest.fullname" -}}
{{- if contains .Chart.Name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{- define "loadtest.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: streamy
{{- end }}

{{- define "loadtest.targetNamespace" -}}
{{- default .Release.Namespace .Values.target.namespace -}}
{{- end }}

{{/* The ConfigMap key for a script path: "/" is not allowed in keys. */}}
{{- define "loadtest.key" -}}
{{- . | replace "/" "__" -}}
{{- end }}
