{{- define "radius.versiontag" -}}
{{- .Chart.AppVersion -}}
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
Render the external target-cluster kubeconfig volume, mount, and environment for
recipe-executing pods.

When global.targetCluster.enabled is true, recipe execution (output resources in
applications-rp, the Terraform kubernetes provider in dynamic-rp, and the Bicep
extension via the Deployment Engine) targets the external cluster described by a
kubeconfig instead of the control-plane cluster. The Secret holding the kubeconfig
is owned outside the chart (for example a CI workflow that mints and refreshes it).
When disabled, nothing is rendered and behavior is unchanged.

With authorization off or dryRun, every consumer mounts the kubeconfig: dryRun binds
no execution records for the broker to scope a token to. In enforce, only UCP's
credential broker mounts it; consumers receive short-lived target tokens from the
broker instead. Enforce with a target cluster therefore requires de.internalAuth.enabled: an engine
without the broker client would deploy with its standing control-plane permissions to the
control-plane cluster, so rendering fails rather than restoring a kubeconfig mount to the engine.

Usage (component is "ucp", "rp", "dynamic-rp", or "de"). UCP needs the env too: the broker
compares the target's kube-system UID with the control-plane cluster's only when it is set:
  {{- include "radius.targetCluster.volume" (dict "root" . "component" "rp") | nindent 8 }}
  {{- include "radius.targetCluster.volumeMount" (dict "root" . "component" "rp") | nindent 8 }}
  {{- include "radius.targetCluster.env" (dict "root" . "component" "rp") | nindent 8 }}
"radius.targetCluster.mounted" returns "true" when the component mounts the kubeconfig.
*/}}
{{- define "radius.targetCluster.mounted" -}}
{{- if .root.Values.global.targetCluster.enabled -}}
{{- $mode := include "radius.authz.mode" .root -}}
{{- if and (eq $mode "enforce") (ne (include "radius.de.internalAuth.enabled" .root) "true") -}}
{{- fail "global.targetCluster.enabled in enforce requires de.internalAuth.enabled: only an engine that deploys with broker-issued target tokens reaches the target cluster" -}}
{{- end -}}
{{- if eq .component "ucp" | ternary (eq $mode "enforce") (ne $mode "enforce") -}}
true
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "radius.targetCluster.volume" -}}
{{- if include "radius.targetCluster.mounted" . -}}
- name: target-kubeconfig
  secret:
    secretName: {{ .root.Values.global.targetCluster.secretName }}
    # World-readable (0444) so the non-root containers can read the mounted
    # kubeconfig. Secret files are owned by root, so 0400 (root-only) would be
    # unreadable to a non-root process; the secret is already isolated to the pod,
    # so 0444 does not widen the real security boundary.
    defaultMode: 0444
{{- end -}}
{{- end -}}

{{- define "radius.targetCluster.volumeMount" -}}
{{- if include "radius.targetCluster.mounted" . -}}
- name: target-kubeconfig
  mountPath: {{ .root.Values.global.targetCluster.mountPath }}
  readOnly: true
{{- end -}}
{{- end -}}

{{- define "radius.targetCluster.env" -}}
{{- if include "radius.targetCluster.mounted" . -}}
- name: RADIUS_TARGET_KUBECONFIG
  value: "{{ .root.Values.global.targetCluster.mountPath }}/{{ .root.Values.global.targetCluster.secretKey }}"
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
{{- if not $host -}}
{{- $external := dig "external" dict (.Values.database | default dict) -}}
{{- if or (ne (dig "authMode" "" $external | default "password" | toString) "password") (dig "azure" "user" "" $external) (dig "azure" "clientId" "" $external | toString) -}}
{{- fail "database.external.authMode and database.external.azure apply only to an external server; set database.external.host" -}}
{{- end -}}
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
Returns how the resource providers sign in to the database: "password", or "azure" for a
Microsoft Entra token for an Azure identity. Fails rendering when the azure settings are incomplete.
The in-cluster server always uses a password.
*/}}
{{- define "radius.database.authMode" -}}
{{- if not (include "radius.database.externalHost" .) -}}
password
{{- else -}}
{{- $external := .Values.database.external -}}
{{- $mode := $external.authMode | default "password" | toString -}}
{{- if eq $mode "azure" -}}
{{- $azure := $external.azure | default dict -}}
{{- if $external.existingSecret -}}
{{- fail "database.external.existingSecret is not used with database.external.authMode=azure; unset it" -}}
{{- end -}}
{{- if ne ($external.sslmode | default "verify-full" | toString) "verify-full" -}}
{{- fail "database.external.authMode=azure requires database.external.sslmode=verify-full" -}}
{{- end -}}
{{- $user := required "database.external.azure.user is required when database.external.authMode=azure" $azure.user | toString -}}
{{- if not (regexMatch "^[A-Za-z0-9._-]+$" $user) -}}
{{- fail "database.external.azure.user may contain only letters, digits, '.', '_', and '-'" -}}
{{- end -}}
{{- $clientId := dig "clientId" "" $azure | toString -}}
{{- if and $clientId (not (regexMatch "^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$" $clientId)) -}}
{{- fail (printf "database.external.azure.clientId must be a GUID, got %q" $clientId) -}}
{{- end -}}
{{- $credential := $azure.credential | default "workloadIdentity" | toString -}}
{{- if eq $credential "workloadIdentity" -}}
{{- if not $clientId -}}
{{- fail "database.external.azure.clientId is required when database.external.azure.credential=workloadIdentity" -}}
{{- end -}}
{{- if not .Values.global.azureWorkloadIdentity.enabled -}}
{{- fail "database.external.azure.credential=workloadIdentity requires global.azureWorkloadIdentity.enabled=true" -}}
{{- end -}}
{{- else if ne $credential "managedIdentity" -}}
{{- fail (printf "database.external.azure.credential must be workloadIdentity or managedIdentity, got %q" $credential) -}}
{{- end -}}
azure
{{- else if eq $mode "password" -}}
{{- if or (dig "azure" "user" "" $external) (dig "azure" "clientId" "" $external | toString) -}}
{{- fail "database.external.azure.user and database.external.azure.clientId are used only with database.external.authMode=azure" -}}
{{- end -}}
password
{{- else -}}
{{- fail (printf "database.external.authMode must be password or azure, got %q" $mode) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Returns database.external.existingSecret, whose POSTGRES_PASSWORD key holds the password every
resource provider user shares on an external server, or "" when they sign in with a Microsoft
Entra token (authMode azure). An external server is not supported in enforce mode: the chart cannot
give each component its own credential there, or revoke provider logins.
*/}}
*/}}
{{- define "radius.database.externalSecretName" -}}
{{- if eq (include "radius.authz.mode" .) "enforce" -}}
{{- fail "database.external.host is not supported when global.rbac.enabled is true: enforce needs per-component credentials and provider login revocation, which only the in-cluster server provides" -}}
{{- end -}}
{{- if eq (include "radius.database.authMode" .) "password" -}}
{{- required "database.external.existingSecret is required when database.external.host is set" .Values.database.external.existingSecret | toString -}}
{{- end -}}
{{- end -}}

