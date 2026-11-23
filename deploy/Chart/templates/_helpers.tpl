{{- define "radius.versiontag" -}}
{{- .Chart.AppVersion -}}
{{- end -}}

{{/* Validate the startup-loaded Flux settings before changing the controller. */}}
{{- define "radius.controller.flux" -}}
{{- if and (hasKey .Values.controller "flux") (not (kindIs "map" .Values.controller.flux)) -}}
  {{- fail "controller.flux must be an object" -}}
{{- end -}}
{{- $flux := .Values.controller.flux | default dict -}}
{{- if not (kindIs "map" $flux) -}}{{ fail "controller.flux must be an object" }}{{- end -}}
{{- range $key, $_ := $flux -}}
  {{- if not (has $key (list "enabled" "sources")) -}}{{ fail (printf "unknown controller.flux field %s" $key) }}{{- end -}}
{{- end -}}
{{- if and (hasKey $flux "enabled") (not (kindIs "bool" $flux.enabled)) -}}
  {{- fail "controller.flux.enabled must be a boolean" -}}
{{- end -}}
{{- if and (hasKey $flux "sources") (not (kindIs "slice" $flux.sources)) -}}
  {{- fail "controller.flux.sources must be a list" -}}
{{- end -}}
{{- $sources := $flux.sources | default list -}}
{{- if not (kindIs "slice" $sources) -}}{{ fail "controller.flux.sources must be a list" }}{{- end -}}
{{- $seen := dict -}}
{{- range $i, $source := $sources -}}
  {{- if not (kindIs "map" $source) -}}{{ fail "controller.flux.sources entries must be objects" }}{{- end -}}
  {{- range $key, $_ := $source -}}
    {{- if not (has $key (list "namespace" "name" "uid")) -}}{{ fail (printf "unknown controller.flux.sources field %s" $key) }}{{- end -}}
  {{- end -}}
  {{- if not (kindIs "string" $source.namespace) -}}{{ fail "controller.flux.sources namespace must be a string" }}{{- end -}}
  {{- if or (gt (len $source.namespace) 63) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $source.namespace)) -}}
    {{- fail "controller.flux.sources namespace must be a Kubernetes namespace" -}}
  {{- end -}}
  {{- if not (kindIs "string" $source.name) -}}{{ fail "controller.flux.sources name must be a string" }}{{- end -}}
  {{- if or (gt (len $source.name) 253) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" $source.name)) -}}
    {{- fail "controller.flux.sources name must be a Kubernetes object name" -}}
  {{- end -}}
  {{- if not (kindIs "string" $source.uid) -}}{{ fail "controller.flux.sources uid must be a string" }}{{- end -}}
  {{- if or (eq $source.uid "") (regexMatch "[\\s*/\\\\]" $source.uid) -}}
    {{- fail "controller.flux.sources uid must be a nonempty exact UID" -}}
  {{- end -}}
  {{- $key := printf "%s/%s" $source.namespace $source.name -}}
  {{- if hasKey $seen $key -}}{{ fail (printf "controller.flux.sources contains duplicate source %s" $key) }}{{- end -}}
  {{- $_ := set $seen $key true -}}
{{- end -}}
{{- toYaml (dict "enabled" ($flux.enabled | default false) "sources" $sources) -}}
{{- end -}}

{{/*
Reuses the value from an existing secret, otherwise sets its value to a default value.

Usage:
{{ include "secrets.lookup" (dict "secret" "secret-name" "namespace" "ns-name" "key" "key-name" "defaultValue" "default-secret") }}

Params:
  - secret - String - Required - Name of the 'Secret' resource where the password is stored.
  - namespace - String - Required - Namespace of the 'Secret' resource where the password is stored.
  - key - String - Required - Name of the key in the secret.
  - defaultValue - String - Required - Default value to use if the secret does not exist.

References:
  - https://github.com/bitnami/charts/blob/main/bitnami/common/templates/_secrets.tpl
*/}}
{{- define "secrets.lookup" -}}
{{- $value := "" -}}
{{- $namespace := .namespace | toString -}}
{{- $secretData := (lookup "v1" "Secret" $namespace .secret).data -}}
{{- $encode := .encodeDefault | default true -}}
{{- if and $secretData (hasKey $secretData .key) -}}
  {{- $value = index $secretData .key -}}
{{- else if .defaultValue -}}
  {{- if $encode -}}
    {{- $value = .defaultValue | toString | b64enc -}}
  {{- else -}}
    {{- $value = .defaultValue | toString -}}
  {{- end -}}
{{- end -}}
{{- if $value -}}
{{- printf "%s" $value -}}
{{- end -}}
{{- end -}}

{{/*
Create a fully qualified image name with optional registry and tag overrides.

Usage:
{{ include "radius.image" (dict "image" .Values.component.image "tag" (.Values.component.tag | default .Values.global.imageTag | default $appversion) "global" .Values.global) }}

Params:
  - image - String - Required - Image name (e.g., "controller" or "myregistry.io/custom-image")
  - tag - String - Required - Image tag (can be component-specific, global, or default)
  - global - Object - Required - Global values containing imageRegistry and imageTag

Priority for registry:
1. If image appears to be a full registry path (contains domain or port before first /), use it as-is with tag handling
2. If global.imageRegistry is set, use it as the registry
3. Otherwise, use ghcr.io/radius-project as the default registry

Priority for tag (handled by caller):
1. Component-specific tag (e.g., controller.tag)
2. global.imageTag
3. Chart AppVersion (default)
*/}}
{{- define "radius.image" -}}
{{- $isFullPath := false -}}
{{- /* Check if image looks like a full registry path */ -}}
{{- if contains "/" .image -}}
  {{- $firstPart := (split "/" .image)._0 -}}
  {{- /* Check if first part looks like a registry (has dot or colon, or is localhost) */ -}}
  {{- if or (contains "." $firstPart) (contains ":" $firstPart) (eq $firstPart "localhost") -}}
    {{- $isFullPath = true -}}
  {{- end -}}
{{- end -}}
{{- if $isFullPath -}}
  {{- /* Image is a full path with registry */ -}}
  {{- if contains ":" .image -}}
    {{- /* Check if colon is part of tag (after last /) or port */ -}}
    {{- $parts := splitList "/" .image -}}
    {{- $lastPart := last $parts -}}
    {{- if contains ":" $lastPart -}}
      {{- /* Last part has colon, so image already has a tag */ -}}
      {{- .image }}
    {{- else -}}
      {{- /* Colon is in registry part (port), append tag */ -}}
      {{- .image }}:{{ .tag }}
    {{- end -}}
  {{- else -}}
    {{- /* Full path but no tag, append the provided tag */ -}}
    {{- .image }}:{{ .tag }}
  {{- end -}}
{{- else if .global.imageRegistry -}}
  {{- /* Not a full path, use global registry */ -}}
  {{- .global.imageRegistry }}/{{ .image }}:{{ .tag }}
{{- else -}}
  {{- /* Not a full path, no global registry, use default ghcr.io/radius-project */ -}}
  ghcr.io/radius-project/{{ .image }}:{{ .tag }}
{{- end -}}
{{- end -}}

{{/*
Render the external target-cluster kubeconfig volume for recipe-executing pods.

When global.targetCluster.enabled is true, recipe execution (the Terraform
kubernetes provider in dynamic-rp and the Bicep extension via the Deployment
Engine) targets the external cluster described by a mounted kubeconfig instead of
the control-plane cluster. The Secret holding the kubeconfig is owned outside the
chart (for example a CI workflow that mints and refreshes it). When disabled,
nothing is rendered and behavior is unchanged.

Usage (pass the root context):
  {{- include "radius.targetCluster.volume" . | nindent 8 }}
  {{- include "radius.targetCluster.volumeMount" . | nindent 8 }}
  {{- include "radius.targetCluster.env" . | nindent 8 }}
*/}}
{{- define "radius.targetCluster.volume" -}}
{{- if .Values.global.targetCluster.enabled -}}
- name: target-kubeconfig
  secret:
    secretName: {{ .Values.global.targetCluster.secretName }}
    # World-readable (0444) so the non-root RP/DE containers can read the mounted
    # kubeconfig. Secret files are owned by root, so 0400 (root-only) would be
    # unreadable to a non-root process; the secret is already isolated to the pod,
    # so 0444 does not widen the real security boundary.
    defaultMode: 0444
{{- end -}}
{{- end -}}

{{- define "radius.targetCluster.volumeMount" -}}
{{- if .Values.global.targetCluster.enabled -}}
- name: target-kubeconfig
  mountPath: {{ .Values.global.targetCluster.mountPath }}
  readOnly: true
{{- end -}}
{{- end -}}

{{- define "radius.targetCluster.env" -}}
{{- if .Values.global.targetCluster.enabled -}}
- name: RADIUS_TARGET_KUBECONFIG
  value: "{{ .Values.global.targetCluster.mountPath }}/{{ .Values.global.targetCluster.secretKey }}"
{{- end -}}
{{- end -}}

{{/*
Returns "true" when the chart installs its own in-cluster PostgreSQL server. Setting
database.external.host connects to an existing server instead.
*/}}
{{- define "radius.database.inCluster" -}}
{{- $host := include "radius.database.externalHost" . -}}
{{- if and $host (not .Values.database.enabled) -}}
{{- fail "database.external.host requires database.enabled=true" -}}
{{- end -}}
{{- if and .Values.database.enabled (not $host) -}}
true
{{- end -}}
{{- end -}}

{{/*
Returns database.external.host, or "" when it or the database.external map is unset. Releases
upgraded with --reuse-values from a chart without database.external have no such map.
*/}}
{{- define "radius.database.externalHost" -}}
{{- dig "external" "host" "" (.Values.database | default dict) -}}
{{- end -}}

{{/*
Returns the name of the Secret whose POSTGRES_PASSWORD key holds the resource provider password.
*/}}
{{- define "radius.database.secretName" -}}
{{- if include "radius.database.externalHost" . -}}
{{- required "database.external.existingSecret is required when database.external.host is set" .Values.database.external.existingSecret | toString -}}
{{- else -}}
database-secret
{{- end -}}
{{- end -}}

{{/*
Returns the PostgreSQL connection URL for a resource provider. Pass a dict with "ctx" (the root
context) and "name" (used as both the user and database name). POSTGRES_PASSWORD is expanded at
runtime by the database provider.
*/}}
{{- define "radius.database.url" -}}
{{- $external := .ctx.Values.database.external | default dict -}}
{{- if include "radius.database.externalHost" .ctx -}}
postgresql://{{ .name }}:${POSTGRES_PASSWORD}@{{ $external.host }}:{{ $external.port | default 5432 }}/{{ .name }}?sslmode={{ $external.sslmode | default "verify-full" }}
{{- else -}}
postgresql://{{ .name }}:${POSTGRES_PASSWORD}@database.{{ .ctx.Release.Namespace }}:5432/{{ .name }}?sslmode=disable
{{- end -}}
{{- end -}}

{{/*
Returns the authorization mode (off, dryRun, or enforce) derived from global.rbac.
Fails rendering when dry run is combined with enforcement.
*/}}
{{- define "radius.authz.mode" -}}
{{- $rbac := .Values.global.rbac | default dict -}}
{{- if and $rbac.enabled $rbac.dryRun -}}
{{- fail "global.rbac.dryRun=true cannot be combined with global.rbac.enabled=true: dry run is a preflight check for installations that are not yet enforcing. Set global.rbac.enabled=false to run the dry run." -}}
{{- else if $rbac.dryRun -}}
dryRun
{{- else if $rbac.enabled -}}
enforce
{{- else -}}
off
{{- end -}}
{{- end -}}

{{/*
Returns the Pod Security Admission level (baseline or restricted) from global.rbac.podSecurityLevel.
An empty value defaults to baseline. Fails rendering for any other value.
*/}}
{{- define "radius.authz.podSecurityLevel" -}}
{{- $rbac := .Values.global.rbac | default dict -}}
{{- $level := $rbac.podSecurityLevel | default "baseline" -}}
{{- if not (has $level (list "baseline" "restricted")) -}}
{{- fail (printf "global.rbac.podSecurityLevel must be \"baseline\" or \"restricted\", got %q" $level) -}}
{{- end -}}
{{- $level -}}
{{- end -}}

{{/*
Control-plane service accounts and Secrets in the release namespace, as JSON lists that are
also valid CEL list literals. Used by the admission policy and, for the Secrets, the
applications-rp configuration (authorization.controlPlaneSecrets); keep in sync with the
serviceaccount.yaml templates and the Secrets the chart creates or reads, including the
external database password Secret.
*/}}
{{- define "radius.authz.controlPlaneServiceAccounts" -}}
{{- list "ucp" "applications-rp" "dynamic-rp" "bicep-de" "controller" "dashboard" "database" "radius-api-readiness" "pre-upgrade" | toJson -}}
{{- end -}}

{{- define "radius.authz.controlPlaneSecrets" -}}
{{- $spiffe := list -}}
{{- range include "radius.authz.spiffe.receivers" . | fromJsonArray -}}
{{- $spiffe = append $spiffe (printf "%s-spiffe" .) -}}
{{- end -}}
{{- $database := list "database-secret" -}}
{{- if include "radius.database.externalHost" . -}}
{{- $database = append $database (include "radius.database.secretName" .) -}}
{{- end -}}
{{- concat $database (list "radius-encryption-key" "radius-aws-fingerprint-key" "ucp-cert" "ucp-apiserver-tls" "radius-ca" "radius-apiserver-ca" "radius-apiserver-trust" .Values.global.rootCA.secretName .Values.global.targetCluster.secretName) $spiffe | uniq | toJson -}}
{{- end -}}

{{/*
Name of the Secret holding UCP's aggregated API server certificate. When the authorization mode is
not off, cert-manager issues it from radius-apiserver-issuer into ucp-apiserver-tls; otherwise the
chart generates the ucp-cert Secret.
*/}}
{{- define "radius.ucp.apiServerSecretName" -}}
{{- if ne (include "radius.authz.mode" .) "off" -}}
ucp-apiserver-tls
{{- else -}}
ucp-cert
{{- end -}}
{{- end -}}

{{/*
Annotations that cert-manager copies from secretTemplate onto the Secrets it issues for UCP's API
server Certificates. rad deletes such a Secret after its Certificate is gone only when these name
this release, so it never deletes a private key another release or an operator wrote.
*/}}
{{- define "radius.ucp.issuedSecretAnnotations" -}}
radapp.io/release-name: {{ .Release.Name | quote }}
radapp.io/release-namespace: {{ .Release.Namespace | quote }}
{{- end -}}

{{/*
Hash of the authorization settings a component reads at startup, for the checksum/authz-config pod
annotation, so changing any of them rolls the pods.
*/}}
{{- define "radius.authz.configChecksum" -}}
{{- $mode := include "radius.authz.mode" . -}}
{{- $config := $mode -}}
{{- if ne $mode "off" -}}
{{- $config = list $mode (include "radius.authz.podSecurityLevel" .) (include "radius.authz.identityConfig" .) (include "radius.authz.controlPlaneSecrets" .) | join "\n" -}}
{{- end -}}
{{- $config | sha256sum -}}
{{- end -}}

{{/*
Usernames whose requests the admission policy validates, as a JSON list.
TODO(D7): default to the application-template identity once the broker issues it.
*/}}
{{- define "radius.authz.applicationIdentities" -}}
{{- $admission := (.Values.global.rbac | default dict).admission | default dict -}}
{{- $identities := $admission.applicationIdentities | default (list (printf "system:serviceaccount:%s:applications-rp" .Release.Namespace)) -}}
{{- $identities | toJson -}}
{{- end -}}

{{/*
Pod volume names the authorization helpers add, as a JSON list. Values that name pod volumes must
not reuse them, or Kubernetes rejects the Deployment for duplicate volume names.
*/}}
{{- define "radius.authz.reservedVolumeNames" -}}
{{- $names := list "spiffe" "radius-ca" -}}
{{- range include "radius.authz.spiffe.receivers" . | fromJsonArray -}}
{{- $names = append $names (printf "token-%s" .) -}}
{{- end -}}
{{- $names | toJson -}}
{{- end -}}

{{/*
Fails rendering when an active global.rootCA.volumeName is a reserved authorization volume name.
Renders nothing. Called by the authorization volume helpers, which render only when the
authorization mode is not off.
*/}}
{{- define "radius.authz.validateVolumeNames" -}}
{{- $reserved := include "radius.authz.reservedVolumeNames" . | fromJsonArray -}}
{{- if and .Values.global.rootCA.cert (has .Values.global.rootCA.volumeName $reserved) -}}
{{- fail (printf "global.rootCA.volumeName must not be %q: Radius authorization reserves the pod volume names %s" .Values.global.rootCA.volumeName (join ", " $reserved)) -}}
{{- end -}}
{{- end -}}

{{/*
Container mount paths the authorization helpers add, as a JSON object that maps each path to what is
mounted there: the SPIFFE server certificate, the Radius CA bundle, and one projected token per receiver.
*/}}
{{- define "radius.authz.reservedMountPaths" -}}
{{- $paths := dict (include "radius.authz.spiffe.mountPath" .) "the SPIFFE server certificate" (include "radius.authz.caBundle.mountPath" .) "the Radius CA bundle" -}}
{{- range include "radius.authz.spiffe.receivers" . | fromJsonArray -}}
{{- $_ := set $paths (printf "%s/%s" (include "radius.authz.tokens.mountPath" $) .) "a projected ServiceAccount token" -}}
{{- end -}}
{{- $paths | toJson -}}
{{- end -}}

{{/*
Authorization mount paths in the containers that mount the target-cluster kubeconfig, as a JSON
object in the same form as radius.authz.reservedMountPaths. applications-rp and dynamic-rp mount the
SPIFFE server certificate, the Radius CA bundle, and the ucp token; the Deployment Engine mounts no
authorization paths. Keep in sync with the rp, dynamic-rp, and de deployment templates.
*/}}
{{- define "radius.authz.targetClusterReservedMountPaths" -}}
{{- $paths := dict (include "radius.authz.spiffe.mountPath" .) "the SPIFFE server certificate" (include "radius.authz.caBundle.mountPath" .) "the Radius CA bundle" -}}
{{- $_ := set $paths (printf "%s/ucp" (include "radius.authz.tokens.mountPath" .)) "a projected ServiceAccount token" -}}
{{- $paths | toJson -}}
{{- end -}}

{{/*
Fails rendering when an active global.rootCA.mountPath is a reserved authorization mount path, or
when an active global.targetCluster.mountPath or kubeconfig file (mountPath/secretKey) is an
authorization mount path in a container that mounts the target kubeconfig. Kubernetes rejects a
duplicate container mount, and a kubeconfig path that is a mounted directory cannot be loaded.
Renders nothing. Called by the authorization volume helpers, which render only when the
authorization mode is not off.
*/}}
{{- define "radius.authz.validateMountPaths" -}}
{{- if .Values.global.rootCA.cert -}}
{{- $reserved := include "radius.authz.reservedMountPaths" . | fromJson -}}
{{- $path := clean (toString .Values.global.rootCA.mountPath) -}}
{{- if hasKey $reserved $path -}}
{{- fail (printf "global.rootCA.mountPath must not be %q: Radius authorization mounts %s there" .Values.global.rootCA.mountPath (get $reserved $path)) -}}
{{- end -}}
{{- end -}}
{{- if .Values.global.targetCluster.enabled -}}
{{- $reserved := include "radius.authz.targetClusterReservedMountPaths" . | fromJson -}}
{{- $mountPath := toString .Values.global.targetCluster.mountPath -}}
{{- $path := clean $mountPath -}}
{{- if hasKey $reserved $path -}}
{{- fail (printf "global.targetCluster.mountPath must not be %q: Radius authorization mounts %s there" $mountPath (get $reserved $path)) -}}
{{- end -}}
{{- $file := clean (printf "%s/%s" $mountPath (toString .Values.global.targetCluster.secretKey)) -}}
{{- if hasKey $reserved $file -}}
{{- fail (printf "global.targetCluster.mountPath and secretKey must not resolve to %q: Radius authorization mounts %s there" $file (get $reserved $file)) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Fails rendering when an active shared Secret (global.rootCA.secretName or
global.targetCluster.secretName) is a Secret that cert-manager writes a private key to: a receiver's
<receiver>-spiffe Secret, a CA Secret, or the UCP API server certificate Secret. The shared Secrets are
mounted whole into several pods, so reusing one of these names exposes the key. Also fails when a
global.imagePullSecrets name is any of those Secrets: cert-manager writes the certificate and key into
an existing registry Secret of that name, so one Secret would hold both the registry credential and
the key.
Renders nothing. Called by certificates.yaml, which renders only when the authorization mode is not off.
*/}}
{{- define "radius.authz.validateSecretNames" -}}
{{- $shared := list -}}
{{- if .Values.global.rootCA.cert -}}
{{- $shared = append $shared (list "global.rootCA.secretName" .Values.global.rootCA.secretName) -}}
{{- end -}}
{{- if .Values.global.targetCluster.enabled -}}
{{- $shared = append $shared (list "global.targetCluster.secretName" .Values.global.targetCluster.secretName) -}}
{{- end -}}
{{- $reserved := dict
  "radius-ca" "cert-manager writes the Radius CA certificate and signing key to that Secret"
  "radius-apiserver-ca" "cert-manager writes the UCP API server CA certificate and signing key to that Secret"
  "ucp-apiserver-tls" "cert-manager writes UCP's API server certificate and key to that Secret" -}}
{{- range $shared -}}
{{- if hasKey $reserved (index . 1) -}}
{{- fail (printf "%s must not be %q: %s" (index . 0) (index . 1) (get $reserved (index . 1))) -}}
{{- end -}}
{{- end -}}
{{- range $receiver := include "radius.authz.spiffe.receivers" . | fromJsonArray -}}
{{- range $shared -}}
{{- if eq (index . 1) (printf "%s-spiffe" $receiver) -}}
{{- fail (printf "%s must not be %q: cert-manager writes %s's SPIFFE server certificate and key to that Secret" (index . 0) (index . 1) $receiver) -}}
{{- end -}}
{{- end -}}
{{- $_ := set $reserved (printf "%s-spiffe" $receiver) (printf "cert-manager writes %s's SPIFFE server certificate and key to that Secret" $receiver) -}}
{{- end -}}
{{- range $i, $pullSecret := .Values.global.imagePullSecrets -}}
{{- if kindIs "map" $pullSecret -}}
{{- $name := toString $pullSecret.name -}}
{{- if hasKey $reserved $name -}}
{{- fail (printf "global.imagePullSecrets[%d].name must not be %q: %s, so the key would be written into the registry Secret that pods pull images with" $i $name (get $reserved $name)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Renders the authorization settings shared by every component's config: where the SPIFFE server
certificate, the Radius CA bundle, and the projected ServiceAccount tokens are mounted, the trust
domain, and the release namespace.
*/}}
{{- define "radius.authz.identityConfig" -}}
certificateDirectory: {{ include "radius.authz.spiffe.mountPath" . | quote }}
caDirectory: {{ include "radius.authz.caBundle.mountPath" . | quote }}
tokenDirectory: {{ include "radius.authz.tokens.mountPath" . | quote }}
trustDomain: {{ include "radius.authz.spiffe.trustDomain" . | quote }}
namespace: {{ .Release.Namespace | quote }}
{{- end -}}

{{/*
Renders the authorization config block for a component. Renders nothing when
the authorization mode is off, so a default install is unchanged.
*/}}
{{- define "radius.authz.serverConfig" -}}
{{- $mode := include "radius.authz.mode" . -}}
{{- if ne $mode "off" }}
authorization:
  mode: {{ $mode | quote }}
  {{- include "radius.authz.identityConfig" . | nindent 2 }}
{{- end }}
{{- end -}}

{{/*
Renders the ucp connection block for a component that calls UCP. When the authorization
mode is not off, the component calls UCP's internal port directly instead of going
through the Kubernetes API server.
*/}}
{{- define "radius.authz.ucpConnection" -}}
{{- if ne (include "radius.authz.mode" .) "off" }}
ucp:
  kind: direct
  direct:
    endpoint: "https://ucp.{{ .Release.Namespace }}.svc:9444/apis/api.ucp.dev/v1alpha3"
{{- else }}
ucp:
  kind: kubernetes
{{- end }}
{{- end -}}

{{/*
Path where every component mounts the Radius CA bundle (ca.crt). It is separate from the server
certificate mount, which projects only tls.crt and tls.key, and the controller mounts only this.
*/}}
{{- define "radius.authz.caBundle.mountPath" -}}
/var/run/radius/ca
{{- end -}}

{{/*
Renders the Radius CA bundle volume mount for a component when the authorization mode is not off.
Servers chain their SPIFFE certificate to it and clients verify servers against it. Kubelet updates
the file when cert-manager renews radius-ca, and components reload it.
*/}}
{{- define "radius.authz.caBundle.volumeMount" -}}
{{- if ne (include "radius.authz.mode" .) "off" }}
- name: radius-ca
  mountPath: {{ include "radius.authz.caBundle.mountPath" . }}
  readOnly: true
{{- end }}
{{- end -}}

{{/*
Renders the Radius CA bundle volume. Only ca.crt is projected; the CA private key in the same
Secret is not mounted. The Secret is required, so pods wait until cert-manager has issued radius-ca.
*/}}
{{- define "radius.authz.caBundle.volume" -}}
{{- if ne (include "radius.authz.mode" .) "off" }}
{{- include "radius.authz.validateVolumeNames" . }}
{{- include "radius.authz.validateMountPaths" . }}
- name: radius-ca
  secret:
    secretName: radius-ca
    items:
      - key: ca.crt
        path: ca.crt
{{- end }}
{{- end -}}

{{/*
Path where a receiver's server certificate Secret (<receiver>-spiffe: tls.crt, tls.key) is mounted.
*/}}
{{- define "radius.authz.spiffe.mountPath" -}}
/var/run/radius/spiffe
{{- end -}}

{{/*
SPIFFE trust domain of the Radius server certificates.
*/}}
{{- define "radius.authz.spiffe.trustDomain" -}}
{{- $spiffe := (.Values.global.rbac | default dict).spiffe | default dict -}}
{{- $trustDomain := "radius.internal" -}}
{{- if hasKey $spiffe "trustDomain" -}}
{{- $trustDomain = $spiffe.trustDomain -}}
{{- if not (kindIs "string" $trustDomain) -}}
{{- fail (printf "global.rbac.spiffe.trustDomain must be a string, got %s" (kindOf $trustDomain)) -}}
{{- end -}}
{{- end -}}
{{- if or (gt (len $trustDomain) 255) (not (regexMatch "^[a-z0-9._-]+$" $trustDomain)) -}}
{{- fail (printf "global.rbac.spiffe.trustDomain must be a SPIFFE trust domain name (lowercase letters, digits, '.', '-', '_'; at most 255 characters), got %q" $trustDomain) -}}
{{- end -}}
{{- $trustDomain -}}
{{- end -}}

{{/*
Components that receive internal calls and get a SPIFFE server certificate, as a JSON list.
*/}}
{{- define "radius.authz.spiffe.receivers" -}}
{{- list "ucp" "applications-rp" "dynamic-rp" | toJson -}}
{{- end -}}

{{/*
Renders the server certificate volume mount for a receiver container when the authorization mode
is not off.
*/}}
{{- define "radius.authz.spiffe.volumeMount" -}}
{{- if ne (include "radius.authz.mode" .) "off" }}
- name: spiffe
  mountPath: {{ include "radius.authz.spiffe.mountPath" . }}
  readOnly: true
{{- end }}
{{- end -}}

{{/*
Renders the server certificate Secret volume for a receiver when the authorization mode is not off.
cert-manager issues Secret <receiver>-spiffe from Certificate <receiver>-spiffe (certificates.yaml).
Only tls.crt and tls.key are projected; the CA bundle comes from radius-ca.
Call with (dict "root" $ "component" "<receiver>").
*/}}
{{- define "radius.authz.spiffe.volume" -}}
{{- if ne (include "radius.authz.mode" .root) "off" }}
{{- include "radius.authz.validateVolumeNames" .root }}
{{- include "radius.authz.validateMountPaths" .root }}
- name: spiffe
  secret:
    secretName: {{ .component }}-spiffe
    items:
      - key: tls.crt
        path: tls.crt
      - key: tls.key
        path: tls.key
{{- end }}
{{- end -}}

{{/*
Directory under which a caller's projected ServiceAccount tokens are mounted, one subdirectory per
receiver: <mountPath>/<receiver>/token.
*/}}
{{- define "radius.authz.tokens.mountPath" -}}
/var/run/radius/tokens
{{- end -}}

{{/*
Renders the projected ServiceAccount token volume mounts for a caller container when the
authorization mode is not off. Call with (dict "root" $ "receivers" (list "<receiver>" ...)).
*/}}
{{- define "radius.authz.tokens.volumeMounts" -}}
{{- if ne (include "radius.authz.mode" .root) "off" }}
{{- range .receivers }}
- name: token-{{ . }}
  mountPath: {{ include "radius.authz.tokens.mountPath" $.root }}/{{ . }}
  readOnly: true
{{- end }}
{{- end }}
{{- end -}}

{{/*
Renders one projected ServiceAccount token volume per receiver a caller calls, when the
authorization mode is not off. Each token's audience is the receiver's name, which the receiver's
token verifier requires; the kubelet refreshes the 10-minute token before it expires.
Call with (dict "root" $ "receivers" (list "<receiver>" ...)).
*/}}
{{- define "radius.authz.tokens.volumes" -}}
{{- if ne (include "radius.authz.mode" .root) "off" }}
{{- include "radius.authz.validateVolumeNames" .root }}
{{- include "radius.authz.validateMountPaths" .root }}
{{- range .receivers }}
- name: token-{{ . }}
  projected:
    sources:
      - serviceAccountToken:
          audience: {{ . | quote }}
          expirationSeconds: 600
          path: token
{{- end }}
{{- end }}
{{- end -}}
