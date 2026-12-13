# Making AWS deployments idempotent

- **Author**: Karishma Chawla (@kachawla)
- **Date**: 2026-10

## Summary

Deploying the same Bicep template twice should leave AWS in the same state as deploying it once. For AWS resources, Radius did not do this before this design. A second deploy could create a duplicate VPC, leave a property set after it was removed from the template, or fail because it resent a password that AWS would not accept again.

All three problems had one cause: UCP kept no state about the AWS resources it deployed. It forwarded each request to the AWS Cloud Control API and then forgot it.

The duplicate VPC shows the core difficulty. For many AWS types, including the VPC, AWS assigns the identifier when it creates the resource, so the template cannot know it ahead of time. That is why every AWS resource in Bicep must declare an `alias`, a label the template author chooses. The alias was meant to let UCP track these resources, but nothing read it.

This design puts the alias to work. UCP keeps a small internal record for each AWS resource, keyed by its alias, that remembers which AWS resource the alias refers to and what Radius last applied to it. That is enough to make redeploys idempotent. Templates do not change.

## Background

### How an AWS resource was deployed before this design

A Bicep template declares an AWS resource with an `AWS.*` type, such as `AWS.S3/Bucket`. The Deployment Engine sent it to UCP's AWS plane, and UCP called Cloud Control to create or update it.

```mermaid
flowchart LR
  T[Bicep template] --> DE[Deployment Engine]
  DE -- "PUT .../Type/{name}<br/>or POST .../Type/:put" --> P["UCP<br/>(stores nothing)"]
  P -- read, then create or update --> CC[Cloud Control API]
  DE -- "poll operation status<br/>(operation ID is the Cloud Control token)" --> P
  P -- GetResourceRequestStatus --> CC
  DE -- "read the result when done:<br/>GET .../Type/{name}<br/>or POST .../Type/:get" --> P
```

The Deployment Engine used one of two routes:

- **PUT `.../AWS.S3/Bucket/{name}`** when the template set `name`. UCP passed `name` to Cloud Control as the AWS identifier.
- **POST `.../AWS.S3/Bucket/:put`** otherwise. UCP looked for the AWS identifier in the request properties, such as `BucketName` for a bucket. If it found one and AWS had that resource, UCP updated it. Otherwise UCP created a new resource.

Cloud Control runs each create or update asynchronously and returns a request token. UCP put that token in the operation URL it returned, without storing it. When the Deployment Engine polled that URL, UCP passed the token back to Cloud Control to get the status.

UCP stored the AWS plane and its credentials. It stored nothing about the resources themselves.

### Why Azure does not have this problem

UCP does not store state for Azure resources either, and does not need to. It forwards them to Azure Resource Manager (ARM), where two things make redeploys simple:

- The name in the template is the resource's identity. A PUT to that name creates the resource the first time and updates it after that.
- A PUT carries the full desired state, so the caller does not have to work out what changed.

Cloud Control differs on both:

- It finds a resource only by its AWS identifier (AWS calls it the primary identifier), and for many types AWS chooses that identifier when it creates the resource. The template cannot know it ahead of time.
- An update is a JSON patch against the resource's current state, so the caller has to work out what to add, change, and remove.

### `name` and `alias`

Each AWS type's schema says which property identifies a resource. For a bucket it is `BucketName`, an ordinary property the template sets like any other, and that is how a template names a bucket. For a VPC it is `VpcId`, which AWS fills in when it creates the VPC. A few types combine several properties. UCP reads the schema to know which properties hold the identifier.

Besides `properties`, every AWS type in Bicep has two fields:

- **`name`** (optional) gives UCP the identifier of a resource that already exists, so UCP can find it without looking in the properties. It does not name a new resource. To create a bucket with a chosen name, the template sets `BucketName`.
- **`alias`** (required) is a label the template author chooses. It was added so UCP could track AWS resources by a stable label, but before this design the Deployment Engine never sent it and UCP never read it, so it had no effect.

## Problem

This template declares a VPC, a bucket, and a database. It is used as the running example through the rest of the doc.

```bicep
extension aws

@secure()
param dbPassword string

resource vpc 'AWS.EC2/VPC@default' = {
  alias: 'app-vpc'
  properties: {
    CidrBlock: '10.0.0.0/16'
  }
}

resource bucket 'AWS.S3/Bucket@default' = {
  alias: 'app-bucket'
  properties: {
    BucketName: 'contoso-app-assets'
    VersioningConfiguration: { Status: 'Enabled' }
  }
}

resource db 'AWS.RDS/DBInstance@default' = {
  alias: 'app-db'
  properties: {
    DBInstanceIdentifier: 'contoso-app-db'
    Engine: 'postgres'
    DBInstanceClass: 'db.t3.micro'
    AllocatedStorage: '20'
    MasterUsername: 'appadmin'
    MasterUserPassword: dbPassword
  }
}
```

Before this design, deploying it a second time, with or without a small edit, went wrong in three ways.

**Duplicates.** A VPC has no identifier the template can set. AWS assigns one, such as `vpc-0a1b2c3d`, when it creates the VPC. On the next deploy UCP had nothing to find that VPC by, so it created another one, `vpc-0e5f6a7b`. The old one stayed in AWS until someone deleted it.

**Removed properties stay set.** Remove `VersioningConfiguration` from the bucket and deploy again: versioning stayed on. When UCP built an update, it kept every property that AWS reported and the template did not mention. Without state, it could not tell a property Radius set earlier from one that AWS defaulted or someone set by hand, so leaving all of them alone was the only safe choice. As a result, nothing Radius set could ever be cleared.

**Write-only values are always resent.** AWS accepts some properties, such as the database's `MasterUserPassword`, but never returns them. UCP could not compare the template's password with the one in AWS, so every deploy sent it again as a password change, even when nothing changed. For types whose password cannot change after create, every redeploy failed.

Each failure comes from one missing piece of memory:

| Failure                     | What UCP needs to remember                                         |
|-----------------------------|--------------------------------------------------------------------|
| Duplicates                  | Which AWS resource this template resource created                  |
| Removed properties stay set | Which properties Radius applied last time                          |
| Write-only values resent    | What value Radius sent last time, without storing the value itself |

