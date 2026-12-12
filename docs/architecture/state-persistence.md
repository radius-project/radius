# State Persistence in Radius

Radius persists state through three pluggable subsystems: a **database** for
resource data, a **secret store** for sensitive values, and a **message queue**
for asynchronous operations. Each subsystem is defined by a Go interface in
`pkg/components/` and has multiple implementations that can be selected at
startup via configuration.

These are the live control-plane stores. Whole-directory backups exported by `rad shutdown` and restored by `rad startup` use the separate OCI [durable state archive](state-archive.md). Archival requires `RADIUS_STATE_REGISTRY` and registry credentials.

```mermaid
graph TD
    subgraph "Control Plane Services"
        UCP["UCP<br/>cmd/ucpd"]
        DynRP["Dynamic RP<br/>cmd/dynamic-rp"]
    end

    subgraph "Provider Layer"
        DBProvider["DatabaseProvider<br/>databaseprovider"]
        SecretProvider["SecretProvider<br/>secretprovider"]
        QueueProvider["QueueProvider<br/>queueprovider"]
    end

    subgraph "Interfaces"
        DBClient["database.Client"]
        SecretClient["secret.Client"]
        QueueClient["queue.Client"]
    end

    subgraph "Database Implementations"
        APIServer["APIServerClient<br/>apiserverstore"]
        Postgres["PostgresClient<br/>postgres"]
        InMemDB["InMemory Client<br/>inmemory"]
    end

    subgraph "Secret Implementations"
        K8sSecret["Kubernetes Client<br/>kubernetes"]
        InMemSecret["InMemory Client<br/>inmemory"]
    end

    subgraph "Queue Implementations"
        APIServerQ["APIServer Queue<br/>apiserver"]
        InMemQ["InMemory Queue<br/>inmemory"]
    end

    UCP --> DBProvider
    UCP --> SecretProvider
    UCP --> QueueProvider
    DynRP --> DBProvider
    DynRP --> SecretProvider
    DynRP --> QueueProvider

    DBProvider -->|"GetClient()"| DBClient
    SecretProvider -->|"GetClient()"| SecretClient
    QueueProvider -->|"GetClient()"| QueueClient

    DBClient -.->|implements| APIServer
    DBClient -.->|implements| Postgres
    DBClient -.->|implements| InMemDB

    SecretClient -.->|implements| K8sSecret
    SecretClient -.->|implements| InMemSecret

    QueueClient -.->|implements| APIServerQ
    QueueClient -.->|implements| InMemQ
```

## Terminology: "Client"

Throughout this document, the term **client** refers to a **data-access
abstraction** — not an HTTP or network client. Each subsystem defines a `Client`
interface (e.g. `database.Client`, `secret.Client`, `queue.Client`) that Radius
services use to read and write state. The interface sits above the storage
engine so that business logic is decoupled from the underlying backend
(PostgreSQL, Kubernetes API server, in-memory store, etc.). When you see
"client" in the sections below, think "storage client" — the component that
talks to the data store on behalf of Radius.

## Interfaces

### `database.Client`

**Package:** `pkg/components/database`
**File:** [pkg/components/database/client.go](../../pkg/components/database/client.go)

The primary interface for persisting and querying resource data.
It understands ARM/UCP concepts like scopes, resource types, and resource IDs.
It provides optimistic concurrency control (OCC) via ETags.

```go
type Client interface {
    Query(ctx context.Context, query Query, options ...QueryOptions) (*ObjectQueryResult, error)
    Get(ctx context.Context, id string, options ...GetOptions) (*Object, error)
    Delete(ctx context.Context, id string, options ...DeleteOptions) error
    Save(ctx context.Context, obj *Object, options ...SaveOptions) error
}
```

#### Methods

| Method   | Purpose                                                                                                                                 |
|----------|-----------------------------------------------------------------------------------------------------------------------------------------|
| `Query`  | Executes a scoped query filtered by root scope, resource type, and optional filters. Returns a paginated list of `Object` values.       |
| `Get`    | Retrieves a single resource by its fully-qualified resource ID. Returns `ErrNotFound` if the resource does not exist.                   |
| `Delete` | Removes a single resource by ID. Supports OCC via an optional ETag.                                                                     |
| `Save`   | Creates or updates a resource (logical PUT). Computes and sets the ETag on the object after writing. Supports OCC via an optional ETag. |