{{/*
Database configuration for a component: its URL and, for Microsoft Entra sign-in on an external
server, the azure settings. Arguments: (dict "root" $ "component" "applications-rp" "env" "POSTGRES_PASSWORD").
*/}}
{{- define "radius.database.postgresql" -}}
url: "{{ include "radius.database.url" . }}"
{{- if and (include "radius.database.externalHost" .root) (eq (include "radius.database.authMode" .root) "azure") }}
{{- $azure := .root.Values.database.external.azure }}
authMode: azure
azure:
  credential: {{ $azure.credential | default "workloadIdentity" | toString | quote }}
  {{- with dig "clientId" "" $azure | toString }}
  clientId: {{ . | quote }}
  {{- end }}
{{- end }}
{{- end -}}

{{/*
Returns the authorization mode (off, dryRun, or enforce) derived from global.rbac.
Fails rendering when dry run is combined with enforcement.
*/}}
{{- define "radius.authz.mode" -}}
{{- $rbac := .Values.global.rbac | default dict -}}
{{- range $setting := list "startupProof" "aggregationProof" -}}
{{- $legacy := get $rbac $setting -}}
{{- if $legacy -}}
{{- if or (not (kindIs "map" $legacy)) (get $legacy "enabled") (get $legacy "expectedTrustSHA256") -}}
{{- fail "legacy certificate startup proof configuration is unsupported; authenticated lifecycle observation is not available" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $_ := include "radius.authz.tls.provider" . -}}
{{- if and $rbac.enabled $rbac.dryRun -}}
{{- fail "global.rbac.dryRun=true cannot be combined with global.rbac.enabled=true: dry run is a preflight check for installations that are not yet enforcing. global.rbac.dryRun=true may be stored from an earlier install or upgrade. To enforce, also set global.rbac.dryRun=false; to keep the dry run, set global.rbac.enabled=false." -}}
{{- else if $rbac.dryRun -}}
{{- include "radius.internalAuth.protocolImages" . -}}
dryRun
{{- else if $rbac.enabled -}}
{{- include "radius.internalAuth.protocolImages" . -}}
enforce
{{- else -}}
off
{{- end -}}
{{- end -}}

{{/*
Fails in dryRun or enforce when an internal authentication participant overrides this chart's
own images, the only images Chart.yaml radius.io/internal-auth-protocol vouches for.
*/}}
{{- define "radius.internalAuth.protocolImages" -}}
{{- range $component := list (list "ucp" "ucpd") (list "rp" "applications-rp") (list "dynamicrp" "dynamic-rp") (list "controller" "controller") -}}
{{- $key := index $component 0 -}}
{{- $settings := index $.Values $key | default dict -}}
{{- if or (ne (toString (get $settings "image")) (index $component 1)) (ne (toString (get $settings "tag" | default "")) "") -}}
{{- fail (printf "%s.image/%s.tag override the chart's internal authentication protocol v1 images, which global.rbac.dryRun or global.rbac.enabled requires; remove them and use global.imageRegistry/global.imageTag to select this chart's images from another registry" $key $key) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* Reject retired or misspelled provider settings even when authorization is off. */}}
{{- define "radius.authz.tls.provider" -}}
{{- $rbac := .Values.global.rbac | default dict -}}
{{- if hasKey $rbac "tlsProvider" -}}
{{- fail "global.rbac.tlsProvider is not supported; use global.rbac.tls.provider" -}}
{{- end -}}
{{- if hasKey $rbac "mtls" -}}
{{- fail "global.rbac.mtls is retired; migrate explicitly to global.rbac.tls.provider" -}}
{{- end -}}
{{- $tls := $rbac.tls | default dict -}}
{{- $provider := "radius" -}}
{{- if hasKey $tls "provider" -}}
{{- $provider = $tls.provider -}}
{{- end -}}
{{- if not (has $provider (list "radius" "external")) -}}
{{- fail "global.rbac.tls.provider must be radius or external" -}}
{{- end -}}
{{- $provider -}}
{{- end -}}

