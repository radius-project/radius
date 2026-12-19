{{/*
Only the lifecycle publishes initial public sources. A full Helm apply cannot
skip that stage or change a pending transaction. Completed journals are history,
not an override of a subsequent CA lifecycle.
*/}}
{{- define "radius.initialCertificateGuard" -}}
{{- $journal := lookup "v1" "ConfigMap" .Release.Namespace "radius-certificate-bootstrap" -}}
{{- $namespace := lookup "v1" "Namespace" "" .Release.Namespace -}}
{{- include "radius.initialCertificateGuardForState" (dict "root" . "journal" $journal "namespace" $namespace) -}}
{{- end -}}

{{- define "radius.initialCertificateGuardForState" -}}
{{- $journal := .journal -}}
{{- $namespace := .namespace -}}
{{- $ := .root -}}
{{- with .root -}}
{{- if and (not $journal) (hasKey (dig "metadata" "annotations" (dict) $namespace) "radius.io/certificate-bootstrap") -}}
{{- fail "Initial certificate bootstrap intent without its journal: retry the matching rad install before applying the chart." -}}
{{- end -}}
{{- if $journal -}}
{{- if or (empty $journal.metadata.uid) (empty $journal.metadata.resourceVersion)
    $journal.metadata.deletionTimestamp (not (empty $journal.metadata.ownerReferences))
    (ne (index ($journal.metadata.labels | default dict) "radius.io/trust-owner" | default "") .Release.Name)
    (ne (len ($journal.data | default dict)) 1) (not (empty $journal.binaryData)) -}}
{{- fail "Initial certificate journal has invalid ownership or identity." -}}
{{- end -}}
{{- $state := index $journal.data "state.json" | mustFromJson -}}
{{- $fields := list "version" "id" "namespace" "namespaceUID" "release" "mode" "provider" "phase" "chartSHA256" "intentSHA256" "valuesSHA256" "roots" "anchors" "sources" "issuers" -}}
{{- if ne (len $state) (len $fields) -}}{{- fail "Initial certificate journal has an unsupported field set." -}}{{- end -}}
{{- range $key, $_ := $state -}}
{{- if not (has $key $fields) -}}{{- fail "Initial certificate journal has an unknown field." -}}{{- end -}}
{{- end -}}
{{- if or (not (has (int $state.version) (list 1 2))) (empty $state.id)
    (ne $state.namespace .Release.Namespace) (ne $state.release .Release.Name)
    (not (has $state.mode (list "selfSigned" "caSecret" "issuerRef")))
    (not (has $state.provider (list "radius" "external")))
    (not (has $state.phase (list "preparing" "published" "complete"))) -}}
{{- fail "Initial certificate journal has an unsupported schema or identity." -}}
{{- end -}}
{{- if and (eq (int $state.version) 2) (or (ne $state.phase "complete") (ne $state.mode "selfSigned")) -}}
{{- fail "Renewable bootstrap schema requires completed selfSigned state." -}}
{{- end -}}
{{- if or (empty $namespace) (ne $namespace.metadata.uid $state.namespaceUID) -}}
{{- fail "Initial certificate namespace identity changed." -}}
{{- end -}}
{{- if and (eq $state.phase "complete") (eq $state.mode "selfSigned") (eq (dig "internal" "kind" "" $state.sources) "ConfigMap") (not (lookup "v1" "ConfigMap" .Release.Namespace "radius-ca-rotation")) -}}
{{- $pin := $state.sources.internal -}}
{{- $source := lookup "v1" "ConfigMap" .Release.Namespace "radius-mtls-ca" -}}
{{- $signer := $state.anchors.internal.signer -}}
{{- $secret := lookup "v1" "Secret" .Release.Namespace $signer.name -}}
{{- if or (ne $pin.name "radius-mtls-ca") (not $pin.uid) (ne (dig "metadata" "uid" "" $source) $pin.uid)
    (ne (dig "metadata" "uid" "" $secret) $signer.uid) (not $secret) (not $source)
    (ne (dig "data" "ca.crt" "" $source) (b64dec $pin.bundle))
    (ne (include "radius.caSet" (b64dec $pin.bundle)) (include "radius.caSet" (dig "data" "ca.crt" "" $secret | b64dec))) -}}
{{- fail "Historical bootstrap ConfigMap or signer changed; restore the recorded internal trust source." -}}
{{- end -}}
{{- end -}}
{{- if ne $state.phase "complete" -}}
{{- if ne $state.phase "published" -}}
{{- fail "Finish initial certificate public-source publication before applying the full chart." -}}
{{- end -}}
{{- if or (eq (include "radius.authz.mode" .) "off")
    (ne (include "radius.authz.certificates.mode" .) $state.mode)
    (ne (include "radius.authz.tls.provider" .) $state.provider)
    (ne (sha256sum (toJson .Values)) $state.valuesSHA256) -}}
{{- fail "Initial certificate retry changed its recorded values or provider." -}}
{{- end -}}
{{- $planes := list "aggregation" -}}
{{- if eq $state.provider "radius" -}}{{- $planes = append $planes "internal" -}}{{- end -}}
{{- if or (ne (len $state.sources) (len $planes)) (ne (len $state.anchors) (len $planes)) -}}
{{- fail "Initial certificate publication is incomplete." -}}
{{- end -}}
{{- range $plane := $planes -}}
{{- $pin := index $state.sources $plane -}}
{{- if and (eq $plane "internal") (eq $state.mode "selfSigned") -}}
{{- $signer := (index $state.anchors $plane).signer -}}
{{- $live := lookup "v1" "Secret" $.Release.Namespace $signer.name -}}
{{- if or (not $live) (ne $live.metadata.uid $signer.uid) (ne $live.metadata.resourceVersion $signer.resourceVersion)
    (ne (include "radius.caSet" (dig "data" "ca.crt" "" $live | b64dec)) (include "radius.caSet" (b64dec $pin.bundle))) -}}
{{- fail "Initial internal trust must exactly match the pinned signer Secret ca.crt; restore the recorded source." -}}
{{- end -}}
{{- if eq $pin.kind "Secret" -}}
{{- if or (ne $pin.name "radius-ca") (ne $pin.uid $signer.uid) (ne $pin.name $signer.name) (ne $pin.bundle (index $state.anchors $plane).ca) (ne (sha256sum (b64dec $pin.bundle)) $pin.sha256) -}}
{{- fail "Initial internal trust source is not the recorded signer Secret." -}}
{{- end -}}
{{- continue -}}
{{- end -}}
{{- end -}}
{{- $kind := "Secret" -}}{{- $name := "radius-apiserver-trust" -}}
{{- if eq $plane "internal" -}}{{- $kind = "ConfigMap" -}}{{- $name = "radius-mtls-ca" -}}{{- end -}}
{{- $source := lookup "v1" $kind $.Release.Namespace $name -}}
{{- $annotations := dig "metadata" "annotations" (dict) $source -}}
{{- $actual := index ($source.data | default dict) "ca.crt" | default "" -}}
{{- if eq $kind "Secret" -}}{{- $actual = b64dec $actual -}}{{- end -}}
{{- if or (empty $source) (ne $pin.name $name) (ne $pin.kind $kind)
    (empty $pin.uid) (ne $source.metadata.uid $pin.uid)
    $source.metadata.deletionTimestamp (not (empty $source.metadata.ownerReferences))
    (ne (index $annotations "radius.io/certificate-bootstrap" | default "") $journal.metadata.uid)
    (ne (index $annotations "radius.io/certificate-mode" | default "") $state.mode)
    (ne (index $annotations "meta.helm.sh/release-name" | default "") $.Release.Name)
    (ne (index $annotations "meta.helm.sh/release-namespace" | default "") $.Release.Namespace)
    (ne (index ($source.metadata.labels | default dict) "app.kubernetes.io/managed-by" | default "") "Helm")
    (ne (index $annotations "helm.sh/resource-policy" | default "") "keep")
    (ne (len ($source.data | default dict)) 1) (not (empty $source.binaryData))
    (empty $actual) (ne $actual (b64dec $pin.bundle))
    (ne (sha256sum $actual) $pin.sha256)
    (ne $actual (b64dec (index $state.anchors $plane).ca)) -}}
{{- fail "Initial certificate public-source identity or exact contents changed." -}}
{{- end -}}
{{- if and (eq $kind "Secret") (or (ne $source.type "Opaque") (ne (index $annotations "cert-manager.io/allow-direct-injection" | default "") "true")) -}}
{{- fail "Initial aggregation source must remain a public-only injectable Secret." -}}
{{- end -}}
{{- end -}}
{{- range $key, $pin := $state.roots -}}
{{- $parts := splitList "/" $key -}}
{{- if or (ne (len $parts) 3) (ne (first $parts) "cert-manager.io") -}}{{- fail "Invalid initial root reference." -}}{{- end -}}
{{- $kind := "Certificate" -}}
{{- if eq (index $parts 1) "issuers" -}}{{- $kind = "Issuer" -}}{{- end -}}
{{- $object := lookup "cert-manager.io/v1" $kind $.Release.Namespace (index $parts 2) -}}
{{- if or (empty $object) (ne $object.metadata.uid $pin.uid)
    (ne (sha256sum (toJson $object.spec)) $pin.specSHA256)
    (ne (index ($object.metadata.annotations | default dict) "radius.io/certificate-bootstrap" | default "") $journal.metadata.uid) -}}
{{- fail "Initial root identity or configuration changed." -}}
{{- end -}}
{{- end -}}
{{- range $_, $pin := $state.issuers -}}
{{- /* The persisted Go reference uses Kind and Name, unlike Helm values. */ -}}
{{- $object := lookup "cert-manager.io/v1" $pin.reference.Kind $pin.namespace $pin.reference.Name -}}
{{- if or (empty $object) (ne $object.metadata.uid $pin.uid) (ne $object.metadata.resourceVersion $pin.resourceVersion)
    (ne (sha256sum (toJson $object.spec)) $pin.specSHA256) -}}
{{- fail "Initial external issuer identity or configuration changed." -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
The CA roots that a completed selfSigned bootstrap pins, as a JSON list of
"<resource>/<name>" keys. With authorization Off the release keeps declaring
them, so Helm keeps the CA that turning authorization on again reuses.
*/}}
{{- define "radius.retainedCertificateRoots" -}}
{{- $roots := list -}}
{{- if eq (include "radius.authz.mode" .) "off" -}}
{{- $journal := lookup "v1" "ConfigMap" .Release.Namespace "radius-certificate-bootstrap" -}}
{{- if $journal -}}
{{- $state := index ($journal.data | default dict) "state.json" | default "{}" | mustFromJson -}}
{{- if and (eq ($state.phase | default "") "complete") (eq ($state.mode | default "") "selfSigned") -}}
{{- range $key, $_ := $state.roots -}}
{{- $roots = append $roots (trimPrefix "cert-manager.io/" $key) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $roots | sortAlpha | toJson -}}
{{- end -}}
