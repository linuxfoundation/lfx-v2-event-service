{{- /*
Copyright The Linux Foundation and each contributor to LFX.
SPDX-License-Identifier: MIT
*/ -}}
{{/*
Chart name and version, used in the helm.sh/chart label.
*/}}
{{- define "lfx-v2-event-service.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Selector labels. These are the labels resources have historically been
selected by (Service selector, Deployment matchLabels, PDB selector), so
they must stay stable once a resource has been created.
*/}}
{{- define "lfx-v2-event-service.selectorLabels" -}}
app: {{ .Chart.Name }}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Common labels applied to the metadata of every resource in this chart.
*/}}
{{- define "lfx-v2-event-service.labels" -}}
helm.sh/chart: {{ include "lfx-v2-event-service.chart" . }}
{{ include "lfx-v2-event-service.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}