Every provider also implements the optional `database.Enumerator` interface,
whose `Enumerate` method visits every stored object regardless of scope or
type. Background maintenance, such as the SHA-256 migration of Terraform state
names, uses it instead of a `Query`, which requires a resource type.

#### Key Types

- **`Object`** — Wraps a `Metadata` (ID + ETag) and a `Data` field (`any`) that is marshaled to/from JSON.
- **`Query`** — Specifies `RootScope`, `ResourceType`, optional `ScopeRecursive`, `RoutingScopePrefix`, `IsScopeQuery`, and `Filters`.
- **`QueryFilter`** — Field/value pair for property-level filtering (e.g., `properties.application`).

#### Error Types

| Error            | Meaning                                                                        |
|------------------|--------------------------------------------------------------------------------|
| `ErrNotFound`    | The resource with the given ID does not exist.                                 |
| `ErrConcurrency` | An OCC conflict: the resource was modified or deleted since the ETag was read. |
| `ErrInvalid`     | A programming error — invalid arguments were passed.                           |

### `secret.Client`

**Package:** `pkg/components/secret`
**File:** [pkg/components/secret/client.go](../../pkg/components/secret/client.go)

A simpler key-value interface for storing sensitive data (e.g., credentials,
connection strings). Values are opaque byte slices. The package also provides
generic helper functions `SaveSecret[T]` and `GetSecret[T]` that handle
JSON marshaling/unmarshaling.

```go
type Client interface {
    Save(ctx context.Context, name string, value []byte) error
    Delete(ctx context.Context, name string) error
    Get(ctx context.Context, name string) ([]byte, error)
}
```

| Method   | Purpose                                                              |
|----------|----------------------------------------------------------------------|
| `Save`   | Creates or updates a secret by name.                                 |
| `Delete` | Deletes a secret by name. Returns `ErrNotFound` if absent.           |
| `Get`    | Retrieves a secret's value by name. Returns `ErrNotFound` if absent. |

### `queue.Client`

**Package:** `pkg/components/queue`
**File:** [pkg/components/queue/client.go](../../pkg/components/queue/client.go)

The interface for the asynchronous work queue used by the async operation
framework. Long-running operations (deployments, recipe execution) are enqueued
as messages and processed by backend workers.

```go
type Client interface {
    Enqueue(ctx context.Context, msg *Message, opts ...EnqueueOptions) error
    Dequeue(ctx context.Context, cfg QueueClientConfig) (*Message, error)
    FinishMessage(ctx context.Context, msg *Message) error
    ExtendMessage(ctx context.Context, msg *Message) error
}
```

| Method          | Purpose                                                           |
|-----------------|-------------------------------------------------------------------|
| `Enqueue`       | Adds a message to the queue.                                      |
| `Dequeue`       | Retrieves the next available message, respecting lease semantics. |
| `FinishMessage` | Acknowledges and removes a message after successful processing.   |
| `ExtendMessage` | Extends the visibility timeout / lease on a message.              |

## Implementations

### `database.Client` Implementations

```mermaid
classDiagram
    class Client {
        <<interface>>
        +Query(ctx, query, ...options) (*ObjectQueryResult, error)
        +Get(ctx, id, ...options) (*Object, error)
        +Delete(ctx, id, ...options) error
        +Save(ctx, obj, ...options) error
    }

    class APIServerClient {
        -client: controller-runtime Client
        -namespace: string
        +Query(ctx, query, ...options) (*ObjectQueryResult, error)
        +Get(ctx, id, ...options) (*Object, error)
        +Delete(ctx, id, ...options) error
        +Save(ctx, obj, ...options) error
    }

    class PostgresClient {
        -api: PostgresAPI
        +Query(ctx, query, ...options) (*ObjectQueryResult, error)
        +Get(ctx, id, ...options) (*Object, error)
        +Delete(ctx, id, ...options) error
        +Save(ctx, obj, ...options) error
    }

    class InMemoryClient {
        -mutex: sync.Mutex
        -resources: map~string, entry~
        +Query(ctx, query, ...options) (*ObjectQueryResult, error)
        +Get(ctx, id, ...options) (*Object, error)
        +Delete(ctx, id, ...options) error
        +Save(ctx, obj, ...options) error
    }

    Client <|.. APIServerClient
    Client <|.. PostgresClient
    Client <|.. InMemoryClient
```