{{/* Precondition for user-facing RBAC; callers opt in without changing defaults. */}}
{{- define "radius.authz.requireInternalAuth" -}}
{{- if eq (include "radius.authz.mode" .) "off" -}}
{{- fail "user RBAC requires internal authentication for Radius and the deployment engine; set global.rbac.dryRun=true or global.rbac.enabled=true" -}}
{{- end -}}
{{- end -}}

{{/* DE follows the global mode; validate saved opt-in values during migration. */}}
{{- define "radius.de.internalAuth.enabled" -}}
{{- range $gate := list "ucpMTLS" "externalIdentity" -}}
{{- $legacy := index $.Values.de $gate | default dict -}}
{{- if $legacy.enabled -}}
{{- fail (printf "de.%s.enabled is retired; select a token-capable engine image and migrate explicitly to de.internalAuth.enabled" $gate) -}}
{{- end -}}
{{- end -}}
{{- $settings := .Values.de.internalAuth | default dict -}}
{{- $enabled := ne (include "radius.authz.mode" .) "off" -}}
{{- if hasKey $settings "enabled" -}}
{{- if not (kindIs "bool" $settings.enabled) -}}
{{- fail "de.internalAuth.enabled must be a boolean" -}}
{{- end -}}
{{- if and $settings.enabled (not $enabled) -}}
{{- fail "de.internalAuth.enabled requires global.rbac.dryRun=true or global.rbac.enabled=true" -}}
{{- end -}}
{{- if and (not $settings.enabled) $enabled -}}
{{- fail "de.internalAuth.enabled=false is incompatible with a non-Off global authorization mode; remove the stored value with rad upgrade kubernetes --set de.internalAuth.enabled=null" -}}
{{- end -}}
{{- end -}}
{{- $enabled -}}
{{- end -}}

{{/*
Returns the Kubernetes API endpoint the deployment engine uses to fetch ServiceAccount signing
keys. The engine verifies it against the in-cluster CA, so an override must be an https URL whose
host the API server certificate covers.
*/}}
{{- define "radius.de.internalAuth.apiServer" -}}
{{- $settings := .Values.de.internalAuth | default dict -}}
{{- $endpoint := "" -}}
{{- if hasKey $settings "apiServer" -}}
{{- $endpoint = $settings.apiServer -}}
{{- end -}}
{{- /* Check the type first: default would replace false or 0 with the built-in URL. */ -}}
{{- if and (not (kindIs "invalid" $endpoint)) (not (kindIs "string" $endpoint)) -}}
{{- fail "de.internalAuth.apiServer must be a string" -}}
{{- end -}}
{{- $endpoint = $endpoint | default "https://kubernetes.default.svc:443" -}}
{{- $url := urlParse $endpoint -}}
{{- $port := trimPrefix (ternary (printf "[%s]" $url.hostname) $url.hostname (contains ":" $url.hostname)) $url.host -}}
{{- $validPort := or (empty $port) (and (regexMatch "^:[0-9]{1,5}$" $port) (lt 0 (atoi (trimPrefix ":" $port))) (le (atoi (trimPrefix ":" $port)) 65535)) -}}
{{- if or (ne $url.scheme "https") (empty $url.hostname) (not $validPort) (not (empty $url.userinfo)) (not (empty $url.query)) (not (empty $url.fragment)) (not (has $url.path (list "" "/"))) -}}
{{- fail "de.internalAuth.apiServer must be an https URL with only a host and optional port" -}}
{{- end -}}
{{- $endpoint -}}
{{- end -}}

{{/* Returns and validates the deployment-engine persistence mode. */}}
{{- define "radius.de.persistence.mode" -}}
{{- $settings := .Values.de.persistence | default dict -}}
{{- $mode := "Volatile" -}}
{{- if hasKey $settings "mode" -}}
{{- $mode = $settings.mode -}}
{{- end -}}
{{- if not (kindIs "string" $mode) -}}
{{- fail "de.persistence.mode must be a string" -}}
{{- end -}}
{{- if not (has $mode (list "Volatile" "Kubernetes")) -}}
{{- fail "de.persistence.mode must be Volatile or Kubernetes" -}}
{{- end -}}
{{- if and (eq $mode "Kubernetes") (eq (.Values.de.image | default "deployment-engine") "deployment-engine") (empty .Values.de.tag) -}}
{{- fail "de.persistence.mode=Kubernetes requires an explicitly selected compatible engine image via de.image or de.tag" -}}
{{- end -}}
{{- $mode -}}
{{- end -}}

