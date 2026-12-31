module github.com/radius-project/radius

go 1.27.3

// Replace digest lib to master to gather access to BLAKE3.
// xref: https://github.com/opencontainers/go-digest/pull/66
replace github.com/opencontainers/go-digest => github.com/opencontainers/go-digest v1.0.1-0.20220411205349-bde1400a84be

require (
	charm.land/bubbles/v2 v2.2.2
	charm.land/bubbletea/v2 v2.3.0
	charm.land/lipgloss/v2 v2.1.1
	github.com/Azure/azure-sdk-for-go/sdk/azcore v1.24.1
	github.com/Azure/azure-sdk-for-go/sdk/azidentity v1.15.0
	github.com/Azure/azure-sdk-for-go/sdk/containers/azcontainerregistry v0.2.3
	github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v2 v2.2.0
	github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/msi/armmsi v1.3.0
	github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeployments/v3 v3.0.0
	github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources/v4 v4.0.0
	github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armsubscriptions/v2 v2.0.0
	github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/servicebus/armservicebus/v2 v2.0.0-beta.5
	github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/storage/armstorage/v4 v4.3.0
	github.com/Azure/azure-sdk-for-go/sdk/storage/azblob v1.8.4
	github.com/Azure/bicep-types/src/bicep-types-go v0.0.0-20260614201630-7ee0136a7be7
	github.com/Azure/secrets-store-csi-driver-provider-azure v1.8.2
	github.com/Masterminds/semver/v3 v3.5.0
	github.com/aws/aws-sdk-go-v2 v1.50.0
	github.com/aws/aws-sdk-go-v2/config v1.34.0
	github.com/aws/aws-sdk-go-v2/credentials v1.22.0
	github.com/aws/aws-sdk-go-v2/service/acmpca v1.57.1
	github.com/aws/aws-sdk-go-v2/service/amplify v1.51.0
	github.com/aws/aws-sdk-go-v2/service/appsync v1.64.0
	github.com/aws/aws-sdk-go-v2/service/chimesdkvoice v1.41.0
	github.com/aws/aws-sdk-go-v2/service/cloudcontrol v1.40.0
	github.com/aws/aws-sdk-go-v2/service/cloudformation v1.89.0
	github.com/aws/aws-sdk-go-v2/service/cloudwatch v1.79.0
	github.com/aws/aws-sdk-go-v2/service/codebuild v1.81.0
	github.com/aws/aws-sdk-go-v2/service/codecommit v1.44.8
	github.com/aws/aws-sdk-go-v2/service/connect v1.223.0
	github.com/aws/aws-sdk-go-v2/service/databasemigrationservice v1.77.0
	github.com/aws/aws-sdk-go-v2/service/datazone v1.85.1
	github.com/aws/aws-sdk-go-v2/service/dax v1.40.0
	github.com/aws/aws-sdk-go-v2/service/docdb v1.61.0
	github.com/aws/aws-sdk-go-v2/service/ec2 v1.355.0
	github.com/aws/aws-sdk-go-v2/service/ecr v1.72.0
	github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2 v1.68.0
	github.com/aws/aws-sdk-go-v2/service/emr v1.74.0
	github.com/aws/aws-sdk-go-v2/service/fsx v1.78.0
	github.com/aws/aws-sdk-go-v2/service/globalaccelerator v1.45.13
	github.com/aws/aws-sdk-go-v2/service/glue v1.180.0
	github.com/aws/aws-sdk-go-v2/service/grafana v1.47.0
	github.com/aws/aws-sdk-go-v2/service/iam v1.72.0
	github.com/aws/aws-sdk-go-v2/service/iot v1.86.0
	github.com/aws/aws-sdk-go-v2/service/kafka v1.68.0
	github.com/aws/aws-sdk-go-v2/service/kinesisanalyticsv2 v1.50.0
	github.com/aws/aws-sdk-go-v2/service/kms v1.65.0
	github.com/aws/aws-sdk-go-v2/service/lakeformation v1.62.0
	github.com/aws/aws-sdk-go-v2/service/lambdamicrovms v1.15.0
	github.com/aws/aws-sdk-go-v2/service/licensemanager v1.48.6
	github.com/aws/aws-sdk-go-v2/service/medialive v1.121.0
	github.com/aws/aws-sdk-go-v2/service/neptune v1.57.0
	github.com/aws/aws-sdk-go-v2/service/networkfirewall v1.82.1
	github.com/aws/aws-sdk-go-v2/service/networkmanager v1.53.1
	github.com/aws/aws-sdk-go-v2/service/opensearch v1.92.0
	github.com/aws/aws-sdk-go-v2/service/quicksight v1.144.0
	github.com/aws/aws-sdk-go-v2/service/rds v1.138.0
	github.com/aws/aws-sdk-go-v2/service/redshift v1.75.0
	github.com/aws/aws-sdk-go-v2/service/redshiftserverless v1.50.0
	github.com/aws/aws-sdk-go-v2/service/route53 v1.73.1
	github.com/aws/aws-sdk-go-v2/service/s3 v1.119.0
	github.com/aws/aws-sdk-go-v2/service/s3control v1.84.0
	github.com/aws/aws-sdk-go-v2/service/s3tables v1.31.0
	github.com/aws/aws-sdk-go-v2/service/sagemaker v1.298.0
	github.com/aws/aws-sdk-go-v2/service/servicecatalog v1.52.0
	github.com/aws/aws-sdk-go-v2/service/ses v1.45.0
	github.com/aws/aws-sdk-go-v2/service/sesv2 v1.82.0
	github.com/aws/aws-sdk-go-v2/service/sns v1.50.0
	github.com/aws/aws-sdk-go-v2/service/sts v1.57.0
	github.com/aws/aws-sdk-go-v2/service/transfer v1.88.0
	github.com/aws/smithy-go v1.30.1
	github.com/charmbracelet/x/ansi v0.12.0
	github.com/charmbracelet/x/exp/teatest/v2 v2.0.0-20260615092313-b57e5e6d29bb
	github.com/charmbracelet/x/term v0.2.2
	github.com/distribution/reference v0.6.0
	github.com/evanphx/json-patch/v5 v5.9.11
	github.com/fatih/color v1.19.0
	github.com/fluxcd/pkg/apis/meta v1.40.0
	github.com/fluxcd/pkg/http/fetch v0.33.0
	github.com/fluxcd/pkg/tar v1.4.0
	github.com/fluxcd/source-controller/api v1.10.3
	github.com/getkin/kin-openapi v0.154.0
	github.com/go-chi/chi/v5 v5.5.0
	github.com/go-git/go-git/v5 v5.19.4
	github.com/go-logr/logr v1.4.4
	github.com/go-logr/zapr v1.3.0
	github.com/go-openapi/errors v0.22.9
	github.com/go-openapi/jsonpointer v1.0.4
	github.com/go-openapi/loads v0.26.0
	github.com/go-openapi/runtime v0.34.0
	github.com/go-openapi/spec v1.0.3
	github.com/go-openapi/strfmt v0.28.0
	github.com/go-openapi/swag/loading v0.30.0
	github.com/go-playground/locales v0.14.2
	github.com/go-playground/universal-translator v0.18.2
	github.com/go-playground/validator/v10 v10.30.6
	github.com/go-viper/mapstructure/v2 v2.5.0
	github.com/goccy/go-yaml v1.19.2
	github.com/gofrs/flock v0.13.2
	github.com/golang-jwt/jwt/v5 v5.4.0
	github.com/google/gnostic-models v0.7.3
	github.com/google/go-cmp v0.7.0
	github.com/google/uuid v1.6.0
	github.com/hashicorp/go-getter/v2 v2.2.6
	github.com/hashicorp/go-retryablehttp v0.7.8
	github.com/hashicorp/go-version v1.9.0
	github.com/hashicorp/hc-install v0.10.1
	github.com/hashicorp/terraform-config-inspect v0.0.0-20260224005459-813a97530220
	github.com/hashicorp/terraform-exec v0.26.0
	github.com/hashicorp/terraform-json v0.29.0
	github.com/jackc/pgx/v5 v5.13.0
	github.com/mattn/go-isatty v0.0.24
	github.com/opencontainers/go-digest v1.0.0
	github.com/opencontainers/image-spec v1.1.1
	github.com/projectcontour/contour v1.33.8
	github.com/prometheus/client_golang v1.25.0
	github.com/sanity-io/litter v1.5.8
	github.com/sethvargo/go-retry v0.7.0
	github.com/spf13/cobra v1.10.2
	github.com/spf13/pflag v1.1.0
	github.com/spf13/viper v1.21.0
	github.com/stern/stern v1.35.0
	github.com/stretchr/testify v1.12.1
	github.com/wI2L/jsondiff v0.7.2
	github.com/yuin/gopher-lua v1.1.2
	go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp v0.73.0
	go.opentelemetry.io/contrib/instrumentation/runtime v0.73.0
	go.opentelemetry.io/otel v1.48.0
	go.opentelemetry.io/otel/exporters/prometheus v0.70.0
	go.opentelemetry.io/otel/exporters/zipkin v1.48.0
	go.opentelemetry.io/otel/metric v1.48.0
	go.opentelemetry.io/otel/sdk v1.48.0
	go.opentelemetry.io/otel/sdk/metric v1.48.0
	go.opentelemetry.io/otel/trace v1.48.0
	go.uber.org/mock v0.6.0
	go.uber.org/zap v1.28.0
	go.yaml.in/yaml/v3 v3.0.6
	golang.org/x/crypto v0.61.0
	golang.org/x/exp v0.0.0-20260813180055-c1d0aacb2297
	golang.org/x/net v0.65.0
	golang.org/x/sync v0.25.0
	golang.org/x/sys v0.51.0
	golang.org/x/text v0.45.0
	golang.org/x/time v0.16.0
	helm.sh/helm/v4 v4.3.3
	k8s.io/api v0.37.4
	k8s.io/apiextensions-apiserver v0.37.4
	k8s.io/apimachinery v0.37.4
	k8s.io/apiserver v0.37.4
	k8s.io/cli-runtime v0.37.4
	k8s.io/client-go v0.37.4
	k8s.io/kubectl v0.37.4
	k8s.io/streaming v0.37.4
	k8s.io/utils v0.0.0-20261023123148-ca04ba58ecab
	oras.land/oras-go/v2 v2.7.1
	sigs.k8s.io/controller-runtime v0.25.2
	sigs.k8s.io/secrets-store-csi-driver v1.6.2
	sigs.k8s.io/structured-merge-diff/v6 v6.4.2
	sigs.k8s.io/yaml v1.6.0
)

