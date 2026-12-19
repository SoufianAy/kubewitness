{{- define "kubewitness.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "kubewitness.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{ include "kubewitness.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "kubewitness.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "kubewitness.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "kubewitness.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- required "serviceAccount.name is required when serviceAccount.create is false" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "kubewitness.tokenSecret" -}}
{{- default (printf "%s-token" (include "kubewitness.fullname" .)) .Values.auth.existingSecret -}}
{{- end -}}

{{- define "kubewitness.image" -}}
{{- if .Values.image.digest -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) -}}
{{- end -}}
{{- end -}}

{{/* The kubewitness configuration file. */}}
{{- define "kubewitness.config" -}}
{{- $c := deepCopy .Values.config -}}
{{- if and (eq .Values.rbac.scope "namespaces") (empty $c.scope.namespaces) -}}
{{- $_ := set $c.scope "namespaces" .Values.rbac.namespaces -}}
{{- end -}}
{{- $fixed := dict
  "apiVersion" "kubewitness.io/v1alpha1"
  "kind" "Config"
  "audit" (dict "log" .Values.audit.log)
  "server" (dict "transport" "http" "listen" "0.0.0.0:8080" "httpTokenFile" "/var/run/kubewitness/token/token")
-}}
{{- toYaml (mustMergeOverwrite $c $fixed) -}}
{{- end -}}
