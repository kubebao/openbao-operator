{{/*
Expand the name of the chart.
*/}}
{{- define "openbao-operator.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
*/}}
{{- define "openbao-operator.fullname" -}}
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

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "openbao-operator.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Operator version (for status reporting)
*/}}
{{- define "openbao-operator.operatorVersion" -}}
{{- if .Values.operatorVersion -}}
{{- .Values.operatorVersion -}}
{{- else -}}
{{- .Chart.AppVersion -}}
{{- end -}}
{{- end -}}

{{/*
Manager image reference
*/}}
{{- define "openbao-operator.managerImage" -}}
{{- if .Values.image.digest -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else -}}
{{- $tag := .Values.image.tag | default .Chart.AppVersion -}}
{{- printf "%s:%s" .Values.image.repository $tag -}}
{{- end -}}
{{- end -}}

{{/*
Common labels
*/}}
{{- define "openbao-operator.labels" -}}
helm.sh/chart: {{ include "openbao-operator.chart" . }}
app.kubernetes.io/name: {{ include "openbao-operator.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
{{- end -}}

{{/*
Controller selector labels
*/}}
{{- define "openbao-operator.controllerSelectorLabels" -}}
app.kubernetes.io/name: {{ include "openbao-operator.name" . }}
app.kubernetes.io/component: controller
{{- end -}}

{{/*
Provisioner selector labels
*/}}
{{- define "openbao-operator.provisionerSelectorLabels" -}}
app.kubernetes.io/name: {{ include "openbao-operator.name" . }}
app.kubernetes.io/component: provisioner
{{- end -}}

{{/*
Controller service account name
*/}}
{{- define "openbao-operator.controllerServiceAccountName" -}}
{{- printf "%s-controller" (include "openbao-operator.fullname" .) -}}
{{- end -}}

{{/*
Provisioner service account name
*/}}
{{- define "openbao-operator.provisionerServiceAccountName" -}}
{{- printf "%s-provisioner" (include "openbao-operator.fullname" .) -}}
{{- end -}}

{{/*
Provisioner RBAC ValidatingAdmissionPolicy: deny system namespaces.

Returns a CEL boolean expression snippet like:
  request.namespace == "ns" || request.namespace.startsWith("kube-") || ...

The release namespace is always included. Users may extend the deny set via:
  admissionPolicies.provisionerRBAC.deniedNamespaces
  admissionPolicies.provisionerRBAC.deniedNamespacePrefixes
*/}}
{{- define "openbao-operator.admission.provisionerRBACSystemNamespaceClauses" -}}
{{- $cfg := default dict .Values.admissionPolicies.provisionerRBAC -}}
{{- $clauses := list (printf "request.namespace == %q" .Release.Namespace) -}}
{{- range $ns := (default (list) $cfg.deniedNamespaces) -}}
  {{- $ns = (toString $ns | trim) -}}
  {{- if $ns -}}
    {{- $clauses = append $clauses (printf "request.namespace == %q" $ns) -}}
  {{- end -}}
{{- end -}}
{{- range $prefix := (default (list) $cfg.deniedNamespacePrefixes) -}}
  {{- $prefix = (toString $prefix | trim) -}}
  {{- if $prefix -}}
    {{- $clauses = append $clauses (printf "request.namespace.startsWith(%q)" $prefix) -}}
  {{- end -}}
{{- end -}}
{{- join " ||\n" $clauses -}}
{{- end -}}

{{/*
Provisioner Namespace mutation VAP: deny system namespaces by name.

Returns a CEL boolean expression snippet like:
  request.name == "ns" || request.name.startsWith("kube-") || ...

The release namespace is always included. Users may extend the deny set via:
  admissionPolicies.provisionerRBAC.deniedNamespaces
  admissionPolicies.provisionerRBAC.deniedNamespacePrefixes
*/}}
{{- define "openbao-operator.admission.provisionerSystemNamespaceNameClauses" -}}
{{- $cfg := default dict .Values.admissionPolicies.provisionerRBAC -}}
{{- $clauses := list (printf "request.name == %q" .Release.Namespace) -}}
{{- range $ns := (default (list) $cfg.deniedNamespaces) -}}
  {{- $ns = (toString $ns | trim) -}}
  {{- if $ns -}}
    {{- $clauses = append $clauses (printf "request.name == %q" $ns) -}}
  {{- end -}}
{{- end -}}
{{- range $prefix := (default (list) $cfg.deniedNamespacePrefixes) -}}
  {{- $prefix = (toString $prefix | trim) -}}
  {{- if $prefix -}}
    {{- $clauses = append $clauses (printf "request.name.startsWith(%q)" $prefix) -}}
  {{- end -}}
{{- end -}}
{{- join " ||\n" $clauses -}}
{{- end -}}

{{/* Use the same exact ServiceAccount identities in the policy and startup contract. */}}
{{- define "openbao-operator.storageProvisionerServiceAccounts" -}}
{{- $accounts := list -}}
{{- $provisioners := .Values.admissionPolicies.storageProvisioners | default dict -}}
{{- range $provisioners.allowedServiceAccounts -}}
{{- $accounts = append $accounts (printf "system:serviceaccount:%s:%s" .namespace .name) -}}
{{- end -}}
{{- toJson ($accounts | sortAlpha) -}}
{{- end -}}

{{/* Exact virtual-API usernames mapped to their approved PVC namespaces. */}}
{{- define "openbao-operator.pvcBindingSyncCallers" -}}
{{- $callers := dict -}}
{{- range .Values.admissionPolicies.pvcBindingSync.allowedCallers -}}
{{- $namespaces := default (list) (get $callers .username) -}}
{{- $_ := set $callers .username (concat $namespaces .namespaces | uniq) -}}
{{- end -}}
{{- toJson $callers -}}
{{- end -}}

{{/* Keep annotation permissions separate for each exact username and namespace. */}}
{{- define "openbao-operator.podMetadataSyncCallers" -}}
{{- $callers := dict -}}
{{- range .Values.admissionPolicies.podMetadataSync.allowedCallers -}}
  {{- $namespaces := default dict (get $callers .username) -}}
  {{- $keys := .annotationKeys -}}
  {{- range .namespaces -}}
    {{- $existing := default (list) (get $namespaces .) -}}
    {{- $_ := set $namespaces . (concat $existing $keys | uniq) -}}
  {{- end -}}
  {{- $_ := set $callers .username $namespaces -}}
{{- end -}}
{{- toJson $callers -}}
{{- end -}}

{{- define "openbao-operator.controllerPod" -}}
{{- $isOpenShift := or (eq .Values.platform "openshift") (and (eq .Values.platform "auto") (.Capabilities.APIVersions.Has "security.openshift.io/v1")) -}}
{{- with .Values.imagePullSecrets }}
imagePullSecrets:
  {{- toYaml . | nindent 2 }}
{{- end }}
automountServiceAccountToken: false
serviceAccountName: {{ include "openbao-operator.controllerServiceAccountName" . }}
securityContext:
  {{- if $isOpenShift }}
  {{- omit .Values.controller.podSecurityContext "runAsUser" "runAsGroup" "fsGroup" | toYaml | nindent 2 }}
  {{- else }}
  {{- toYaml .Values.controller.podSecurityContext | nindent 2 }}
  {{- end }}
{{- with .Values.controller.nodeSelector }}
nodeSelector:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .Values.controller.affinity }}
affinity:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .Values.controller.tolerations }}
tolerations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end -}}

{{- define "openbao-operator.controllerResources" -}}
{{- $isOpenShift := or (eq .Values.platform "openshift") (and (eq .Values.platform "auto") (.Capabilities.APIVersions.Has "security.openshift.io/v1")) -}}
resources:
  {{- toYaml .Values.controller.resources | nindent 2 }}
securityContext:
  {{- if $isOpenShift }}
  {{- omit .Values.controller.securityContext "runAsUser" "runAsGroup" "fsGroup" | toYaml | nindent 2 }}
  {{- else }}
  {{- toYaml .Values.controller.securityContext | nindent 2 }}
  {{- end }}
{{- end -}}

{{- define "openbao-operator.kubeAPIAccess" -}}
- name: kube-api-access
  projected:
    sources:
      - serviceAccountToken:
          path: token
          expirationSeconds: 3600
          {{- if .Values.serviceAccountToken.kubernetesAudience }}
          audience: {{ .Values.serviceAccountToken.kubernetesAudience | quote }}
          {{- end }}
      - configMap:
          name: kube-root-ca.crt
          items:
            - key: ca.crt
              path: ca.crt
      - downwardAPI:
          items:
            - path: namespace
              fieldRef:
                fieldPath: metadata.namespace
    defaultMode: 292
{{- end -}}