require (
	cel.dev/expr v0.25.3 // indirect
	dario.cat/mergo v1.0.2 // indirect
	github.com/Azure/azure-sdk-for-go/sdk/internal v1.13.1 // indirect
	github.com/Azure/azure-sdk-for-go/sdk/storage/internal v0.1.0 // indirect
	github.com/Azure/go-ansiterm v0.0.0-20250102033503-faa5f7b0171c // indirect
	github.com/AzureAD/microsoft-authentication-library-for-go v1.10.1 // indirect
	github.com/BurntSushi/toml v1.6.0 // indirect
	github.com/MakeNowJust/heredoc v1.0.0 // indirect
	github.com/Masterminds/goutils v1.1.1 // indirect
	github.com/Masterminds/sprig/v3 v3.3.0 // indirect
	github.com/Masterminds/squirrel v1.5.4 // indirect
	github.com/Microsoft/go-winio v0.6.2 // indirect
	github.com/ProtonMail/go-crypto v1.5.2 // indirect
	github.com/agext/levenshtein v1.2.3 // indirect
	github.com/antlr4-go/antlr/v4 v4.13.1 // indirect
	github.com/apache/arrow-go/v18 v18.7.0 // indirect
	github.com/apparentlymart/go-textseg/v15 v15.0.0 // indirect
	github.com/asaskevich/govalidator v0.0.0-20230301143203-a9d515a09cc2 // indirect
	github.com/atotto/clipboard v0.1.4 // indirect
	github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream v1.7.31 // indirect
	github.com/aws/aws-sdk-go-v2/feature/ec2/imds v1.20.14 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.17 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.17 // indirect
	github.com/aws/aws-sdk-go-v2/internal/v4a v1.5.17 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.13.29 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/checksum v1.11.18 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/presigned-url v1.14.17 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/s3shared v1.20.17 // indirect
	github.com/aws/aws-sdk-go-v2/service/signin v1.16.0 // indirect
	github.com/aws/aws-sdk-go-v2/service/sso v1.41.0 // indirect
	github.com/aws/aws-sdk-go-v2/service/ssooidc v1.46.0 // indirect
	github.com/aymanbagabas/go-udiff v0.4.1 // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/bgentry/go-netrc v0.0.0-20140422174119-9fd32a8b3d3d // indirect
	github.com/bitfield/gotestdox v0.2.2 // indirect
	github.com/bits-and-blooms/bitset v1.24.6 // indirect
	github.com/blang/semver/v4 v4.0.0 // indirect
	github.com/cenkalti/backoff/v5 v5.0.3 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/chai2010/gettext-go v1.0.3 // indirect
	github.com/charmbracelet/colorprofile v0.4.3 // indirect
	github.com/charmbracelet/ultraviolet v0.0.0-20261204153200-39a299002c94 // indirect
	github.com/charmbracelet/x/exp/golden v0.1.0 // indirect
	github.com/charmbracelet/x/termios v0.1.1 // indirect
	github.com/charmbracelet/x/windows v0.2.2 // indirect
	github.com/clipperhouse/displaywidth v0.11.0 // indirect
	github.com/clipperhouse/uax29/v2 v2.7.0 // indirect
	github.com/cloudflare/circl v1.6.3 // indirect
	github.com/cpuguy83/go-md2man/v2 v2.0.6 // indirect
	github.com/creack/pty v1.1.20 // indirect
	github.com/cyphar/filepath-securejoin v0.7.0 // indirect
	github.com/davecgh/go-spew v1.1.2-0.20180830191138-d8f796af33cc // indirect
	github.com/dnephin/pflag v1.0.7 // indirect
	github.com/dylibso/observe-sdk/go v0.0.0-20240819160327-2d926c5d788a // indirect
	github.com/emicklei/go-restful/v3 v3.14.0 // indirect
	github.com/emirpasic/gods v1.18.1 // indirect
	github.com/evanphx/json-patch v5.9.11+incompatible // indirect
	github.com/exponent-io/jsonpath v0.0.0-20210407135951-1de76d718b3f // indirect
	github.com/extism/go-sdk v1.7.1 // indirect
	github.com/felixge/httpsnoop v1.1.0 // indirect
	github.com/fluxcd/cli-utils v1.2.2 // indirect
	github.com/fluxcd/pkg/apis/acl v0.12.0 // indirect
	github.com/fsnotify/fsnotify v1.10.1 // indirect
	github.com/fxamacker/cbor/v2 v2.9.6 // indirect
	github.com/gabriel-vasile/mimetype v1.4.16 // indirect
	github.com/go-errors/errors v1.5.1 // indirect
	github.com/go-git/gcfg v1.5.1-0.20230307220236-3a3c6141e376 // indirect
	github.com/go-git/go-billy/v5 v5.9.2 // indirect
	github.com/go-gorp/gorp/v3 v3.1.0 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/go-openapi/analysis v1.0.3 // indirect
	github.com/go-openapi/core/json v0.0.5 // indirect
	github.com/go-openapi/go-yaml v0.0.5 // indirect
	github.com/go-openapi/jsonreference v1.0.4 // indirect
	github.com/go-openapi/runtime/server-middleware v0.34.0 // indirect
	github.com/go-openapi/swag v0.29.2 // indirect
	github.com/go-openapi/swag/cmdutils v0.29.2 // indirect
	github.com/go-openapi/swag/conv v0.30.0 // indirect
	github.com/go-openapi/swag/fileutils v0.30.0 // indirect
	github.com/go-openapi/swag/jsonutils v0.30.0 // indirect
	github.com/go-openapi/swag/mangling v0.30.0 // indirect
	github.com/go-openapi/swag/netutils v0.29.2 // indirect
	github.com/go-openapi/swag/pools v0.30.0 // indirect
	github.com/go-openapi/swag/stringutils v0.30.0 // indirect
	github.com/go-openapi/swag/typeutils v0.30.0 // indirect
	github.com/go-openapi/swag/yamlutils v0.30.0 // indirect
	github.com/go-openapi/validate v1.0.5 // indirect
	github.com/go-test/deep v1.0.8 // indirect
	github.com/gobuffalo/flect v1.0.3 // indirect
	github.com/gobwas/glob v0.2.3 // indirect
	github.com/goccy/go-json v0.10.6 // indirect
	github.com/golang/groupcache v0.0.0-20241129210726-2c02b8208cf8 // indirect
	github.com/google/btree v1.1.3 // indirect
	github.com/google/cel-go v0.29.2 // indirect
	github.com/google/flatbuffers v25.12.19+incompatible // indirect
	github.com/google/shlex v0.0.0-20191202100458-e7afc7fbc510 // indirect
	github.com/gorilla/websocket v1.5.4-0.20250319132907-e064f32e3674 // indirect
	github.com/gosuri/uitable v0.0.4 // indirect
	github.com/grpc-ecosystem/grpc-gateway/v2 v2.29.0 // indirect
	github.com/hashicorp/errwrap v1.1.0 // indirect
	github.com/hashicorp/go-cleanhttp v0.5.2 // indirect
	github.com/hashicorp/go-multierror v1.1.1 // indirect
	github.com/hashicorp/go-safetemp v1.0.0 // indirect
	github.com/hashicorp/hcl v1.0.1-vault-5 // indirect
	github.com/hashicorp/hcl/v2 v2.21.0 // indirect
	github.com/huandu/xstrings v1.5.0 // indirect
	github.com/ianlancetaylor/demangle v0.0.0-20250417193237-f615e6bd150b // indirect
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/jbenet/go-context v0.0.0-20150711004518-d14ea06fba99 // indirect
	github.com/jmoiron/sqlx v1.4.0 // indirect
	github.com/json-iterator/go v1.1.12 // indirect
	github.com/kevinburke/ssh_config v1.2.0 // indirect
	github.com/klauspost/compress v1.20.3 // indirect
	github.com/klauspost/cpuid/v2 v2.4.0 // indirect
	github.com/kylelemons/godebug v1.1.0 // indirect
	github.com/lann/builder v0.0.0-20180802200727-47ae307949d0 // indirect
	github.com/lann/ps v0.0.0-20150810152359-62de8c46ede0 // indirect
	github.com/leodido/go-urn v1.5.0 // indirect
	github.com/lib/pq v1.12.3 // indirect
	github.com/liggitt/tabwriter v0.0.0-20181228230101-89fcab3d43de // indirect
	github.com/lucasb-eyer/go-colorful v1.4.1 // indirect
	github.com/mattn/go-colorable v0.1.14 // indirect
	github.com/mattn/go-runewidth v0.0.31 // indirect
	github.com/mitchellh/copystructure v1.2.0 // indirect
	github.com/mitchellh/go-homedir v1.1.0 // indirect
	github.com/mitchellh/go-testing-interface v1.14.1 // indirect
	github.com/mitchellh/go-wordwrap v1.0.1 // indirect
	github.com/mitchellh/reflectwalk v1.0.2 // indirect
	github.com/moby/spdystream v0.5.1 // indirect
	github.com/moby/term v0.5.2 // indirect
	github.com/modern-go/concurrent v0.0.0-20180306012644-bacd9c7ef1dd // indirect
	github.com/modern-go/reflect2 v1.0.3-0.20250322232337-35a7c28c31ee // indirect
	github.com/monochromegane/go-gitignore v0.0.0-20200626010858-205db1a8cc00 // indirect
	github.com/muesli/cancelreader v0.2.2 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/oklog/ulid/v2 v2.1.2 // indirect
	github.com/opencontainers/go-digest/blake3 v0.0.0-20261015205711-63db54280247 // indirect
	github.com/openzipkin/zipkin-go v0.4.3 // indirect
	github.com/pandatix/go-abnf v0.5.5 // indirect
	github.com/pelletier/go-toml/v2 v2.2.4 // indirect
	github.com/peterbourgon/diskv v2.0.1+incompatible // indirect
	github.com/pierrec/lz4/v4 v4.1.28 // indirect
	github.com/pjbgf/sha1cd v0.8.0 // indirect
	github.com/pkg/browser v0.0.0-20240102092130-5ac0b6a4141c // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/pmezard/go-difflib v1.0.1-0.20181226105442-5d4384ee4fb2 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/prometheus/common v0.74.0 // indirect
	github.com/prometheus/otlptranslator v1.0.0 // indirect
	github.com/prometheus/procfs v0.23.0 // indirect
	github.com/rivo/uniseg v0.4.8-0.20261110175422-3a370411ca06 // indirect
	github.com/rubenv/sql-migrate v1.8.1 // indirect
	github.com/russross/blackfriday/v2 v2.1.0 // indirect
	github.com/sagikazarmark/locafero v0.12.0 // indirect
	github.com/sahilm/fuzzy v0.1.3 // indirect
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.3 // indirect
	github.com/sergi/go-diff v1.4.0 // indirect
	github.com/shopspring/decimal v1.4.0 // indirect
	github.com/skeema/knownhosts v1.3.1 // indirect
	github.com/spf13/afero v1.15.0 // indirect
	github.com/spf13/cast v1.10.0 // indirect
	github.com/subosito/gotenv v1.6.0 // indirect
	github.com/tetratelabs/wabin v0.0.0-20230304001439-f6f874872834 // indirect
	github.com/tetratelabs/wazero v1.12.0 // indirect
	github.com/tidwall/gjson v1.20.6 // indirect
	github.com/tidwall/match v1.2.0 // indirect
	github.com/tidwall/pretty v1.3.1 // indirect
	github.com/tidwall/sjson v1.2.11 // indirect
	github.com/ulikunitz/xz v0.5.15 // indirect
	github.com/x448/float16 v0.8.4 // indirect
	github.com/xanzy/ssh-agent v0.3.3 // indirect
	github.com/xlab/treeprint v1.2.0 // indirect
	github.com/xo/terminfo v1.0.0 // indirect
	github.com/zclconf/go-cty v1.18.1 // indirect
	github.com/zeebo/blake3 v0.2.4 // indirect
	github.com/zeebo/xxh3 v1.1.0 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc v1.43.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlptrace v1.45.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc v1.45.0 // indirect
	go.opentelemetry.io/otel/exporters/stdout/stdoutmetric v1.43.0 // indirect
	go.opentelemetry.io/otel/exporters/stdout/stdouttrace v1.43.0 // indirect
	go.opentelemetry.io/otel/log v1.48.0 // indirect
	go.opentelemetry.io/otel/metric/x v0.70.0 // indirect
	go.opentelemetry.io/proto/otlp v1.11.0 // indirect
	go.uber.org/multierr v1.11.0 // indirect
	go.yaml.in/yaml/v2 v2.4.5 // indirect
	go.yaml.in/yaml/v4 v4.0.0 // indirect
	golang.org/x/mod v0.43.0 // indirect
	golang.org/x/oauth2 v0.38.0 // indirect
	golang.org/x/term v0.49.0 // indirect
	golang.org/x/tools v0.53.0 // indirect
	gomodules.xyz/jsonpatch/v2 v2.5.0 // indirect
	google.golang.org/genproto/googleapis/api v0.0.0-20260817212433-ac3dfec99bb1 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261026165753-2ffab32bce7e // indirect
	google.golang.org/grpc v1.85.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
	gopkg.in/evanphx/json-patch.v4 v4.13.0 // indirect
	gopkg.in/inf.v0 v0.9.1 // indirect
	gopkg.in/warnings.v0 v0.1.2 // indirect
	gopkg.in/yaml.v2 v2.4.0 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
	gotest.tools/gotestsum v1.13.0 // indirect
	k8s.io/code-generator v0.37.4 // indirect
	k8s.io/component-base v0.37.4 // indirect
	k8s.io/gengo/v2 v2.0.0-20260408192533-25e2208e0dc3 // indirect
	k8s.io/klog/v2 v2.140.0 // indirect
	k8s.io/kube-openapi v0.0.0-20260821135717-be32def86098 // indirect
	sigs.k8s.io/apiserver-network-proxy/konnectivity-client v0.36.0 // indirect
	sigs.k8s.io/controller-runtime/tools/setup-envtest v0.25.3 // indirect
	sigs.k8s.io/controller-tools v0.21.0 // indirect
	sigs.k8s.io/json v0.0.0-20260909141634-11ed52e25bc5 // indirect
	sigs.k8s.io/kustomize/api v0.21.1 // indirect
	sigs.k8s.io/kustomize/kyaml v0.21.2 // indirect
	sigs.k8s.io/randfill v1.0.0 // indirect
)

tool (
	// go.uber.org/mock vX.Y.Z <- the actual pinned version above of this tool
	go.uber.org/mock/mockgen
	gotest.tools/gotestsum
	sigs.k8s.io/controller-runtime/tools/setup-envtest
	// sigs.k8s.io/controller-tools vX.Y.Z <- the actual pinned version above of this tool
	sigs.k8s.io/controller-tools/cmd/controller-gen
)