#### 1. Kubernetes APIServer (`apiserverstore.APIServerClient`)

**Package:** `pkg/components/database/apiserverstore`
**Provider key:** `"apiserver"`

Stores resource data as Kubernetes Custom Resources (CRDs) of type
`ucp.dev/v1alpha1/Resource`. This is the default production backend when
Radius runs on Kubernetes.

**How it works:**

- Each UCP resource is stored as an entry inside a Kubernetes `Resource` object.
  The Kubernetes object name is derived from `<resource-name>.<hash-of-id>`,
  where the hash is a truncated SHA-256 hash of the resource ID. Older versions
  of Radius used a SHA-1 hash.
- Lookups prefer the entry under its current (SHA-256) object name and fall back
  to the legacy (SHA-1) object name. UCP moves legacy entries to their current
  object names in the background (`MigrateLegacyNames` in `migrate.go`), once no
  pod of another Radius release runs. An entry being moved can have a copy under
  each name: reads and queries return the current copy, and a delete removes
  both. The current object records each move in its `ucp.dev/sha256-migration`
  annotation. A delete of an entry that had a legacy copy writes a tombstone
  there before it removes any copy, and a save of an entry still under its
  legacy name records the write there too, so a move that read the legacy copy
  earlier can neither bring the entry back nor hide the saved value. An object
  can remain that holds only tombstones.
- Labels on the Kubernetes object encode the root scope segments and resource
  type, enabling efficient list queries via label selectors.
- Hash collisions are handled by storing multiple entries in a single Kubernetes
  object and using optimistic concurrency (Kubernetes resource versions) with
  retry logic (up to 10 retries).
- Queries use Kubernetes label selectors as "hints" and then post-filter results
  in-process against the full query criteria. A query returns every match in
  one page, because Kubernetes continue tokens expire within minutes. Only a
  sweep page (`database.WithSweepPaging`) honors the page size: it reads that
  many Kubernetes objects with a list limit and continue token. The pages of a
  sweep read one snapshot, and a legacy copy is checked against its current
  object at the resource version of that snapshot, so the pages return the
  same copies as one unpaged query. When a token expires, the sweep continues
  in the latest snapshot.

**Configuration:**

```yaml
databaseProvider:
  provider: apiserver
  apiserver:
    context: ""          # Kubernetes context (optional, for testing)
    namespace: radius-system
```

#### 2. PostgreSQL (`postgres.PostgresClient`)

**Package:** `pkg/components/database/postgres`
**Provider key:** `"postgresql"`

Stores resources in a PostgreSQL `resources` table with columns for the
normalized ID, original ID, resource type, root scope, routing scope, ETag,
and JSON resource data.

**How it works:**

- Uses SQL `INSERT ... ON CONFLICT DO UPDATE` for upserts and conditional
  `DELETE ... WHERE etag = $2` for OCC.
- Queries are a single parameterized SQL statement with optional filters for
  scope recursion, routing scope prefix, and pagination (timestamp-based
  continuation tokens).
- Property-level filters (`QueryFilter`) are applied in-process after rows are
  fetched, keeping the SQL simple and compatible with the other implementations.

**Configuration:**

```yaml
databaseProvider:
  provider: postgresql
  postgresql:
    url: "postgres://user:password@host:5432/radius"
```

To sign in to Azure Database for PostgreSQL with a Microsoft Entra token
instead of a password, set `authMode: azure`. No password, even an empty one,
may be set in the connection string (URL or keyword/value form), and none may
come from `PGPASSWORD`, a PostgreSQL service file, or a matching password file
entry. The connection must verify
the server certificate and hostname, so use `sslmode=verify-full`. Before each
new connection, the pool requests a token for the configured identity, bounded
by `connect_timeout` (30 seconds if unset):

