# Helm Chart Tests

This directory contains unit tests for the Radius Helm chart templates.

## Prerequisites

Install the helm-unittest plugin:

```bash
helm plugin install oci://ghcr.io/helm-unittest/helm-unittest/unittest:1.2.1 --verify=false
```

## Running Tests

From the Chart directory:

```bash
helm unittest .
```

To run with verbose output:

```bash
helm unittest . -v
```

To run a specific test file:

```bash
helm unittest . -f tests/helpers_test.yaml
```

### Encryption Secret upgrades

`encryption_secret_test.yaml` uses the plugin's Kubernetes provider to exercise real template `lookup` calls against existing Secret fixtures. It covers preserved key-store bytes and rotation metadata, legacy missing annotations, malformed metadata, refusal to replace missing or empty key data, and the `resourceVersion` precondition rendered only for an existing Secret. Nonempty key data is treated as opaque: an upgrade never attempts to repair or regenerate a malformed store.

For server-side apply, run the focused Go regression from the repository root on Linux or macOS with Go, Helm 4, and the repository's envtest binaries (envtest is not supported on Windows):

```bash
KUBEBUILDER_ASSETS="$(go tool setup-envtest use -p path '1.30.*')" \
  go test ./pkg/cli/helm -run '^TestEncryptionSecret' -count=1
```

The test starts its own API server and etcd, uses a temporary kubeconfig, and installs the shipping encryption Secret template without control-plane workloads. It installs through the Radius Helm client, which applies chart resources as the `helm` field manager, then upgrades with either the standalone Helm binary or an ordinary `rad` upgrade. Fresh, previously rotated, and legacy Secrets must keep their UID, key-data SHA-256 digest, and rotation annotation presence/value. `TestEncryptionSecretUpgradeRotationRace` rotates a key after the template reads the Secret and before Helm applies it, for both server-side and client-side apply releases. The upgrade must fail and keep the rotated key, even though Radius upgrades force conflicts; a rollback in the same race must fail the same way. `TestEncryptionSecretRollback` rolls back to a revision whose upgrade wrote the Secret, with and without a key rotation after that revision. The rollback must succeed and keep the live key store. The tests never log key data or use an existing cluster. `make test` also runs these regressions; direct `go test` skips them when `KUBEBUILDER_ASSETS` is unset. This focused regression does not replace full installation or previous-supported-release upgrade verification.

`TestEncryptionKeyRotationJob` installs the shipping Secret and key rotation CronJob templates with the default `encryption` values, then runs the CronJob's script on the host with the envtest `kubectl`. Each rotation must add a 32-byte current key, keep keys that have not expired, update the `radius.dev/last-rotation` annotation, and leave data encrypted before the rotation readable through the Radius key provider. A second case seeds only expired keys and checks that rotation removes them all except the previous key. The script needs `bash`, `jq`, `openssl`, and GNU `date` and `base64`, so the test skips on hosts without them, such as macOS:

```bash
KUBEBUILDER_ASSETS="$(go tool setup-envtest use -p path '1.30.*')" \
  go test ./pkg/cli/helm -run '^TestEncryptionKeyRotationJob' -count=1
```

### AWS fingerprint key

`aws_fingerprint_key_test.yaml` covers the `radius-aws-fingerprint-key` Secret: a new install generates a 32-byte key, an upgrade keeps the existing key, an existing Secret with a missing or empty key fails rendering instead of being replaced, the `resourceVersion` precondition is rendered only for an existing Secret, the Secret is immutable, and UCP mounts the Secret read-only. The mount uses mode `0444` because UCP runs as a non-root user and Secret files are owned by root, and it is optional so UCP still starts when the Secret is missing.

`TestAWSFingerprintKeySecretUpgrade` in `pkg/cli/helm` installs the shipping template on its own API server, then upgrades and rolls back with standalone Helm and with `rad`. Every step must keep the Secret's UID and key. `TestAWSFingerprintKeySecretRollbackAfterReplace` replaces the key by deleting the Secret and upgrading, then rolls back to the install revision with standalone Helm and with `rad`, for server-side and client-side apply. Standalone Helm replays the stored manifest, so it must fail; `rad` renders against the live Secret, so it succeeds. Both must keep the replaced key. `TestAWSFingerprintKeySecretReplaceRace` replaces the key after the template reads the Secret and before Helm applies it, for server-side and client-side apply. The upgrade and rollback must fail and keep the replaced key. Run them the same way as the encryption Secret regression:

```bash
KUBEBUILDER_ASSETS="$(go tool setup-envtest use -p path '1.30.*')" \
  go test ./pkg/cli/helm -run '^TestAWSFingerprintKey' -count=1
```

### Execution slot key

`execution_slot_key_test.yaml` covers the `radius-execution-slot-key` Secret the same way: a new install generates a 32-byte key, an upgrade keeps the existing key, an existing Secret with a missing or empty key fails rendering, the `resourceVersion` precondition is rendered only for an existing Secret, the Secret is immutable, and UCP mounts it read-only with mode `0444`. The mount is optional so UCP still starts without it; only runtime slots that read secret outputs are then denied.

`dashboard_test.yaml` covers dashboard hardening. The dashboard ClusterRole grants only `get` and `list` on `planes` and `planes/local`, plus `create` on `planes/local` for the application graph POST, with no mutating verbs or wildcards. The dashboard runs with `NODE_ENV=production` by default and allows guest sign-in outside development only while `dashboard.guestSignIn` is true. The dashboard NetworkPolicy denies all ingress by default, admits only `dashboard.networkPolicy.ingressFrom` peers on the dashboard port, and is not rendered when disabled. `networkpolicies_test.yaml` checks that `radius-allow-internal` excludes the dashboard while the dashboard has its own policy. `ucp_token_pods_test.yaml` checks that UCP can read pods in its own namespace, for component token liveness checks, only when authorization is in dry-run or enforce mode.

## Test Structure

The tests validate:

- The `radius.image` helper template correctly constructs image URLs
- Default registry (ghcr.io/radius-project) is used when `global.imageRegistry` is not set
- Custom registry is properly prepended when `global.imageRegistry` is set
- `global.imageTag` is used when component tag is not specified
- Tag priority is respected: component tag > global.imageTag > appVersion
- `global.imagePullSecrets` are correctly applied to pod specs when specified
- Multiple image pull secrets are properly handled
- All deployments and statefulsets use the helper correctly

## Adding New Tests

When adding new templates that reference container images, ensure they:

1. Use the `radius.image` helper for image construction:

   ```yaml
   image: "{{ include "radius.image" (dict "image" .Values.component.image "tag" (.Values.component.tag | default .Values.global.imageTag | default $appversion) "global" .Values.global) }}"
   ```

2. Include imagePullSecrets support in the pod spec:

   ```yaml
   {{- if .Values.global.imagePullSecrets }}
   imagePullSecrets:
     {{- toYaml .Values.global.imagePullSecrets | nindent 2 }}
   {{- end }}
   ```

The tag priority system ensures:

1. Component-specific tag is used if specified
2. Falls back to `global.imageTag` if component tag is not set
3. Finally falls back to chart's appVersion if neither is set

Then add corresponding tests to validate:

- Image construction with various registry and tag combinations
- imagePullSecrets are correctly applied when specified
- imagePullSecrets are omitted when not specified