## Goals and non-goals

### Goals

- Redeploying a resource whose identifier AWS assigns updates that resource instead of creating another.
- Removing a property from the template clears it in AWS on the next deploy.
- Redeploying an unchanged password or other write-only value changes nothing in AWS.
- Changing a property that cannot change after create fails before UCP calls AWS, with an error that names the property.
- Redeploying a property that AWS reports in a different form, such as reordered subnets or a fuller engine version, changes nothing in AWS.
- Retrying a create whose response was lost does not create a second resource.
- Deleting or redeploying an alias never removes an entry of a shared parent that Radius did not add, such as a user someone added to an IAM group outside Radius.

### Non-goals

- Detecting changes made outside Radius. Radius does not watch AWS between deploys. The next deploy changes back any property the template sets, as it did before this design.
- Moving a resource to a new alias or owner, such as renaming its alias, moving it to another template, or moving the app to another environment. The only way is to delete the resource and deploy it again under the new alias or owner.
- Carrying over AWS resources deployed with Bicep before this change. UCP has no records for them, so a deploy after this change treats them like resources created outside Radius, and deleting them through Radius does nothing in AWS. A migration path would need to keep deleting by AWS identifier, which can delete an unrelated resource whose identifier matches an alias.
- Returning alias-based IDs from a list request. A list of AWS resources still returns IDs that end in the AWS identifier, which do not work for GET because GET expects the alias. Recipes are the main way to deploy AWS resources, and a recipe saves each resource's alias-based ID on the Radius resource, so Radius never needs a list to find them.

## Design overview

UCP stores one **resource record** for each AWS resource it deploys. The Deployment Engine addresses each AWS resource by its alias, so the resource ID ends in the alias instead of the AWS identifier:

```text
/planes/aws/aws/accounts/{account}/regions/{region}/providers/AWS.EC2/VPC/app-vpc
```

This ID is known before the resource exists and never changes, so UCP finds the same record on every deploy. A stable ID also removes the reasons the POST `/:put` and `/:delete` routes exist, and UCP never has to fit an ARN into a resource ID.