{{/* Returns the stable Kubernetes state Secret name. */}}
{{- define "radius.de.persistence.stateSecretName" -}}
{{- $settings := .Values.de.persistence | default dict -}}
{{- $name := $settings.stateSecretName | default "deployment-engine-state" -}}
{{- if not (kindIs "string" $name) -}}
{{- fail "de.persistence.stateSecretName must be a string" -}}
{{- end -}}
{{- if or (gt (len $name) 253) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" $name)) -}}
{{- fail "de.persistence.stateSecretName must be a valid Kubernetes Secret name" -}}
{{- end -}}
{{- $name -}}
{{- end -}}

{{/* Returns the required existing encryption-key Secret name in Kubernetes mode. */}}
{{- define "radius.de.persistence.encryptionKeySecretName" -}}
{{- $settings := .Values.de.persistence | default dict -}}
{{- $name := $settings.encryptionKeySecretName | default "" -}}
{{- if not (kindIs "string" $name) -}}
{{- fail "de.persistence.encryptionKeySecretName must be a string" -}}
{{- end -}}
{{- if and (eq (include "radius.de.persistence.mode" .) "Kubernetes") (empty $name) -}}
{{- fail "de.persistence.encryptionKeySecretName is required when de.persistence.mode=Kubernetes" -}}
{{- end -}}
{{- if and (not (empty $name)) (or (gt (len $name) 253) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" $name))) -}}
{{- fail "de.persistence.encryptionKeySecretName must be a valid Kubernetes Secret name" -}}
{{- end -}}
{{- if and (eq (include "radius.de.persistence.mode" .) "Kubernetes") (eq $name (include "radius.de.persistence.stateSecretName" .)) -}}
{{- fail "de.persistence.encryptionKeySecretName must differ from de.persistence.stateSecretName" -}}
{{- end -}}
{{- $name -}}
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
{{- list "ucp" "applications-rp" "dynamic-rp" "bicep-de" "controller" "dashboard" "database" "radius-api-readiness" "pre-upgrade" "radius-recipe" | toJson -}}
{{- end -}}

{{- define "radius.authz.controlPlaneSecrets" -}}
{{- $secrets := list "database-secret" "database-ucp" "database-applications-rp" "database-dynamic-rp" -}}
{{- if include "radius.database.externalHost" . -}}
{{- with include "radius.database.externalSecretName" . -}}
{{- $secrets = append $secrets . -}}
{{- end -}}
{{- end -}}
{{- $secrets = concat $secrets (list "radius-encryption-key" "radius-aws-fingerprint-key" "radius-execution-slot-key" "ucp-cert" "ucp-apiserver-tls" "radius-ca" "radius-apiserver-ca" "radius-apiserver-trust" .Values.global.rootCA.secretName .Values.global.targetCluster.secretName) -}}
{{- if ne (include "radius.authz.mode" .) "off" -}}
{{- $c := .Values.global.rbac.certificates | default dict -}}
{{- if and (eq (include "radius.authz.certificates.mode" .) "caSecret") $c.caSecret -}}{{- $secrets = append $secrets $c.caSecret -}}{{- end -}}
{{- end -}}
{{- range include "radius.authz.spiffe.receivers" . | fromJsonArray -}}
{{- $secrets = append $secrets (printf "%s-spiffe" .) -}}
{{- end -}}
{{- $secrets | uniq | toJson -}}
{{- end -}}

{{/*
Name of the Secret holding UCP's aggregated API server certificate. When the authorization mode is
not off, cert-manager issues it from radius-apiserver-issuer into ucp-apiserver-tls; otherwise the
chart generates the ucp-cert Secret.
*/}}
{{- define "radius.ucp.apiServerSecretName" -}}
{{- if ne (include "radius.authz.mode" .) "off" -}}
{{- $snapshot := include "radius.lifecycleSnapshot" . | mustFromJson -}}
{{- dig "aggregation" "servingSecret" "ucp-apiserver-tls" $snapshot -}}
{{- else -}}
ucp-cert
{{- end -}}
{{- end -}}

{{/*
Annotations that cert-manager copies from secretTemplate onto the Secrets it issues for the chart's
CA, SPIFFE and UCP API server Certificates. rad deletes such a Secret after its Certificate is gone
only when these name this release, so it never deletes a private key another release or an
operator wrote.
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
{{- $parts := list $mode (include "radius.authz.podSecurityLevel" .) (include "radius.authz.identityConfig" .) (include "radius.authz.controlPlaneSecrets" .) -}}
{{- /* Hash the engine gate only when on, so a gate-off upgrade keeps the earlier checksum. */ -}}
{{- if eq (include "radius.de.internalAuth.enabled" .) "true" -}}
{{- $parts = append $parts "true" -}}
{{- end -}}
{{- $config = $parts | join "\n" -}}
{{- $aggregation := include "radius.authz.certificates.publicSource" (dict "root" . "plane" "aggregation") | fromJson -}}
{{- if $aggregation.bundle -}}
{{- $config = printf "%s\n%s" $config $aggregation.digest -}}
{{- end -}}
{{- if eq (include "radius.authz.tls.provider" .) "radius" -}}
{{- $internal := include "radius.authz.certificates.publicSource" (dict "root" . "plane" "internal") | fromJson -}}
{{- if $internal.bundle -}}
{{- $config = printf "%s\n%s" $config $internal.digest -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $config | sha256sum -}}
{{- end -}}

{{/*
Namespace of the per-environment template ServiceAccounts UCP creates (global/deployment-identities.yaml).
*/}}
{{- define "radius.authz.templateNamespace" -}}
{{- (((.Values.global.rbac | default dict).identities | default dict).templateNamespace | default "radius-deployers") -}}
{{- end -}}

{{/*
Rules of ClusterRole radius-template, as a YAML list. The chart renders it on the control-plane
cluster, and UCP creates it from the same rules on a target cluster (credentialBroker.kubernetes.
remoteTarget.provisioning), so the two stay identical.
*/}}
{{- define "radius.authz.templateRules" -}}
{{- $identities := (.Values.global.rbac | default dict).identities | default dict }}
{{- $verbs := list "get" "list" "watch" "create" "update" "patch" "delete" "deletecollection" }}
# Explicit namespaced core resources: a wildcard would include the namespace object itself,
# which RBAC treats as belonging to its own namespace.
- apiGroups: [""]
  resources:
    - configmaps
    - endpoints
    - events
    - persistentvolumeclaims
    - pods
    - pods/attach
    - pods/eviction
    - pods/exec
    - pods/log
    - pods/portforward
    - podtemplates
    - replicationcontrollers
    - replicationcontrollers/scale
    - secrets
    - serviceaccounts
    - serviceaccounts/token
    - services
  verbs: {{ $verbs | toJson }}
# Read-only access to the namespace object. Bound by a RoleBinding, it reaches only the bound
# namespace itself; the Kubernetes provider reads it before a namespaced save.
- apiGroups: [""]
  resources: ["namespaces"]
  verbs: ["get"]
# Applications RP applies a Role and RoleBinding for each container's service account. RBAC
# escalation checks still apply: without escalate or bind, a Role or RoleBinding may grant
# only permissions the template already holds in the same namespace.
- apiGroups: ["rbac.authorization.k8s.io"]
  resources: ["roles", "rolebindings"]
  verbs: ["create", "get", "update", "patch", "delete"]
- apiGroups:
    - apps
    - autoscaling
    - batch
    - coordination.k8s.io
    - discovery.k8s.io
    - events.k8s.io
    - networking.k8s.io
    - policy
  resources: ["*"]
  verbs: {{ $verbs | toJson }}
# Custom resources the resource providers render and deploy with this identity: gateways render a
# Contour HTTPProxy, Azure Key Vault volumes render a CSI SecretProviderClass, Dapr resources
# and their default recipes render a Dapr Component, and the default Radius.Compute/routes recipe
# renders a Gateway API route.
- apiGroups: ["projectcontour.io"]
  resources: ["httpproxies"]
  verbs: {{ $verbs | toJson }}
- apiGroups: ["secrets-store.csi.x-k8s.io"]
  resources: ["secretproviderclasses"]
  verbs: {{ $verbs | toJson }}
- apiGroups: ["dapr.io"]
  resources: ["components"]
  verbs: {{ $verbs | toJson }}
# The Kubernetes extension saves a route with a server-side apply patch, which Kubernetes also
# authorizes as create when the route does not exist yet, and reads it first when it checks a
# configuration ID; the Bicep driver deletes it as a recipe output. Neither lists, watches or
# updates routes. The recipe attaches the route to a Gateway it does not create, so the role gets
# no Gateway or ReferenceGrant.
- apiGroups: ["gateway.networking.k8s.io"]
  resources: ["httproutes", "tlsroutes", "tcproutes", "udproutes"]
  verbs: ["get", "create", "patch", "delete"]
{{- with $identities.templateAdditionalRules }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{/*
Namespaces where the providers keep control-plane state, as a JSON list: the release namespace and
radius-system, where Terraform state (tfstate-* Secrets and lock Leases) always lives.
*/}}
{{- define "radius.authz.controlPlaneNamespaces" -}}
{{- list .Release.Namespace "radius-system" | uniq | toJson -}}
{{- end -}}

{{/*
Kubernetes system namespaces, as a JSON list.
*/}}
{{- define "radius.authz.systemNamespaces" -}}
{{- list "kube-system" "kube-public" "kube-node-lease" | toJson -}}
{{- end -}}

{{/*
Workload resources radius-control-plane-isolation checks, as a JSON object from API group to
resource names. radius-control-plane-objects leaves creates and updates of these to that policy.
*/}}
{{- define "radius.authz.isolatedWorkloadResources" -}}
{{- dict "" (list "pods" "replicationcontrollers") "apps" (list "deployments" "statefulsets" "replicasets" "daemonsets") "batch" (list "jobs" "cronjobs") | toJson -}}
{{- end -}}

{{/*
Namespaces the providers may not write at all, as a JSON list: the template namespace, the
Kubernetes system namespaces and global.rbac.admission.protectedNamespaces. The control-plane
namespaces are excluded; radius-control-plane-objects limits provider writes there instead.
A release upgraded with --reuse-values from a chart without protectedNamespaces keeps the
cert-manager default; an explicit value, including an empty list, replaces it.
*/}}
{{- define "radius.authz.providerProtectedNamespaces" -}}
{{- $admission := (.Values.global.rbac | default dict).admission | default dict -}}
{{- $configured := list "cert-manager" -}}
{{- if hasKey $admission "protectedNamespaces" -}}
{{- $configured = $admission.protectedNamespaces | default list -}}
{{- end -}}
{{- $namespaces := concat (list (include "radius.authz.templateNamespace" .)) (include "radius.authz.systemNamespaces" . | fromJsonArray) $configured -}}
{{- $namespaces = without (uniq $namespaces) .Release.Namespace "radius-system" -}}
{{- $namespaces | toJson -}}
{{- end -}}

{{/*
Additional usernames whose requests the admission policy validates, as a JSON list. Empty by
default: the policy always checks the broker-issued template identities by username prefix
(radius.authz.templateIdentityPrefix), applications-rp and dynamic-rp.
*/}}
{{- define "radius.authz.applicationIdentities" -}}
{{- $admission := (.Values.global.rbac | default dict).admission | default dict -}}
{{- $admission.applicationIdentities | default list | toJson -}}
{{- end -}}

{{/*
Username prefix of every per-environment template identity UCP issues tokens for.
*/}}
{{- define "radius.authz.templateIdentityPrefix" -}}
{{- printf "system:serviceaccount:%s:radius-template-" (include "radius.authz.templateNamespace" .) -}}
{{- end -}}

{{/*
Pod volume names the authorization helpers add, as a JSON list. Values that name pod volumes must
not reuse them, or Kubernetes rejects the Deployment for duplicate volume names. The external
provider adds only the projected token volumes.
*/}}
{{- define "radius.authz.reservedVolumeNames" -}}
{{- $names := list -}}
{{- if eq (include "radius.authz.tls.provider" .) "radius" -}}
{{- $names = list "spiffe" "radius-ca" -}}
{{- end -}}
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
mounted there: the SPIFFE server certificate and the Radius CA bundle (radius provider only), and one
projected token per receiver.
*/}}
{{- define "radius.authz.reservedMountPaths" -}}
{{- $paths := dict -}}
{{- if eq (include "radius.authz.tls.provider" .) "radius" -}}
{{- $paths = dict (include "radius.authz.spiffe.mountPath" .) "the SPIFFE server certificate" (include "radius.authz.caBundle.mountPath" .) "the Radius CA bundle" -}}
{{- end -}}
{{- range include "radius.authz.spiffe.receivers" . | fromJsonArray -}}
{{- $_ := set $paths (printf "%s/%s" (include "radius.authz.tokens.mountPath" $) .) "a projected ServiceAccount token" -}}
{{- end -}}
{{- $paths | toJson -}}
{{- end -}}

{{/*
Fails rendering when an active global.rootCA.mountPath is a reserved authorization mount path, or
when an active global.targetCluster.mountPath or kubeconfig file (mountPath/secretKey) is a
reserved authorization mount path. In dryRun the kubeconfig is mounted into the consumers, and in
enforce into UCP, so every authorization mount path is reserved, and the kubeconfig
mount may not contain or sit inside one. Kubernetes rejects a duplicate container mount, a
kubeconfig path that is a mounted directory cannot be loaded, and nested mounts would shadow or
break one another.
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
{{- $reserved := include "radius.authz.reservedMountPaths" . | fromJson -}}
{{- $mountPath := toString .Values.global.targetCluster.mountPath -}}
{{- $path := clean $mountPath -}}
{{- if hasKey $reserved $path -}}
{{- fail (printf "global.targetCluster.mountPath must not be %q: Radius authorization mounts %s there" $mountPath (get $reserved $path)) -}}
{{- end -}}
{{- $file := clean (printf "%s/%s" $mountPath (toString .Values.global.targetCluster.secretKey)) -}}
{{- if hasKey $reserved $file -}}
{{- fail (printf "global.targetCluster.mountPath and secretKey must not resolve to %q: Radius authorization mounts %s there" $file (get $reserved $file)) -}}
{{- end -}}
{{- range $reservedPath, $what := $reserved -}}
{{- if or (hasPrefix (printf "%s/" $path) $reservedPath) (hasPrefix (printf "%s/" $reservedPath) $path) -}}
{{- fail (printf "global.targetCluster.mountPath must not be %q: it overlaps %q, where Radius authorization mounts %s" $mountPath $reservedPath $what) -}}
{{- end -}}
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
the key. Likewise fails when the active database.external.existingSecret is any of those Secrets:
cert-manager would write the key into the Secret that holds the database password.
Check shared mounts even when issuance is disabled: a prior release's Secret can survive rollback.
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
  "ucp-cert" "the chart writes UCP's legacy API server certificate and key to that Secret"
  "radius-ca" "cert-manager writes the Radius CA certificate and signing key to that Secret"
  "radius-apiserver-ca" "cert-manager writes the UCP API server CA certificate and signing key to that Secret"
  "ucp-apiserver-tls" "cert-manager writes UCP's API server certificate and key to that Secret" -}}
{{- $certificates := (.Values.global.rbac | default dict).certificates | default dict -}}
{{- if and (ne (include "radius.authz.mode" .) "off") (has $certificates.mode (list "caSecret" "issuerRef")) -}}
{{- $_ := set $reserved "radius-apiserver-trust" "the chart publishes only the aggregation CA in that Secret" -}}
{{- range $i, $pullSecret := .Values.global.imagePullSecrets -}}
{{- if and (kindIs "map" $pullSecret) (eq (toString $pullSecret.name) "radius-apiserver-trust") -}}
{{- fail (printf "global.imagePullSecrets[%d].name must not be %q: the chart publishes only the aggregation CA in that Secret" $i $pullSecret.name) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if and (eq (toString $certificates.mode) "caSecret") (kindIs "string" $certificates.caSecret) (not (hasKey $reserved $certificates.caSecret)) -}}
{{- $_ := set $reserved $certificates.caSecret "that Secret holds the operator's CA signing key" -}}
{{- end -}}
{{- range $shared -}}
{{- if hasKey $reserved (index . 1) -}}
{{- fail (printf "%s must not be %q: %s" (index . 0) (index . 1) (get $reserved (index . 1))) -}}
{{- end -}}
{{- end -}}
{{- range $receiver := include "radius.authz.spiffe.allReceivers" . | fromJsonArray -}}
{{- range $shared -}}
{{- if eq (index . 1) (printf "%s-spiffe" $receiver) -}}
{{- fail (printf "%s must not be %q: cert-manager writes %s's SPIFFE server certificate and key to that Secret" (index . 0) (index . 1) $receiver) -}}
{{- end -}}
{{- end -}}
{{- $_ := set $reserved (printf "%s-spiffe" $receiver) (printf "cert-manager writes %s's SPIFFE server certificate and key to that Secret" $receiver) -}}
{{- end -}}
{{- if ne (include "radius.authz.mode" .) "off" -}}
{{- range $i, $pullSecret := .Values.global.imagePullSecrets -}}
{{- if kindIs "map" $pullSecret -}}
{{- $name := toString $pullSecret.name -}}
{{- if hasKey $reserved $name -}}
{{- fail (printf "global.imagePullSecrets[%d].name must not be %q: %s, so the key would be written into the registry Secret that pods pull images with" $i $name (get $reserved $name)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if and .Values.database.enabled (include "radius.database.externalHost" .) -}}
{{- $dbSecret := toString .Values.database.external.existingSecret -}}
{{- if hasKey $reserved $dbSecret -}}
{{- fail (printf "database.external.existingSecret must not be %q: %s, so the key would be written into the database credential Secret" $dbSecret (get $reserved $dbSecret)) -}}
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
{{- /* Omitted means radius. Images built before the field existed decode this block strictly, so emit it only when needed. */ -}}
{{- if eq (include "radius.authz.tls.provider" .) "external" -}}
tlsProvider: "external"
{{ end -}}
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
Renders global.rbac.namespaceMappings when the authorization mode is not off. Fields are rendered
explicitly because toYaml prints Helm's float-decoded integers as 1e+06.
*/}}
{{- define "radius.authz.namespaceMappingsConfig" -}}
{{- $mappings := (.Values.global.rbac | default dict).namespaceMappings -}}
{{- if and (ne (include "radius.authz.mode" .) "off") $mappings }}
controlPlaneNamespace: {{ .Release.Namespace | quote }}
namespaceMappings:
{{- range $namespace := keys $mappings | sortAlpha }}
{{- $mapping := get $mappings $namespace }}
  {{ $namespace | quote }}:
    revision: {{ $mapping.revision | int64 }}
    {{- with $mapping.resourceGroups }}
    resourceGroups: {{ toJson . }}
    {{- end }}
    {{- with $mapping.environments }}
    environments: {{ toJson . }}
    {{- end }}
{{- end }}
{{- end }}
{{- end -}}

{{/*
Renders the authorization config for UCP and the controller: the shared block plus the mappings.
*/}}
{{- define "radius.authz.controllerServerConfig" -}}
{{- include "radius.authz.serverConfig" . }}
{{- with include "radius.authz.namespaceMappingsConfig" . | trim }}
{{ . | indent 2 }}
{{- end }}
{{- end -}}

{{/*
Renders the administrator-trusted global.rbac.gitopsSources for the controller only, when the
authorization mode is not off. Each entry pins a Flux GitRepository by namespace, name and URL to
the namespaces it may write. controlPlaneNamespace is rendered here only when the namespace
mappings do not already render it. Fields are rendered explicitly for the integer revision.
*/}}
{{- define "radius.authz.gitopsSourcesConfig" -}}
{{- $sources := (.Values.global.rbac | default dict).gitopsSources -}}
{{- if and (ne (include "radius.authz.mode" .) "off") $sources }}
{{- if not (include "radius.authz.namespaceMappingsConfig" . | trim) }}
controlPlaneNamespace: {{ .Release.Namespace | quote }}
{{- end }}
gitopsSources:
{{- range $source := $sources }}
- namespace: {{ $source.namespace | quote }}
  name: {{ $source.name | quote }}
  url: {{ $source.url | quote }}
  revision: {{ $source.revision | int64 }}
  destinations: {{ toJson $source.destinations }}
{{- end }}
{{- end }}
{{- end -}}

{{/*
Renders the controller authorization config: the UCP and controller block plus the GitOps sources.
*/}}
{{- define "radius.authz.fluxControllerServerConfig" -}}
{{- include "radius.authz.controllerServerConfig" . }}
{{- with include "radius.authz.gitopsSourcesConfig" . | trim }}
{{ . | indent 2 }}
{{- end }}
{{- end -}}

{{/*
UCP's internal listener origin, with no path. Used only when the authorization mode is not off.
*/}}
{{- define "radius.ucp.internalOrigin" -}}
{{ if eq (include "radius.authz.tls.provider" .) "radius" }}https{{ else }}http{{ end }}://ucp.{{ .Release.Namespace }}.svc:9444
{{- end -}}

{{/*
Per-component PostgreSQL credentials. Each component has its own role, database and Secret
(database-<component>, key "password"). An existing Secret's password is kept on upgrade.
Arguments: (dict "root" $ "component" "applications-rp").
*/}}
{{- define "radius.database.components" -}}
{{- list "ucp" "applications-rp" "dynamic-rp" | toJson -}}
{{- end -}}

{{- define "radius.database.secretName" -}}
database-{{ . }}
{{- end -}}

{{- define "radius.database.role" -}}
{{ . | replace "-" "_" }}
{{- end -}}

{{- define "radius.database.passwordEnv" -}}
{{ . | replace "-" "_" | upper }}_DATABASE_PASSWORD
{{- end -}}

{{/*
PostgreSQL URL for a component, with its password read from the named variable. The optional
"database" names another component whose database the component's role connects to.
Arguments: (dict "root" $ "component" "applications-rp" "env" "POSTGRES_PASSWORD" ["database" "dynamic-rp"]).
*/}}
{{- define "radius.database.url" -}}
{{- $role := include "radius.database.role" .component -}}
{{- $db := include "radius.database.role" (.database | default .component) -}}
{{- if include "radius.database.externalHost" .root -}}
{{- $_ := include "radius.database.externalSecretName" .root -}}
{{- $external := .root.Values.database.external -}}
{{- if eq (include "radius.database.authMode" .root) "azure" -}}
postgresql://{{ $external.azure.user }}@{{ $external.host }}:{{ $external.port | default 5432 }}/{{ $db }}?sslmode=verify-full
{{- else -}}
postgresql://{{ $role }}:${{ "{" }}{{ .env }}{{ "}" }}@{{ $external.host }}:{{ $external.port | default 5432 }}/{{ $db }}?sslmode={{ $external.sslmode | default "verify-full" }}
{{- end -}}
{{- else -}}
postgresql://{{ $role }}:${{ "{" }}{{ .env }}{{ "}" }}@database.{{ .root.Release.Namespace }}:5432/{{ $db }}?sslmode=disable
{{- end -}}
{{- end -}}

{{/*
Environment entry that reads a component's PostgreSQL password into the named variable. Only
enforce mode uses the per-component Secrets. In off and dryRun modes every component reads the
shared credential that earlier charts used: database-secret for the in-cluster server, so a rollback
to such a chart keeps database access, or the existingSecret for an external server. With Microsoft
Entra sign-in (authMode azure) there is no password, so the entry is empty.
Arguments: (dict "root" $ "component" "applications-rp" "env" "POSTGRES_PASSWORD").
*/}}
{{- define "radius.database.passwordEnvEntry" -}}
{{- if not (and (include "radius.database.externalHost" .root) (not (include "radius.database.externalSecretName" .root))) -}}
- name: {{ .env }}
  valueFrom:
    secretKeyRef:
{{- if include "radius.database.externalHost" .root }}
      name: {{ include "radius.database.externalSecretName" .root | quote }}
      key: POSTGRES_PASSWORD
{{- else if ne (include "radius.authz.mode" .root) "enforce" }}
      name: database-secret
      key: POSTGRES_PASSWORD
{{- else }}
      name: {{ include "radius.database.secretName" .component }}
      key: password
{{- end }}
{{- end -}}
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
    endpoint: "{{ include "radius.ucp.internalOrigin" . }}/apis/api.ucp.dev/v1alpha3"
  # Providers reach their store, queue and cloud credentials only through UCP's data-access service.
  dataAccessEndpoint: "{{ include "radius.ucp.internalOrigin" . }}"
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
{{- if and (ne (include "radius.authz.mode" .) "off") (eq (include "radius.authz.tls.provider" .) "radius") }}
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
{{- if and (ne (include "radius.authz.mode" .) "off") (eq (include "radius.authz.tls.provider" .) "radius") }}
{{- include "radius.authz.validateVolumeNames" . }}
{{- include "radius.authz.validateMountPaths" . }}
{{- $source := include "radius.authz.certificates.publicSource" (dict "root" . "plane" "internal") | fromJson }}
- name: radius-ca
  {{- if eq $source.kind "ConfigMap" }}
  configMap:
    name: {{ $source.name }}
  {{- else }}
  secret:
    secretName: {{ $source.name }}
  {{- end }}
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

{{- define "radius.authz.spiffe.allReceivers" -}}
{{- list "ucp" "applications-rp" "dynamic-rp" "bicep-de" | toJson -}}
{{- end -}}

{{/*
Components that receive internal calls and get a SPIFFE server certificate, as a JSON list.
*/}}
{{- define "radius.authz.spiffe.receivers" -}}
{{- $receivers := include "radius.authz.spiffe.allReceivers" . | fromJsonArray -}}
{{- if ne (include "radius.de.internalAuth.enabled" .) "true" -}}
{{- $receivers = without $receivers "bicep-de" -}}
{{- end -}}
{{- $receivers | toJson -}}
{{- end -}}

{{/*
Renders the server certificate volume mount for a receiver container when the authorization mode
is not off.
*/}}
{{- define "radius.authz.spiffe.volumeMount" -}}
{{- if and (ne (include "radius.authz.mode" .) "off") (eq (include "radius.authz.tls.provider" .) "radius") }}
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
{{- if and (ne (include "radius.authz.mode" .root) "off") (eq (include "radius.authz.tls.provider" .root) "radius") }}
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
