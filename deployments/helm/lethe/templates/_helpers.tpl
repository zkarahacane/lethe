{{/*
Expand the name of the chart.
*/}}
{{- define "lethe.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Fully qualified app name.
*/}}
{{- define "lethe.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "lethe.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Common labels.
*/}}
{{- define "lethe.labels" -}}
helm.sh/chart: {{ include "lethe.chart" . }}
{{ include "lethe.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{/*
Selector labels.
*/}}
{{- define "lethe.selectorLabels" -}}
app.kubernetes.io/name: {{ include "lethe.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/*
ServiceAccount name.
*/}}
{{- define "lethe.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "lethe.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/*
Name of the Secret holding LETHE_SECRET / PGPASSWORD — either the existing one
the operator references, or the one this chart creates.
*/}}
{{- define "lethe.secretName" -}}
{{- if .Values.secret.existingSecret -}}
{{- .Values.secret.existingSecret -}}
{{- else -}}
{{- include "lethe.fullname" . -}}
{{- end -}}
{{- end -}}

{{/*
Name of the ConfigMap holding the YAML config documents.
*/}}
{{- define "lethe.configMapName" -}}
{{- include "lethe.fullname" . -}}-config
{{- end -}}

{{/*
PVC claim name for the cache dir.
*/}}
{{- define "lethe.cacheClaimName" -}}
{{- if .Values.persistence.existingClaim -}}
{{- .Values.persistence.existingClaim -}}
{{- else -}}
{{- include "lethe.fullname" . -}}-cache
{{- end -}}
{{- end -}}

{{/*
Validation: multi-tenant requires the postgres mapping backend. Fail render
fast with a clear message rather than producing a pod that crash-loops.
*/}}
{{- define "lethe.validate" -}}
{{- if and .Values.multiTenant.enabled (ne .Values.lethe.mappingBackend "postgres") -}}
{{- fail "multiTenant.enabled=true requires lethe.mappingBackend=postgres" -}}
{{- end -}}
{{- end -}}
