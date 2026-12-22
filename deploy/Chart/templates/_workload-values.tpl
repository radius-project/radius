{{- define "radius.validateNetworkPolicyValues" -}}
{{- if and .Values.networkPolicies.enabled (not .Values.networkPolicies.controlPlaneCIDRs) -}}
{{- fail "networkPolicies.enabled=true requires networkPolicies.controlPlaneCIDRs to be set to the cluster's node/control-plane CIDR(s) so the Kubernetes API server can reach UCP on :9443. Set networkPolicies.controlPlaneCIDRs, or set networkPolicies.enabled=false to install without these policies." -}}
{{- end -}}
{{- end -}}

{{- define "radius.validateTerraformPath" -}}
{{- if ne (index .root.Values .component).terraform.path "/terraform" -}}
{{- fail (printf "%s.terraform.path must be \"/terraform\" -- the runtime configmap (deploy/Chart/templates/%s/configmaps.yaml) and pkg/recipes/terraform/install.go both hard-code /terraform, so overriding the mount path produces an inconsistent deployment and silently breaks Terraform execution/caching." .component .directory) -}}
{{- end -}}
{{- end -}}

{{- define "radius.validateBuildKitValues" -}}
{{- if .Values.dynamicrp.buildkit.enabled -}}
{{- $maxParallelism := .Values.dynamicrp.buildkit.maxParallelism -}}
{{- $maxParallelismError := "dynamicrp.buildkit.maxParallelism must be an integer between 1 and 2147483647" -}}
{{- if not (or (kindIs "int" $maxParallelism) (kindIs "int64" $maxParallelism) (kindIs "float64" $maxParallelism)) -}}
{{- fail $maxParallelismError -}}
{{- end -}}
{{- $maxParallelismFloat := float64 $maxParallelism -}}
{{- if or (lt $maxParallelismFloat 1.0) (gt $maxParallelismFloat 2147483647.0) (ne $maxParallelismFloat (floor $maxParallelismFloat)) -}}
{{- fail $maxParallelismError -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "radius.validateMetricsPort" -}}
{{- $value := .Values.global.prometheus.port -}}
{{- $invalid := "global.prometheus.port must be an integer between 1 and 65535" -}}
{{- if not (or (kindIs "int" $value) (kindIs "int64" $value) (kindIs "float64" $value) (typeIs "json.Number" $value)) -}}
{{- fail $invalid -}}
{{- end -}}
{{- $number := float64 $value -}}
{{- if or (lt $number 1.0) (gt $number 65535.0) (ne $number (floor $number)) -}}
{{- fail $invalid -}}
{{- end -}}
{{- $port := int $number -}}
{{- $reserved := list 3000 5443 6060 6062 8082 9443 -}}
{{- if ne (include "radius.authz.mode" .) "off" -}}{{- $reserved = append $reserved 9444 -}}{{- end -}}
{{- if .Values.dynamicrp.buildkit.enabled -}}{{- $reserved = append $reserved 1234 -}}{{- end -}}
{{- if has $port $reserved -}}
{{- fail (printf "global.prometheus.port %d conflicts with another Radius listener; choose a free port even when scraping is disabled" $port) -}}
{{- end -}}
{{- end -}}

{{- define "radius.validateExternalWorkloadValues" -}}
{{- $_ := include "radius.authz.podSecurityLevel" . -}}
{{- include "radius.validateNetworkPolicyValues" . -}}
{{- include "radius.validateTerraformPath" (dict "root" . "component" "rp" "directory" "rp") -}}
{{- include "radius.validateTerraformPath" (dict "root" . "component" "dynamicrp" "directory" "dynamic-rp") -}}
{{- include "radius.validateBuildKitValues" . -}}
{{- include "radius.validateMetricsPort" . -}}
{{- end -}}
