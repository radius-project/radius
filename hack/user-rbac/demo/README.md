# User RBAC team demo

## Purpose

Show user-facing Radius RBAC with three people on one team:

| Person         | Kubernetes identity                        | Radius access                                                                                                                        |
|----------------|--------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------|
| `radius-admin` | user `radius-admin`, group `radius-admins` | Radius administrator for the installation                                                                                            |
| `alice`        | user `alice`                               | Custom `platform-engineer` role on the platform resource group                                                                       |
| `bob`          | user `bob`                                 | Custom `app-developer` role on the team resource group, and the built-in `environment-deployer` role on the staging environment only |

The demo covers these scenarios:

1. The administrator creates the `platform-engineer` and `app-developer` roles and assigns them with Bicep: [platform-access.bicep](platform-access.bicep) in the platform resource group (alice's role, and bob's `environment-deployer` assignment on staging) and [developer-access.bicep](developer-access.bicep) in the team resource group (bob's role).
2. Alice deploys the `staging` and `production` environments and the `redis-pack` recipe pack ([platform.bicep](platform.bicep)), then edits the recipe by redeploying with a new `maxMemory`.
3. Bob cannot create an environment ([developer-environment.bicep](developer-environment.bicep)) or a recipe pack ([developer-recipe-pack.bicep](developer-recipe-pack.bicep)).
4. Bob deploys an application with a Redis cache ([storefront.bicep](storefront.bicep)) to staging. Alice's recipe ([redis-recipe.bicep](redis-recipe.bicep)) runs Redis with her edited setting.
5. Bob cannot deploy the same application to production.
6. Alice cannot create roles or grant access ([platform-self-grant.bicep](platform-self-grant.bicep), `rad auth role create`, `rad auth assignment create`). The administrator can.

## Prerequisites

Follow [Testing the user RBAC prototype](../../../docs/contributing/contributing-code/contributing-code-tests/user-rbac-poc.md) through `poc.sh up`, using a fresh cluster. Do not run `poc.sh test` on it first: the demo initializes authorization, which can happen only once per cluster.

The cluster nodes must be able to pull `registry:2.8.3` and `ghcr.io/radius-project/mirror/redis:6.2`.

## Steps

Run from the repository root:

```sh
export RBAC_POC_CLUSTER=radius-user-rbac-poc-demo
bash hack/user-rbac/poc.sh up
bash hack/user-rbac/demo.sh
```

Set `DEMO_PAUSE=true` to stop before each step during a presentation, and `DEMO_SKIP_BUILD=true` to reuse the built `rad` and Bicep extension. Each command prints its exit status and the `[PASS]` or `[FAIL]` verdict. The full output is in `dist/$RBAC_POC_CLUSTER/demo/demo.log`.

The script runs these steps:

| Step | Who          | Action                                                        | Expected result                                                           |
|------|--------------|---------------------------------------------------------------|---------------------------------------------------------------------------|
| 0    | alice        | Publish `redis-recipe.bicep` to the in-cluster registry       | Published                                                                 |
| 1    | radius-admin | Initialize authorization, then preview and enable enforcement | `Enforce`                                                                 |
| 2    | radius-admin | Create resource groups, deploy both access templates          | Two roles and three assignments exist; discovery role granted with `rad`  |
| 3    | alice        | Deploy `platform.bicep`                                       | `redis-pack`, `staging`, and `production` exist                           |
| 4    | alice        | Redeploy with `maxMemory=128mb`                               | `rad recipe-pack show redis-pack` shows `128mb`                           |
| 5    | bob          | Deploy an environment, then a recipe pack                     | Denied: `Radius.Core/environments/write`, `Radius.Core/recipePacks/write` |
| 6    | bob          | Deploy `storefront.bicep` to staging                          | Application and Redis cache exist; Redis runs with `--maxmemory 128mb`    |
| 7    | bob          | Deploy `storefront.bicep` to production                       | Denied: `Radius.Core/environments/read`; nothing created                  |
| 8    | alice        | Create a role and assignment with Bicep and with `rad auth`   | Denied: `roleDefinitions/write` and `roleAssignments/write`               |
| 8    | radius-admin | Create a role with `rad auth role create`                     | Created                                                                   |

To run your own commands as a person after the script, use the same isolated configuration:

```sh
DEMO="dist/${RBAC_POC_CLUSTER}/demo"
RAD="$PWD/dist/$(go env GOOS)_$(go env GOARCH)/release/rad"
(cd "${DEMO}" && HOME="$PWD/home" KUBECONFIG="$PWD/home/.kube/config" \
    "${RAD}" auth whoami --config rad.json --workspace bob)
```

Replace `bob` with `alice` or `radius-admin`. Bob's workspace defaults to the team resource group and the staging environment. Alice's defaults to the platform resource group. The administrator's defaults to the access resource group, which holds the custom roles.

## Verification

The script ends with `Demo finished: N passed, 0 failed` and exits 0. A denial passes only if `rad` fails with `AuthorizationFailed` and names the expected permission.

## Prototype limits

- Users never sign in to Radius. Radius uses the user and groups the Kubernetes API server authenticated. The demo has no real cluster users, so one administrator kubeconfig impersonates each person (`as: alice`). A real cluster authenticates users with its own identity provider, and Radius behaves the same.
- The bootstrap uses the `initializeAuthorization` API directly; `rad` has no bootstrap command yet.
- Kubernetes `system:authenticated` users get a discovery role so `rad deploy` can list resource providers. The script grants it with `rad auth`, because a Bicep role assignment's scope must be inside the deployment's resource group, and this one is at the plane.
- `rad deploy` reads the target environment before deploying, so bob's production denial names `Radius.Core/environments/read` rather than `Radius.Core/environments/use/action`.
- Bob's environment template sets `recipePacks` explicitly. Without it, `rad deploy` first creates the `default` resource group and recipe pack, and the denial names that write instead.
- The deployment engine cannot send a component token yet, so UCP identifies it by pod IP.
- A recipe runs under the user's approved deployment record without being pinned to an approved recipe digest. UCP lets the operation's assigned resource provider create a `recipe*` deployment in the same resource group, and logs `authzPrototypeExemption`.
- Template outputs that read recipe-produced properties fail preflight with `AuthorizationIndeterminate`, so `storefront.bicep` has no outputs.
- The recipe registry is plain HTTP inside the cluster.

## Troubleshooting

- `no ownership marker`: run `poc.sh up` with the same `RBAC_POC_CLUSTER` first.
- `initializeAuthorization` returns `409 Conflict`: the cluster is already initialized. Delete it with `poc.sh down` and run `poc.sh up` again.
- A recipe deployment fails: check that the node can pull the Redis image, and inspect `kubectl -n radius-system logs deployment/dynamic-rp`.