The record is `datamodel.AWSResource`, which was an empty placeholder in UCP before this design. These are its main fields. [Native handlers](#native-handlers) use a few more, such as tokens for updates and deletes, described in `pkg/ucp/datamodel/awsresource.go`.

```go
// AWSResource is UCP's record for one AWS resource it deploys, stored under
// the resource ID that ends in the alias.
type AWSResource struct {
    // ID, name (the alias), type, and provisioningState. Provisioning,
    // Updating, and Deleting mean an operation is in progress. Accepted means
    // UCP saved the record before calling AWS, and nothing is polling yet.
    v1.BaseResource

    Properties AWSResourceProperties `json:"properties"`
}

type AWSResourceProperties struct {
    // AWSIdentifier is what Cloud Control finds the resource by, such as
    // vpc-0a1b2c3d. Saved before the create when the properties give it,
    // such as BucketName, and when the create finishes otherwise.
    AWSIdentifier string `json:"awsIdentifier,omitempty"`

    // Owner is who deploys this alias, in the format described in
    // "Alias ownership".
    Owner string `json:"owner"`

    // LastApplied is the properties from the last successful deploy, without
    // write-only values.
    LastApplied map[string]any `json:"lastApplied"`

    // UnresolvedPaths are paths of LastApplied whose value AWS may not have,
    // because an update failed partway or UCP can't tell how it ended. The
    // next deploy sends the template's value at them.
    UnresolvedPaths []string `json:"unresolvedPropertyPaths,omitempty"`

    // Fingerprints holds a fingerprint of each write-only value, as described
    // in "Write-only values".
    Fingerprints *AWSFingerprints `json:"fingerprints,omitempty"`

    // PendingLastApplied and PendingFingerprints hold the new values while an
    // operation is in progress. The worker moves them to LastApplied and
    // Fingerprints when AWS succeeds.
    PendingLastApplied  map[string]any   `json:"pendingLastApplied"`
    PendingFingerprints *AWSFingerprints `json:"pendingFingerprints,omitempty"`

    // PendingOperation is the operation in progress: CREATE, UPDATE, or DELETE.
    PendingOperation string `json:"pendingOperation,omitempty"`

    // ClientToken is a UUID that UCP generates before the first create and
    // sends with every attempt to create the resource, so Cloud Control treats
    // a retry as the same request. Cleared when the create finishes.
    ClientToken string `json:"clientToken,omitempty"`

    // RequestToken is the token Cloud Control returns when it accepts a
    // create, update, or delete. UCP also uses it as the operation ID.
    RequestToken string `json:"requestToken,omitempty"`

    // Handler is what serves the operation in progress, or served the last
    // one: "native" for a native handler, and empty for Cloud Control.
    Handler string `json:"handler,omitempty"`

    // CreateSentAt is when UCP last sent the first create of a native
    // handler. A lookup within the handler's visibility window that finds
    // nothing means AWS may not show the create yet.
    CreateSentAt *time.Time `json:"createSentAt,omitempty"`

    // OwnedMembers are the entries of a shared parent that the alias owns,
    // saved while a create or update of them is in progress or after it
    // failed. Cleared when a deploy succeeds.
    OwnedMembers []map[string]any `json:"ownedMembers"`
}

type AWSFingerprints struct {
    // KeyID is the ID of the HMAC key that made every digest.
    KeyID string `json:"keyId"`

    // Digests maps each write-only property path, such as MasterUserPassword,
    // to the HMAC-SHA-256 of its value.
    Digests map[string]string `json:"digests"`

    // Partial means the digests may not cover every write-only value the
    // resource has, because UCP took the resource over.
    Partial bool `json:"partial,omitempty"`
}
```

```mermaid
flowchart LR
  DE[Deployment Engine] -- "PUT .../Type/{alias}" --> P[UCP]
  P <-- read and save records --> RR[(Data store)]
  P -- start create or update --> H[Cloud Control<br/>or a native handler]
  P -- queue --> W[UCP worker]
  W -- poll until done --> H
  W -- save result --> RR
  DE -- poll operation status --> P
```

In the example, the first deploy creates `vpc-0a1b2c3d` and records it under `app-vpc`. Every later deploy finds that record and updates the same VPC. If the author removes `VersioningConfiguration`, the bucket's record shows that Radius set it, so the next deploy turns versioning off. The database's record holds a fingerprint of `MasterUserPassword`, so an unchanged password is not sent.

The record is internal to UCP. A GET on the resource still reads it from AWS.

## Detailed design

### Deploying a resource

```mermaid
sequenceDiagram
  participant DE as Deployment Engine
  participant U as UCP
  participant DB as Data store
  participant AWS as Cloud Control
  participant W as UCP worker
  DE->>U: PUT .../AWS.EC2/VPC/app-vpc
  U->>DB: Read record
  alt Record found
    U->>AWS: Read by AWS identifier
    U->>U: Compare template, last-applied properties, and AWS
    U->>DB: Save pending values
    U->>AWS: Update only what changed
  else No record
    U->>AWS: Look for an existing resource by name or properties
    U->>DB: Check no other alias's record has the AWS identifier, if known
    U->>DB: Save record with a client token and pending values
    U->>AWS: Create with the record's client token
  end
  U->>DB: Save operation
  U-->>DE: 201 Created
  W->>AWS: Poll until done
  W->>DB: Save AWS identifier, move pending values to last-applied
  DE->>U: Poll operation status
  U->>DB: Read operation
```

A PUT goes through four steps.

**1. Read the record.** If there is no record, this is the first deploy under this alias.

**2. With no record, take over or create.** UCP looks for an existing AWS resource the same way POST `/:put` did before this design: first by `name`, then by the AWS identifier in the properties. Before it takes over or creates a resource whose identifier it knows, UCP checks that no other alias manages it, as described in [Alias ownership](#alias-ownership). If AWS has that resource, UCP **takes it over**: it saves a record and continues as an update. Otherwise UCP creates the resource, unless the template sets `name`, as described in [The `name` field](#the-name-field). Before it creates anything, UCP saves the record with a new client token, and with the AWS identifier when the properties give one. It sends that token with every attempt to create the resource, so Cloud Control treats a retry as the same request instead of creating a second resource.

**3. With a record, compute the update.** If the record still has a client token, its first create has not finished: the PUT gets 409 while that create is in progress, and otherwise resumes it, as described in [Operations](#operations). Otherwise UCP reads the resource from AWS by the identifier in the record, and compares it with the template and the last-applied properties, as described in [Comparing properties](#comparing-properties). If nothing differs, UCP saves the new last-applied properties and fingerprints and returns 200 without calling AWS. Saving them matters when the template starts setting a property that already matches AWS: Radius now owns it, so removing it later clears it.

**4. Finish the operation.** Before it calls AWS, UCP saves the new last-applied properties and fingerprints on the record as **pending values**. It then saves an operation and returns 201. A UCP worker polls Cloud Control, or asks the native handler, until AWS finishes. On success, it saves the identifier if AWS assigned it, moves the pending values to last-applied, and clears the client token.

When an update does not succeed, what UCP keeps depends on whether AWS could have changed anything:

- **AWS rejected the call**, such as for an invalid value: AWS changed nothing, so UCP drops the pending values and the previous last-applied properties stay.
- **AWS may have applied part of it**: the update failed in AWS, the call failed with a network or server error, or Cloud Control no longer has the request. UCP keeps the pending properties as **possibly applied**. It merges them into the last-applied properties, so Radius owns them and a later removal clears them. It also saves each path whose value changed as unresolved, and the next deploy sends the template's value at those paths instead of comparing. UCP can't tell whether AWS has the update's write-only values, so it drops the fingerprints the update changed or added. The next deploy sends those values once.

When a create does not succeed:

- **The create failed in AWS, or AWS rejected the first attempt:** UCP removes the record, so the next deploy starts over.
- **AWS rejected a create sent again with an earlier client token**, for example because it was throttled: UCP keeps the record and returns the error, because the original create may already have succeeded.
- **UCP can't tell whether AWS received the create**, such as after a network error: UCP keeps the record with its client token. The next PUT sends the create again with that token right away, without waiting for the record to go stale. A native handler first looks for the create, as described in [Finding a lost create](#finding-a-lost-create).

### Comparing properties

UCP compares properties by path, the way `GeneratePatch` in `pkg/aws/operations` did before this design: nested objects are flattened, so `VersioningConfiguration/Status` is one property. A map key that contains `/`, such as a KMS grant's encryption context key, stays one part of the path: UCP escapes it as a JSON Pointer does. An array is one value, so if any item differs, UCP sends the whole array.

AWS often reports a value in a different form than the template set it. UCP uses the type's schema, which it already loads with `DescribeType`, so that these count as unchanged:

- **Arrays where order does not matter.** The schema marks them `"insertionOrder": false`, such as `SubnetIds` on a DB subnet group and `Tags` on most types. UCP compares them ignoring order, because AWS returns their items in its own order.
- **Values AWS rewrites.** The schema's `propertyTransform` turns the template's value into a pattern that AWS's value must match. For example, an RDS `EngineVersion` of `8.4` matches a running `8.4.11`, and `DBInstanceIdentifier` is compared in lowercase. UCP supports the functions most schemas use: `$lowercase`, `$uppercase`, `$join`, and `$string`, and alternatives joined by `$OR`. A property whose transform uses any other function is compared as it is.
- **Empty values AWS leaves out.** A template that sets a list to `[]` or a string to `""` often reads back with nothing there. That counts as unchanged when the last deploy set the same value, or when the property is create-only, because sending it could only fail with 400.

Without these rules, an unchanged redeploy of an RDS instance sends `EngineVersion` again. When the running minor version is below AWS's default for `8.4`, RDS upgrades the database to that default and reboots it right away. A template that names the instance in mixed case would also fail every redeploy, because `DBInstanceIdentifier` cannot change after create and AWS reports it in lowercase.

| Property                                                                     | What UCP does                                                                                                                                             |
|------------------------------------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------|
| In the template, and different from AWS                                      | Sends it                                                                                                                                                  |
| In the template, at a path an earlier update left unresolved                 | Sends it without comparing, because AWS may hold either value                                                                                             |
| Write-only, in the template                                                  | Sends it only when it differs from its fingerprint. A value with no usable fingerprint is handled as described in [Write-only values](#write-only-values) |
| In the last-applied properties, but not in the template                      | Clears it, because Radius set it and the template no longer asks for it                                                                                   |
| Returned by AWS, but in neither the template nor the last-applied properties | Leaves it alone, because AWS or someone else set it                                                                                                       |
| Create-only, and changed or removed in the template                          | Fails with 400 naming the property, without its value, because AWS cannot change or clear it after create. Nothing is sent to AWS                         |

### Write-only values

A **write-only property** is one AWS accepts but never returns. The record never stores these values, and they are left out of the last-applied properties. Instead, the record stores a fingerprint of each one: an HMAC-SHA-256 of the value, made with a random key that lives in its own Kubernetes Secret, `radius-aws-fingerprint-key`, which UCP mounts read-only. The key is never in the data store, so someone who can read the data store cannot recover a short password by hashing guesses. The HMAC covers a version label, the resource ID in lowercase, the property path, and the value encoded as JSON, each prefixed with its length. So a fingerprint matches only the same value at the same path on the same resource, and a later change to this encoding cannot match an old fingerprint. A write-only property inside array items, such as a password on each user in a list, is covered by one fingerprint of the whole array, because the array is one value.

A write-only value has no usable fingerprint in two cases: UCP just took the resource over, or the key was replaced. The key does not rotate on a schedule, but the record stores the ID of the key that made its fingerprints, apart from the digests, so UCP can tell when an old key made them. UCP handles a value with no usable fingerprint like this:

- A value that can be updated, such as `MasterUserPassword`, is sent once.
- A value that cannot change after create is not sent, and the deploy does not fail, because UCP cannot tell whether it changed.

Either way, UCP then saves a fingerprint made with the current key. Before this design, UCP never sent a write-only value that cannot change after create, so this keeps that behavior for taken-over resources.

### The `name` field

`name` lets a template take over an AWS resource that already exists, instead of creating a new one. For example, a platform team created `vpc-0a1b2c3d` in the AWS console, and the app's template should manage it from now on:

```bicep
resource vpc 'AWS.EC2/VPC@default' = {
  alias: 'app-vpc'
  name: 'vpc-0a1b2c3d'
  properties: {
    CidrBlock: '10.0.0.0/16'
  }
}
```

On the first deploy there is no record for `app-vpc`, so UCP finds `vpc-0a1b2c3d` in AWS and takes it over. From then on, Radius manages that VPC as if it had created it, and UCP finds it through the record. If the template later changes `name` to a different VPC, the deploy fails with 409, because `app-vpc` already points to `vpc-0a1b2c3d`.

If AWS has no resource with that `name`, the deploy fails with 400 before UCP calls AWS, for example when `name` has a typo. Creating a resource would not help, because its identifier would come from the properties or from AWS, not from `name`, and every later deploy would fail with 409. The one exception is when the properties set the same identifier, such as `name: 'contoso-app-assets'` with `BucketName: 'contoso-app-assets'`. Then UCP creates the bucket under that name.

`name` stays on AWS types because removing it would break templates that set it, and because it is the only way to take over a resource whose identifier AWS assigns. A template cannot set `VpcId` in `properties`.

### Alias ownership

Nothing read `alias` before this design, so existing templates may reuse one. For example, a recipe that sets `alias: 'vpc'` might be used by two apps in the same account and region. Once the alias decides which resource a deploy updates, the second app's deploy would update the first app's VPC.

To prevent that, each record stores an owner. The owner is one string of Radius IDs, separated by `;`:

- for a recipe: `recipe;<application ID>;<environment ID>;<Radius resource ID>`
- for a template deployed with `rad deploy`: `deploy;<resource group ID>;<application ID>;<environment ID>`, with an empty application ID when there is no application

Two owners match when the strings are equal, ignoring case, because Radius IDs are not case-sensitive.

The record says who owns the alias, so each request has to say who is asking. UCP cannot work that out on its own, because a request carries only the alias-based ID and the properties. The caller sends the owner in a header, as described in [Changes outside UCP](#changes-outside-ucp). A PUT or DELETE without the header fails with 400. A PUT or DELETE from the same owner proceeds as usual. One from a different owner fails with 409, naming the alias and the owner that holds it, and nothing changes in AWS.

An AWS resource has one record, and so one alias that updates and deletes it. Two aliases can point at the same resource, for example when two recipes set the same `BucketName`, or when a template sets `name` to a VPC that another alias created. So before UCP takes over a resource, or creates one whose identifier the properties give, it searches the records in the same account, region, and type for that AWS identifier. If a record under another alias has it, the deploy fails with 409 naming that alias, and nothing changes in AWS. Because UCP saves the identifier before a create when the properties give it, the search also finds a create that is still in progress. The search and the save are separate steps, so two deploys that take over the same resource at the same moment can both succeed. This needs two apps to deploy the same resource within seconds of each other, so the design accepts it.

An app that needs a resource another app owns references it with `existing`, which reads it without managing it.

Recipe authors make aliases unique by building them from `context.aws.resourceNameHash`, a new recipe context value that works like `context.azure.resourceNameHash`: a hash of the AWS account and region, application ID, environment ID, and Radius resource ID.

### Reading and `existing`

A GET by alias reads the record and then reads AWS by the AWS identifier. It always reads AWS, so the result shows changes made outside Radius.

Every `existing` block has an alias, because Bicep requires one, so the Deployment Engine picks the route by whether the block also sets `properties` or `name`. It does not read AWS schemas, so it cannot tell which properties are identifiers. GET by alias ignores `name`, so a block that sets `name` must use POST `/:get` to read a resource Radius did not create.

| `existing` block                                                    | Route                                                                                                                                                                       |
|---------------------------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Sets `properties` or `name`, such as `LogGroupName` for a log group | POST `/:get`, with `name` in the request body. UCP reads AWS by `name` if it is set, and otherwise by the identifier in the properties, for resources Radius did not create |
| Sets neither, only an alias                                         | GET by alias. UCP reads the record and then AWS, so one template can reference a VPC that another created without its ID. 404 if there is no record                         |

Neither route saves a record or checks the owner, because reading another owner's resource does not change it. A type whose Bicep `properties` field is required cannot use an alias-only `existing` block.

### Deleting a resource

A DELETE by alias reads the record, checks the owner, deletes the resource in AWS by the record's identifier, and then removes the record. If AWS says the resource does not exist, UCP only removes the record. If there is no record, UCP returns 204 without calling AWS, so a retried DELETE never deletes a different resource that happens to have the alias as its identifier.

A record with a client token but no AWS identifier has a first create that AWS may have accepted. UCP marks the record in progress, so a competing PUT gets 409 instead of sending the same create. Then it sends the create again with that client token, gets the identifier from Cloud Control's original request, and deletes the resource. A native handler finds the create as described in [Finding a lost create](#finding-a-lost-create).

- The resend never includes write-only values, and UCP clears the pending fingerprints, because the resend may be what creates the resource. If AWS never received the first create, this creates the resource and then deletes it.
- If AWS rejects the resend, the DELETE returns that error and keeps the record, because the original create may have succeeded.
- Cloud Control only remembers a client token for 36 hours, so after that the resend can create a second resource.

UCP removes the record without calling AWS only when it has neither an identifier nor a client token.

### Operations

The Deployment Engine polls UCP for operation status, before and after this design. What changed is who talks to Cloud Control:

- **Before this design**, UCP passed each poll straight to Cloud Control, using the request token in the status URL. Nothing in UCP saw an operation finish.
- **With this design**, UCP saves an operation for every create, update, and delete, and answers polls from its data store. A UCP worker polls Cloud Control with the request token and updates the record when AWS finishes.

This is the standard ARM-RPC pattern: the resource provider owns its async operations, and the client only polls. UCP already works this way for resource groups and resource providers.

A second PUT or DELETE while an operation is in progress gets 409. Before every create, update, and delete it sends to AWS, UCP saves the record marked as in progress, so a competing PUT or DELETE gets 409 from that moment, even before the operation is queued. The worker saves the record each time it polls. A record that nothing has saved for 10 minutes is stale, because UCP stopped before it queued the operation or the worker stopped polling. The next PUT or DELETE resumes a stale operation instead of getting 409:

| Stale operation                   | What the next request does                                                                                                                                                         |
|-----------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Any, with a request token         | UCP queues the operation again, and the worker polls the original request                                                                                                          |
| A create without a request token  | UCP sends the create again with the record's client token, so Cloud Control returns the original request if AWS received it                                                        |
| An update without a request token | AWS may have applied it, so UCP keeps its values as possibly applied, as described in step 4 of [Deploying a resource](#deploying-a-resource). Then UCP continues with the request |
| A delete without a request token  | UCP sends the delete again. If AWS says the resource does not exist, UCP removes the record                                                                                        |

When the resumed operation is a different kind from the request, such as a PUT that finds a stale delete, UCP resumes the operation and returns 409, so the caller retries once it finishes.

An operation that a newer one replaced, such as a stale operation another request resumed, never writes its result to the record. The worker checks that the record still shows the operation before it saves anything.

UCP queues Cloud Control operations with a 37-hour timeout instead of the async worker's default of 2 minutes. Cloud Control applies each type's own time limit, up to 36 hours, so UCP never gives up on a request that Cloud Control is still running. A long create, such as an RDS instance that takes 30 minutes, never looks stale while the worker is polling it.

### Native handlers

Cloud Control cannot create some AWS types in some regions, and some AWS resources, such as an S3 bucket's Requester Pays setting, have no CloudFormation type at all. For these, UCP calls the AWS service's own API through a **native handler**, one for each type. A native type uses the same record, owner check, identifier search, property comparison, fingerprints, pending values, and stale rules as a Cloud Control type. This section covers what differs. [Native handlers in AWS Support in UCP](../../../docs/ucp/aws.md#native-handlers) describes the handler interface.

#### Choosing a handler

UCP picks the handler for each type and region:

| Type                                                                   | Handler                                                                                                                                                                                                         |
|------------------------------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Has no CloudFormation type                                             | Its native handler                                                                                                                                                                                              |
| Has a native handler, and Cloud Control cannot create it in the region | Its native handler                                                                                                                                                                                              |
| Has a native handler, and Cloud Control can create it in the region    | What the handler declares. A handler keeps its type when it does something Cloud Control doesn't, such as taking a final snapshot when it deletes a DocumentDB cluster. Otherwise Cloud Control serves the type |
| Any other type                                                         | Cloud Control                                                                                                                                                                                                   |

An operation always finishes with the handler that started it, which the record saves, even if the region gains or loses Cloud Control support in the meantime.

For a native operation, UCP makes the operation ID, and the worker asks the handler for progress until the operation finishes or the handler's timeout passes.

#### Finding a lost create

When a create's response is lost, UCP has to find out whether AWS made the resource before it sends the create again. Each handler does this in one of three ways:

| What the handler knows                                                              | How UCP finds the create                                                                                                                                               |
|-------------------------------------------------------------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| The identifier, before the create, because the template sets it or UCP generates it | UCP saves the identifier on the record before the create, and reads AWS by it                                                                                          |
| Nothing before the create, and the AWS API takes an idempotency token               | UCP sends the create again with the record's client token, and AWS returns the first resource                                                                          |
| Nothing before the create, and the AWS API takes no token                           | The handler searches AWS for the resource, by a tag with the client token or by values AWS keeps unique. UCP sends the create again only when the search finds nothing |

UCP marks the record in progress before it searches or sends the create again, so two requests don't send it at the same time.

#### When AWS doesn't show a create yet

Some AWS reads and lists show a new resource a few seconds after the create. Until then, a lookup can't tell "AWS doesn't show it yet" from "AWS never got the create". Getting this wrong leaves a resource in AWS with no record, or creates a second one.

So each native handler declares how long AWS may take to show a create, called its **visibility window**, of at most 2 minutes. UCP saves on the record when it last sent the create. Within the window, plus 5 seconds for clock differences between UCP replicas, a lookup that finds nothing means "unknown", not "missing":

- The worker keeps reading until AWS shows the create or the window passes.
- A PUT or DELETE looks again, with short pauses, for at most 20 seconds in all, so the request stays within the Kubernetes API server's 60-second limit. If AWS still doesn't show the create, the request gets 409 with the seconds to wait, keeps the record, and sends nothing.
- The send time stays after the create finishes. Within the window, a PUT that reads nothing does not create the resource again as if someone had deleted it outside Radius, and a DELETE that AWS answers with "not found" keeps the record.

A record that an older UCP saved has no send time, so UCP uses the time the record was last saved. The request or the worker saves that time on the record before it saves anything else, so later saves do not move the window.

#### Waiting for a busy resource

Some AWS resources can't change while they, or a resource they depend on, are busy. For example, DocumentDB backs up a new cluster right after it is available, and modifies or deletes a cluster only while it is available. A handler reports a busy resource as **not ready**: AWS changed nothing, so the same call can be sent again later.

- When the handler sets a ready timeout, such as 30 minutes, UCP accepts the request with 201 or 202, and the worker sends the call once AWS can take it. It sends the same client token, update token, or delete token, so a delete that waited still takes one final snapshot. If the timeout passes, the operation fails with 409, and nothing was sent to AWS.
- A call that carries a write-only value can't wait, because UCP never stores the value for the worker to send. It gets 409 with the reason, and so does a call to a handler without a ready timeout.
- UCP waits only for the first attempt of an operation. A call that sends an operation AWS may already have, such as a delete sent again after a lost response, gets 409 while the resource is busy.

Only one worker sends a waiting call. It claims the call on the record before it calls AWS.

#### Entries of a shared parent

Some native types are entries in a parent that others can add to as well, such as a user in an IAM group, a certificate on a load balancer listener, or a Lake Formation permission. Radius must remove only the entries it added. An entry the parent had before, such as one added outside Radius, stays through a take-over, an update, a failed deploy, and a delete, even when the template lists it.

- Before a create, UCP reads which of the template's entries the parent already has. The create adds only the others, and the alias owns only those.
- When an update fails, or UCP stops during it, the alias owns the entries it owned before, minus the removals AWS confirmed, plus the entries the update may have added. Those are the entries the read before the update didn't show, whose add succeeded, may have reached AWS, or was in flight. When AWS rejects the update, ownership stays as it was.
- The handler saves the entries the alias owns on the record right before each call that adds entries, and right after each removal AWS confirms. If UCP stops, the alias owns what the last save says. A successful deploy clears the saved entries.
- A removal AWS didn't confirm, such as one whose response was lost, keeps the entry owned, and the deploy fails with 500.
- A deploy that lists an entry another alias holds gets 409 naming that alias. An alias whose operation is running holds every entry its template lists. An update UCP stopped in holds, once it is stale, only the entries it owns, so an entry it never sent doesn't block another alias. As with the identifier search, the check and the save are separate steps, so two deploys that add the same entry at the same moment can both hold it. The entry then stays until the last alias that lists it is deleted.

The saves around each call leave one gap. If UCP stops after it saves the entries for an add but before it sends that call, the record owns an entry the update never added. If someone adds that entry outside Radius before UCP resumes, a later delete removes it.

#### Checking a template

A native handler or the AWS SDK can drop a value the template sets. For example, the SDK leaves out an enum set to `""`, so AWS keeps its old value and every redeploy sends the same update. A native handler rejects a `""` that AWS can't take with 400, before it calls AWS. For an enum, the error names the values AWS accepts.

A handler can also check a template before UCP does anything with it. UCP reads the record, picks the handler that serves the PUT, and runs the check before it resumes, saves, or takes over anything. So a rejected template is never saved for a later DELETE to send again.

These checks apply only to a template being created or updated. An `existing` lookup, an identifier, and a lost create that UCP finds or sends again from the record use the stored values as they are, so a resource created before a check existed can still be read and deleted.

#### Calls the SDK retried

The AWS SDK retries a call after some errors, such as a 500 or a throttle. When an earlier attempt may have reached AWS, AWS's answer to the last attempt doesn't show that nothing changed. So a native handler reports that call's outcome as unknown. UCP handles it like any call whose outcome is unknown, as described in step 4 of [Deploying a resource](#deploying-a-resource), and answers 500, or 429 when AWS throttled the last attempt.

#### Other differences

- A type whose identifier names one resource across the whole account, such as an IAM user-to-group addition, is searched for in every region of the account.
- A type can declare what a DELETE does: delete the resource, set it back to AWS's default, remove only the record, keep both the resource and the record, or fail with 400.

### Changes outside UCP

**Deployment Engine.** For AWS resources, the Deployment Engine:

- sends PUT by alias instead of POST `/:put`
- sends `name`, when the template sets it, in the request body instead of the URL, because the URL now ends in the alias
- copies `owner` from the deployment's `providerConfig` into a header on each AWS PUT and DELETE
- reads an `existing` resource as described in [Reading and `existing`](#reading-and-existing)

**Bicep recipe driver.** Sets a new `owner` field in the deployment's `providerConfig`, which the Deployment Engine already reads to find the AWS account and region. It also sends the owner in a header on each DELETE of a recipe's output resources, because it sends those DELETEs to UCP itself.

**Recipe context.** Adds `context.aws.resourceNameHash` for building unique aliases.

**`rad deploy`.** Sets the same `owner` field.

**Helm chart.** Generates the HMAC key once at install, keeps it across upgrades, and mounts it into UCP, the same way it creates `radius-encryption-key`.

**UCP routes.** POST `/:put` and `/:delete` are removed. POST `/:get` stays for `existing` references with properties.

**Bicep types.** No change. `alias` is already required.

The Deployment Engine lives in its own repo, but the Radius chart deploys it together with UCP, so both changes ship in the same Radius release.

## Failure handling

One rule runs through every case: when UCP cannot tell whether a resource exists, it fails instead of creating one. UCP saves state before it calls AWS and moves it forward only after AWS confirms, so a retry always has enough to pick up where the last attempt stopped.

**Rejected before anything changes in AWS.** The user fixes the template or setup, or waits for the running operation, and deploys again.

- A record exists, but the template names a different AWS identifier: 409 naming the alias and both identifiers.
- Another owner holds the alias: 409 naming the alias and that owner.
- The owner header is missing: 400.
- Another alias's record has the same AWS identifier: 409 naming that alias.
- The template sets `name`, AWS has no such resource, and the properties do not set the same identifier: 400 naming `name`.
- Another operation is in progress on the resource: 409.
- A create-only property changed or was removed: 400 naming the property, without its value.
- The alias contains `/`: 400, because the alias becomes the last part of the resource ID.
- A native handler can't use a template value, such as `""` for an enum: 400 naming the property.
- The template lists an entry of a shared parent that another alias holds: 409 naming that alias.
- AWS can't take the call yet because a resource is busy, and the call can't wait: 409 with the reason.
- The HMAC key Secret is missing or unreadable: an AWS PUT whose template sets a write-only value, such as a password, fails with 500 naming the Secret before UCP saves anything or calls AWS, because UCP needs the key to make or compare that value's fingerprint. Other AWS PUTs, reads, deletes, and other UCP requests still work. UCP also logs an error when it starts without the key, so a broken install shows up before the first deploy that sets a password.
- AWS rejects a create, update, or delete: 400 with AWS's message. A rejected resend of an earlier create keeps the record, as described in step 4 of [Deploying a resource](#deploying-a-resource).

**Safe to retry.** A retry picks up where the last attempt stopped, and nothing is created twice.

- AWS throttled the call: 429 with the code `Throttled`, which the Deployment Engine retries. A call AWS throttled on every attempt changed nothing.
- AWS may not show a native create yet: 409 with the seconds to wait. The record stays, and nothing is sent to AWS, as described in [When AWS doesn't show a create yet](#when-aws-doesnt-show-a-create-yet).
- The SDK retried a native call after an attempt that may have reached AWS, or AWS didn't confirm the removal of an entry: 500. The values stay possibly applied, and the entry stays owned.
- A waiting operation passes its ready timeout: the operation fails with 409, and nothing was sent to AWS.

- Reading or searching records fails for a reason other than "not found": 500, which the Deployment Engine retries. A failed read is never treated as "no record", because UCP would then create a duplicate.
- Saving a record or pending values fails before UCP calls AWS: 500, and AWS is not called.
- Reading the resource from AWS fails for a reason other than "not found": the deploy fails, and nothing is created or changed.
- UCP stops after AWS accepted a create, before it saved the request token: the retry sends the same client token, and Cloud Control returns the first request. Cloud Control only remembers a client token for 36 hours, so a retry after that creates a second resource. A native handler finds the create as described in [Finding a lost create](#finding-a-lost-create). If AWS takes longer than the handler's visibility window to show the create, UCP can still miss it.
- UCP stops before it queues an operation, or the worker stops polling: the record stays in progress, so other requests get 409. After 10 minutes the record is stale, and the next PUT or DELETE resumes the operation, as described in [Operations](#operations).
- A call to AWS fails with a network or server error, so UCP can't tell whether AWS received it: the deploy fails, and the next deploy sends a create again with the same client token, or sends an update's values again, as described in step 4 of [Deploying a resource](#deploying-a-resource).
- Cloud Control no longer has the request the worker is polling: the operation fails and asks the user to deploy again. An update's values are kept as possibly applied.
- Saving the result fails after AWS finished: the worker retries, and the operation stays in progress until the result is saved.
- Removing the record fails after AWS deleted the resource: the worker retries until it is removed.

**Repaired by the next deploy.**

- The resource was deleted outside Radius: AWS returns "not found", so UCP creates it again and updates the record. For a native type that UCP created, this happens only after the create's visibility window.

## Security

- Write-only values are never stored. The record keeps only keyed fingerprints, and the key lives in its own Kubernetes Secret, not in the data store.
- Helm also keeps the HMAC key in its release history, because the chart generates the Secret. Anyone who can read Helm release history or its backups can recover the key. The fingerprints protect against someone who can read only the data store, not against those readers.
- Errors name properties but never include their values.
- The owner check stops one app from changing another app's resource through a shared alias by accident. It is not access control: the caller sets the owner header, so anyone who can call UCP can send any owner.
- UCP uses the same AWS credential as before this design. A DELETE that recovers an uncertain create sends the create again, so a credential that can only delete is not enough. The credential already needs create permissions to deploy the resource. A create of entries in a shared parent reads the parent first, so it also needs the type's read permission.

## Test plan

- **Unit tests**, in `pkg/ucp/frontend/controller/awsproxy`, `pkg/ucp/aws/records`, and `pkg/aws/operations`
  - take over or create when there is no record: by `name`, by properties, and neither
  - each row of the property comparison table, including nested paths, a changed array item, and a removed create-only property
  - a DB subnet group whose `SubnetIds` AWS returns in a different order: no AWS call
  - an RDS instance with `EngineVersion: 8.4` against a running `8.4.11`: no AWS call. Changing the template to `8.0` sends it
  - an RDS instance whose template sets `DBInstanceIdentifier` in mixed case: no 400 and no AWS call
  - a property whose `propertyTransform` uses an unsupported function: compared as it is
  - a template `[]` or `""` that AWS leaves out: no AWS call
  - a map key that contains `/`: one part of the path, and no AWS call when unchanged
  - the client token on a retried create
  - a record saved before an AWS call: a competing PUT or DELETE gets 409, even before the operation is queued
  - a stale operation that the next request resumes: with a request token, a create without one (sent again with the same client token), an update without one (pending properties merged into last-applied, fingerprints the update changed or added dropped, and the others kept), and a delete without one (sent again, and not-found removes the record)
  - a long operation that the worker keeps polling, which neither goes stale nor hits the async worker's timeout
  - pending values moved to last-applied on success, dropped when AWS rejects an update, and kept as possibly applied, with unresolved paths, when an update fails in AWS or its outcome is unknown. The next deploy sends the template's value at unresolved paths
  - the record removed when a create fails, and a failed save retried
  - a throttled AWS call: 429
  - a create rejected on its first attempt (record removed), and a create sent again with an earlier client token that AWS rejects, for example with `ThrottlingException`, on PUT and on DELETE (record kept, error returned, no 204)
  - the no-op path saving last-applied properties, so a property the template starts setting is cleared when removed later
  - fingerprints: the record stores the key ID once, apart from the digests, and a digest matches only the same value at the same path on the same resource
  - a taken-over resource with write-only values and no fingerprints: an updatable value is sent once, a create-only value is not sent and does not fail, and fingerprints are saved
  - `name` taking over an existing resource, `name` that differs from the record, `name` that matches nothing in AWS (400), and `name` that matches the identifier in the properties (create)
  - the owner: a missing header (400), a different owner on PUT and DELETE (409), owners that differ only by case (match), and one app deployed to two environments in one resource group (409)
  - another alias's record with the same AWS identifier (409), including one whose create is still in progress and a VPC taken over by `name` after another alias created it
  - DELETE by an alias; by an alias whose resource AWS no longer has (record removed); by an alias whose record has a client token but no identifier (create sent again with that token and without write-only values, pending fingerprints cleared, then the resource deleted); by one with neither (record removed, nothing sent to AWS); and by an alias with no record (204, nothing sent to AWS)
  - a missing HMAC key: UCP logs an error at startup, an AWS PUT that sets a write-only value fails with 500 before saving a record or calling AWS, and an AWS PUT without one, reads, and deletes still work
  - operation status from UCP's data store
  - a handler for each kind of type, and an operation that finishes with the handler that started it after the region's routing changes
- **Shared suite for native handlers**, in `pkg/ucp/aws/native/nativetest`, which every native handler runs against an in-memory AWS
  - a create lost before and after it reached AWS, for each way of finding a lost create
  - a create AWS shows late: the worker waits, a PUT or DELETE finds it within the request or gets 409, and a record an older UCP saved gets a send time
  - a busy resource: the request is accepted, the worker sends the call with the same tokens, a call with a write-only value gets 409, and the ready timeout fails the operation with 409
  - entries of a shared parent: each call of a create or update rejected, lost before it reached AWS, and lost after it took effect, and UCP stopping after each call. The record then owns exactly the entries the alias may have added
  - a throttle before each call, and a throttled retry of a call whose response was lost
  - a redeploy of an empty list or string: no AWS call
  - a template a handler's check rejects: nothing saved, and a lost create's stored values still read
- **Functional tests through `rad deploy` and the Deployment Engine**
  - deploy a CloudWatch Logs query definition twice, and check that one exists. AWS assigns its identifier, like a VPC's
  - remove a property, and check that it is cleared
  - redeploy an unchanged write-only value, and check that the redeploy succeeds
  - delete a recipe with two AWS output resources, and check that both are gone
  - change a create-only property, and check for the 400
  - reference a resource created by another template with an alias-only `existing` block, and check that the read returns it
  - redeploy and delete each native type, and check that a delete takes one final snapshot where the type takes one
- **Deployment Engine tests**: PUT by alias, the owner header, and the `existing` routes

## Alternatives considered

### Patch the current UCP flow

Keep resource IDs that end in the AWS identifier, keep the POST routes, and add each missing piece separately:

```mermaid
flowchart LR
  DE[Deployment Engine] -- "POST .../:put<br/>+ resource key header" --> P[UCP]
  P <--> L[(Identifier links)]
  P <--> R[(Last-applied records)]
  P --> H[Cloud Control]
  DE -- "operation status:<br/>UCP store, then Cloud Control" --> P
```

- The Deployment Engine sends a new header with a stable key for each template resource, and UCP stores a link from that key to the AWS identifier.
- UCP escapes `/` in AWS identifiers, because an ARN as the last ID segment breaks the resource ID.
- UCP stores last-applied properties in a separate record.
- UCP tracks operations in its own store, so it can save last-applied properties when AWS finishes. The status route checks UCP's store first, then asks Cloud Control.

|                                                           | Patch the current flow              | Resource records (this design)                     |
|-----------------------------------------------------------|-------------------------------------|----------------------------------------------------|
| Resource ID ends in                                       | AWS identifier, escaped             | Alias                                              |
| How a resource is found again                             | Header key, then a link table       | Record found by alias                              |
| Deployment Engine change                                  | Send a new header with a stable key | Send the alias as the resource name, and the owner |
| Bicep change                                              | None                                | None, the alias is already required                |
| POST `/:put` and `/:delete`                               | Kept                                | Removed                                            |
| Where the AWS identifier and last-applied properties live | Two stores                          | One record                                         |
| Operation status                                          | UCP store, then Cloud Control       | UCP store                                          |
| Existing AWS deployments                                  | Keep working                        | Not carried over, see [Non-goals](#non-goals)      |

Each piece is small, and existing AWS deployments keep working. But the resource ID still changes form between the first deploy and later ones, the POST routes stay, and one resource's data is split across several stores. This option treats each symptom. Resource records fix the cause, remove code instead of adding it, make AWS work like the rest of Radius, and use the alias every template already sets. The cost is a larger change, and AWS resources deployed before this change are not carried over.

### Other alternatives

- **Keep state in the Deployment Engine.** A deployment is a log of one run, not a long-lived object, so it is the wrong place for state that must survive across runs.
- **Find resources again by AWS tags.** One recipe can create several resources of the same type, some types cannot be tagged, and two deploys running at once can both decide to create.
- **Require `name` instead of using the alias.** This is a breaking Bicep change, when every template already sets the alias.
- **Key the record by owner and alias, so each owner gets its own resource.** Two Radius resources would then hold the same resource ID for different AWS resources.
