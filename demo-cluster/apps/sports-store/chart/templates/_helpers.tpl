{{- define "sports-store.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "sports-store.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: web
{{- end -}}

{{- define "sports-store.labels" -}}
{{ include "sports-store.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}

{{/* Name of the CNPG Cluster created by the postgres subchart. */}}
{{- define "sports-store.dbName" -}}
{{- required "postgres.fullnameOverride must be set" .Values.postgres.fullnameOverride -}}
{{- end -}}

{{/* Host the app connects to: the rw pooler or the primary's rw service. */}}
{{- define "sports-store.dbHost" -}}
{{- if .Values.app.usePooler -}}
{{- printf "%s-pooler-rw" (include "sports-store.dbName" .) -}}
{{- else -}}
{{- printf "%s-rw" (include "sports-store.dbName" .) -}}
{{- end -}}
{{- end -}}

{{- define "sports-store.catalogSelectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: catalog
{{- end -}}

{{- define "sports-store.catalogLabels" -}}
{{ include "sports-store.catalogSelectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}