```yaml
databaseProvider:
  provider: postgresql
  postgresql:
    url: "postgresql://<role>@<server>.postgres.database.azure.com:5432/ucp?sslmode=verify-full"
    authMode: azure
    azure:
      credential: workloadIdentity # or managedIdentity
      clientId: "<identity client ID>" # optional
```

`workloadIdentity` reads `AZURE_TENANT_ID` and `AZURE_FEDERATED_TOKEN_FILE`
from the environment, and reads `AZURE_CLIENT_ID` when `clientId` is not set.
`managedIdentity` uses the host's system-assigned identity, or the
user-assigned identity named by `clientId`.

This mode has these requirements and limits:

- Tokens are requested for the Azure public cloud only; sovereign clouds aren't
  supported.
- The server must have Microsoft Entra authentication enabled, and the role in
  the URL must already exist, be mapped to the identity, and have access to the
  database and its `resources` table. The services don't create the role;
  `deploy/init-db/init-external-db.sh` can.

To set this mode with the Helm chart, use `database.external.authMode=azure`
(see [Step 7: Configure and use](#step-7-configure-and-use)).

#### 3. In-Memory (`inmemory.Client`)

**Package:** `pkg/components/database/inmemory`
**Provider key:** `"inmemory"`

Holds all data in a Go `map[string]entry` protected by a `sync.Mutex`.
Suitable for testing and single-process development.

**How it works:**

- All CRUD operations lock the mutex and operate directly on the map.
- Deep copies are made on read and write to prevent callers from mutating
  stored data.
- Queries iterate the full map and filter entries by scope, resource type,
  routing scope prefix, and query filters.

### `secret.Client` Implementations

```mermaid
classDiagram
    class SecretClient {
        <<interface>>
        +Save(ctx, name, value) error
        +Delete(ctx, name) error
        +Get(ctx, name) ([]byte, error)
    }

    class KubernetesSecretClient {
        +K8sClient: controller-runtime Client
        +Save(ctx, name, value) error
        +Delete(ctx, name) error
        +Get(ctx, name) ([]byte, error)
    }

    class InMemorySecretClient {
        -lock: sync.Mutex
        -data: map~string, []byte~
        +Save(ctx, name, value) error
        +Delete(ctx, name) error
        +Get(ctx, name) ([]byte, error)
    }

    SecretClient <|.. KubernetesSecretClient
    SecretClient <|.. InMemorySecretClient
```

#### 1. Kubernetes Secrets (`kubernetes.Client`)

**Package:** `pkg/components/secret/kubernetes`
**Provider key:** `"kubernetes"`

Stores each secret as a Kubernetes `Secret` resource in the `radius-system`
namespace. The secret value is stored under the key `ucp_secret` in the
Secret's data map.

#### 2. In-Memory (`inmemory.Client`)

**Package:** `pkg/components/secret/inmemory`
**Provider key:** `"inmemory"`

Holds secrets in a `map[string][]byte` protected by a `sync.Mutex`. For
testing and development only.

### `queue.Client` Implementations

#### 1. Kubernetes APIServer (`apiserver` queue)

**Package:** `pkg/components/queue/apiserver`
**Provider key:** `"apiserver"`

Uses Kubernetes Custom Resources as a message queue with lease-based
dequeue semantics.

#### 2. In-Memory (`inmemory` queue)

**Package:** `pkg/components/queue/inmemory`
**Provider key:** `"inmemory"`

A named in-memory queue for testing and development.

## Provider / Factory Pattern

Each subsystem uses a **provider** that acts as a lazy-initializing factory.
The provider is configured once at startup and returns the same client instance
for the lifetime of the process.

```mermaid
sequenceDiagram
    participant Service as Control Plane Service
    participant Provider as DatabaseProvider
    participant Factory as Factory Function
    participant Client as database.Client

    Service->>Provider: GetClient(ctx)
    alt First call
        Provider->>Factory: factory(ctx, options)
        Factory-->>Provider: client
        Provider-->>Service: client
    else Subsequent calls
        Provider-->>Service: cached client
    end
    Service->>Client: Save / Get / Query / Delete
```

### `DatabaseProvider`

**Package:** `pkg/components/database/databaseprovider`

```go
// Production: reads provider type from configuration
provider := databaseprovider.FromOptions(options)

// Testing: uses an ephemeral in-memory store
provider := databaseprovider.FromMemory()

// Testing: injects a mock or pre-built client
provider := databaseprovider.FromClient(mockClient)

// Retrieve the client (initializes on first call)
client, err := provider.GetClient(ctx)
```

The factory map in
[databaseprovider/factory.go](../../pkg/components/database/databaseprovider/factory.go)
maps provider type strings to initialization functions:

| Key            | Factory                | Client                           |
|----------------|------------------------|----------------------------------|
| `"apiserver"`  | `initAPIServerClient`  | `apiserverstore.APIServerClient` |
| `"inmemory"`   | `initInMemoryClient`   | `inmemory.Client`                |
| `"postgresql"` | `initPostgreSQLClient` | `postgres.PostgresClient`        |

### `SecretProvider`

**Package:** `pkg/components/secret/secretprovider`

Similar pattern, but uses `NewSecretProvider` and `SetClient`. Factory map in
[secretprovider/factory.go](../../pkg/components/secret/secretprovider/factory.go):

| Key            | Factory                      | Client              |
|----------------|------------------------------|---------------------|
| `"kubernetes"` | `initKubernetesSecretClient` | `kubernetes.Client` |
| `"inmemory"`   | `initInMemorySecretClient`   | `inmemory.Client`   |

### `QueueProvider`

**Package:** `pkg/components/queue/queueprovider`

Similar pattern, but uses `New` and `SetClient`. Factory map in
[queueprovider/factory.go](../../pkg/components/queue/queueprovider/factory.go):

| Key           | Factory         | Client                   |
|---------------|-----------------|--------------------------|
| `"apiserver"` | `initAPIServer` | `apiserver` queue client |
| `"inmemory"`  | `initInMemory`  | `inmemory` named queue   |

## How to Create a New Implementation

This section walks through adding a new `database.Client` implementation. The
same pattern applies to `secret.Client` and `queue.Client`.

### Step 1: Create the implementation package

Create a new package under `pkg/components/database/<backend>/`. For example,
for a hypothetical DynamoDB backend:

```text
pkg/components/database/dynamodb/
├── client.go
└── client_test.go
```

### Step 2: Implement the `database.Client` interface

Your struct must satisfy `database.Client`. Add a compile-time check:

```go
package dynamodb

import (
    "context"
    "github.com/radius-project/radius/pkg/components/database"
)

var _ database.Client = (*Client)(nil)

type Client struct {
    // backend-specific fields (connection pool, SDK client, etc.)
}

func NewClient(/* backend-specific params */) *Client {
    return &Client{ /* ... */ }
}

func (c *Client) Query(ctx context.Context, query database.Query, options ...database.QueryOptions) (*database.ObjectQueryResult, error) {
    // 1. Validate ctx and query (call query.Validate())
    // 2. Translate query.RootScope, ResourceType, Filters, etc. into backend query
    // 3. Return *ObjectQueryResult with matching items
}

func (c *Client) Get(ctx context.Context, id string, options ...database.GetOptions) (*database.Object, error) {
    // 1. Validate ctx and id (parse with resources.Parse)
    // 2. Normalize the ID with databaseutil.ConvertScopeIDToResourceID
    // 3. Fetch from backend, return ErrNotFound if absent
}

func (c *Client) Delete(ctx context.Context, id string, options ...database.DeleteOptions) error {
    // 1. Validate ctx and id
    // 2. Normalize the ID
    // 3. Read ETag from options (database.NewDeleteConfig)
    // 4. Delete with OCC if ETag provided, return ErrConcurrency on conflict
    // 5. Return ErrNotFound if absent
}

func (c *Client) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
    // 1. Validate ctx and obj
    // 2. Normalize the ID
    // 3. Read ETag from options (database.NewSaveConfig)
    // 4. Compute new ETag: obj.ETag = etag.New(marshaledData)
    // 5. Upsert with OCC if ETag provided, return ErrConcurrency on conflict
}
```

Key implementation rules:

- **Normalize IDs** using `databaseutil.ConvertScopeIDToResourceID` and
  `databaseutil.NormalizePart` for consistent case-insensitive lookups.
- **Compute ETags** using `pkg/ucp/util/etag.New(raw)` on the JSON-marshaled
  data before writing.
- **Return correct error types**: `ErrNotFound`, `ErrConcurrency`, `ErrInvalid`.
- **Handle scope queries**: When `query.IsScopeQuery` is true, use
  `databaseutil.ConvertScopeTypeToResourceType` to normalize the resource type.
- **Apply `QueryFilter` values**: Use `Object.MatchesFilters` or implement
  equivalent filtering logic.

### Step 3: Add a provider type constant

In `pkg/components/database/databaseprovider/types.go`:

```go
const (
    TypeAPIServer  DatabaseProviderType = "apiserver"
    TypeInMemory   DatabaseProviderType = "inmemory"
    TypePostgreSQL DatabaseProviderType = "postgresql"
    TypeDynamoDB   DatabaseProviderType = "dynamodb"  // <-- new
)
```

### Step 4: Add configuration options

In `pkg/components/database/databaseprovider/options.go`, add a new options
struct and field:

```go
type DynamoDBOptions struct {
    Region    string `yaml:"region"`
    TableName string `yaml:"tableName"`
}

type Options struct {
    Provider   DatabaseProviderType `yaml:"provider"`
    APIServer  APIServerOptions     `yaml:"apiserver,omitempty"`
    InMemory   InMemoryOptions      `yaml:"inmemory,omitempty"`
    PostgreSQL PostgreSQLOptions    `yaml:"postgresql,omitempty"`
    DynamoDB   DynamoDBOptions      `yaml:"dynamodb,omitempty"`  // <-- new
}
```

### Step 5: Register the factory function

In `pkg/components/database/databaseprovider/factory.go`:

```go
import "github.com/radius-project/radius/pkg/components/database/dynamodb"

var databaseClientFactory = map[DatabaseProviderType]databaseClientFactoryFunc{
    TypeAPIServer:  initAPIServerClient,
    TypeInMemory:   initInMemoryClient,
    TypePostgreSQL: initPostgreSQLClient,
    TypeDynamoDB:   initDynamoDBClient,  // <-- new
}

func initDynamoDBClient(ctx context.Context, opt Options) (store.Client, error) {
    if opt.DynamoDB.Region == "" {
        return nil, errors.New("failed to initialize DynamoDB client: region is required")
    }
    return dynamodb.NewClient(opt.DynamoDB.Region, opt.DynamoDB.TableName), nil
}
```

### Step 6: Add shared conformance tests

The shared test suite in `test/ucp/storetest/shared.go` contains
`RunTest(t, client, clearFunc)` which validates all `database.Client`
behaviors including OCC, scope queries, filters, and error semantics. Wire it
into your test file:

```go
package dynamodb_test

import (
    "testing"
    "github.com/radius-project/radius/test/ucp/storetest"
)

func TestDynamoDBClient(t *testing.T) {
    client := /* create your client pointing at test infrastructure */
    storetest.RunTest(t, client, func(t *testing.T) {
        // Clear all data in the test table
    })
}
```

### Step 7: Configure and use

Each Radius control-plane service (UCP, Dynamic RP, controller-side helpers, etc.)
reads its provider settings from a YAML configuration file at startup. How that
file is delivered depends on the environment:

- **Production (Kubernetes / Helm)** — The Helm chart generates a
  `ConfigMap` per service (e.g.
  `deploy/Chart/templates/ucp/configmaps.yaml`) containing the config
  YAML. The `Deployment` mounts the ConfigMap and passes
  `--config-file=/etc/config/<service>-config.yaml` to the container.
- **Local development** — Config files live under `build/configs/`
  (e.g. `build/configs/ucp.yaml`, `build/configs/dynamic-rp.yaml`)
  and are referenced directly when running services outside of
  Kubernetes.

To wire in the new implementation, add a `databaseProvider` section to the
service configuration files. For example, to configure UCP to use the
hypothetical DynamoDB backend:

```yaml
databaseProvider:
  provider: dynamodb
  dynamodb:
    region: us-west-2
    tableName: radius-resources
```

For reference, here are the real configurations used by existing backends:

**APIServer (default Helm chart for UCP)** —
`deploy/Chart/templates/ucp/configmaps.yaml`:

```yaml
databaseProvider:
  provider: "apiserver"
  apiserver:
    context: ""
    namespace: "radius-system"
```

**PostgreSQL (local development for UCP)** —
`build/configs/ucp.yaml`:

```yaml
databaseProvider:
  provider: "postgresql"
  postgresql:
    url: "postgresql://ucp:radius_pass@localhost:5432/ucp?sslmode=disable"
```

**PostgreSQL (Helm chart)** — `database.enabled=true` switches UCP, Applications RP, and Dynamic RP to the `postgresql` provider. By default the chart also installs an in-cluster PostgreSQL server and the `database-secret` password Secret. To use an existing server instead, set `database.external.host`. The chart then skips the in-cluster server and builds each service's URL from that host:

```bash
kubectl create namespace radius-system
kubectl create secret generic radius-db -n radius-system \
  --from-literal=POSTGRES_PASSWORD='<URL-safe password>'

rad install kubernetes \
  --set database.enabled=true \
  --set database.external.host=<server>.postgres.database.azure.com \
  --set database.external.existingSecret=radius-db
```

| Value                                | Default            | Purpose                                                                                                       |
|--------------------------------------|--------------------|---------------------------------------------------------------------------------------------------------------|
| `database.external.host`             | `""`               | Server host name. Setting it disables the in-cluster server.                                                  |
| `database.external.port`             | `5432`             | Server port.                                                                                                  |
| `database.external.sslmode`          | `verify-full`      | `sslmode` for every service URL. A server with a private CA needs `global.rootCA` or `require`.               |
| `database.external.authMode`         | `password`         | `password` signs in with `existingSecret`; `azure` signs in with a Microsoft Entra token (see below).         |
| `database.external.existingSecret`   | `""`               | Required for `password`; must be empty for `azure`. Secret with a `POSTGRES_PASSWORD` key for the users.      |
| `database.external.azure.user`       | `""`               | Required for `azure`. PostgreSQL role mapped to the identity; all three services sign in as it.               |
| `database.external.azure.credential` | `workloadIdentity` | `workloadIdentity` or `managedIdentity`.                                                                      |
| `database.external.azure.clientId`   | `""`               | Client ID of the identity. Required for `workloadIdentity`; empty selects a system-assigned managed identity. |

Prepare the server first with `deploy/init-db/init-external-db.sh`. In the default `password` mode, it creates the `ucp`, `applications_rp`, and `dynamic_rp` users and databases and the `resources` table. Re-running it with the same password is safe. It connects with the standard PostgreSQL client variables (`PGHOST`, `PGUSER`, `PGPASSWORD`, `PGSSLMODE`) and sets each service user's password from `RADIUS_DB_PASSWORD`, which must match the Secret. The chart adds the Secret to the protected control-plane Secrets. A change to the host, port, `sslmode`, or sign-in settings restarts the three services on `helm upgrade`. `rad shutdown` and `rad startup` support only the in-cluster server.

To change the password, run the script with the new `RADIUS_DB_PASSWORD`, update the Secret, and then restart the three services (`kubectl rollout restart deployment ucp applications-rp dynamic-rp -n radius-system`). Running pods keep the old password until they restart.

To sign in to Azure Database for PostgreSQL without a password, set `database.external.authMode=azure`. ucp, applications-rp, and dynamic-rp share one Azure identity, mapped to one PostgreSQL role, and each service requests a Microsoft Entra token for it before opening a connection. No password Secret is used, and `sslmode` must be `verify-full`. Services request tokens for the Azure public cloud, so sovereign clouds aren't supported. Enable Microsoft Entra authentication on the server, then prepare it as a Microsoft Entra administrator of the server:

```bash
PGHOST=<server>.postgres.database.azure.com PGSSLMODE=verify-full \
PGSSLROOTCERT='<CA bundle path, or system with psql 16 or later>' \
PGUSER='<administrator name>' \
PGPASSWORD="$(az account get-access-token --resource-type oss-rdbms --query accessToken --output tsv)" \
RADIUS_DB_AUTH_MODE=azure \
RADIUS_DB_AZURE_USER=radius \
RADIUS_DB_AZURE_OBJECT_ID=<identity object (principal) ID> \
  deploy/init-db/init-external-db.sh
```

In this mode the script maps the role to the identity with `pgaadauth_create_principal_with_oid`, creates the three databases and `resources` tables, and grants the role `SELECT`, `INSERT`, `UPDATE`, and `DELETE` on each table. It also revokes `CREATE` on the `public` schema from `PUBLIC`, so the role can't create objects. Re-running it is safe, and it fails if the role already exists for a different identity. Use databases that weren't prepared in `password` mode: their tables are owned by the service users, and the script fails unless the administrator has those users' privileges. `make test-init-external-db` runs this mode against a local PostgreSQL container that replaces the Azure functions with stand-ins, so it requires Docker and GNU `timeout`.

On AKS, use workload identity. Add a federated credential to the identity for each of the `ucp`, `applications-rp`, and `dynamic-rp` service accounts in `radius-system`, then install:

```bash
rad install kubernetes \
  --set database.enabled=true \
  --set database.external.host=<server>.postgres.database.azure.com \
  --set database.external.authMode=azure \
  --set database.external.azure.user=radius \
  --set database.external.azure.clientId=<identity client ID> \
  --set global.azureWorkloadIdentity.enabled=true
```

`global.azureWorkloadIdentity.enabled` labels the pods so the AKS workload identity webhook injects the tenant ID and token file. It applies to every Azure SDK client in those pods that reads the `AZURE_*` environment variables, not only the database connection. On a virtual machine, such as a CI agent running a local cluster, set `database.external.azure.credential=managedIdentity` instead to use the machine's managed identity: leave `clientId` empty for a system-assigned identity, or set it to a user-assigned identity's client ID. Pods must be able to reach the instance metadata endpoint (`169.254.169.254`).

Use an external server for a new installation. Setting `database.external.host` on an existing release doesn't migrate data: the services start against the external databases, and Helm deletes the in-cluster server's StatefulSet, Service, and `database-secret` (the volume is kept). Don't use `database-secret` as `database.external.existingSecret`. Switching back to the in-cluster server isn't a recovery path either, because the chart generates a new password that doesn't match the users in the kept volume.

The external server holds the resource data, but not every Secret the control plane needs. Before you recreate the cluster against the same server, back up these Secrets in `radius-system` and restore them before you install Radius on the new cluster. The chart generates new keys when they're missing.

- `radius-encryption-key`: sensitive resource fields are stored encrypted with its keys. New keys leave those fields unreadable.
- `radius-aws-fingerprint-key`: UCP stores fingerprints of write-only AWS resource properties made with this key. With a new key, UCP can't tell which of those values changed, so later updates resend unchanged mutable values and miss changes to create-only values.
- The Terraform state Secrets (`tfstate-*`), when recipes use the default Kubernetes state backend. Without them, Terraform can't update or delete the infrastructure it created.

Credentials registered with `rad credential register` are also stored as Kubernetes Secrets, so register them again on the new cluster.

No other code changes are needed. The `DatabaseProvider` will read the
`provider` field and call the matching factory function to produce the client.

## Notable Details

- **Single client instance**: Each provider initializes the client exactly
  once using double-checked locking. All concurrent callers share the same
  client.
- **Optimistic concurrency**: All three `database.Client` implementations
  support ETag-based OCC. The APIServer implementation additionally
  leverages Kubernetes resource versions with retry logic.
- **ID normalization**: Resource IDs are normalized to lowercase with
  leading/trailing slashes. Scope-type IDs (e.g., resource groups) are
  converted to resource-type IDs for uniform storage.
- **Shared conformance tests**: The `test/ucp/storetest` package provides a
  comprehensive test suite that all `database.Client` implementations must
  pass, ensuring behavioral consistency across backends.
- **Generated mocks**: Both `database.Client` and `secret.Client` have
  `mockgen`-generated mocks (`mock_client.go`) for use in unit tests.
