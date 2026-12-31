---
name: finish-plugin
description: Finish a Radius plugin's repo that rad cloud init started. Find the official API specs of the services the person names when the repo lacks them. For each type, add the field rules the API specs leave out to fixes/, with a documentation link for each, copy example requests and replies from the cloud's documentation into tests/, and run rad cloud test until it passes. Use when asked to finish, complete, or add tests and fixes for a type in a Radius plugin's repo.
---

# Finish a plugin

A plugin adds a cloud to Radius. Its repo holds `cloud.yaml`, the cloud's API specs in `spec/`, field rules in `fixes/`, and examples in `tests/`. `rad cloud init` wrote `cloud.yaml` and `spec/` and found the types, or, run without specs, only set up the folder. The specs leave out some rules, and Radius installs only the types that have a test. This skill fills in `fixes/` and `tests/` for a type, from the cloud's documentation, and runs `rad cloud test`. A person reviews the result.

## Rules

- Every rule and every example comes from the cloud's documentation, and has a link to the page. If the docs don't say, leave the rule out and list it for the person. Don't guess.
- Never write an example from this folder's own files: not from `spec/`, not from `cloud.yaml`, not from `fixes/`. A test written from the plugin's own files checks the plugin against itself. You may read `spec/` to learn field names, never to make up a request or a reply.
- Never change an example only to make a test pass. When a test fails, find out from the docs whether the example or a rule is wrong. Change an example only when the docs show it was copied wrong, and say so.
- Don't edit `spec/`. In `cloud.yaml`, change only what the person asked for, and the sign-in and scope when the docs show `rad cloud init` got them wrong (step 3).
- Never ask for a change to Radius, and never wait for one. When files can't describe what a type needs, write Go code in this repo's `code/` (step 8). A contributor only ever changes this repo.
- Finish every type the person asked for. A type that needs something Radius has no setting for, or that the specs don't describe, gets Go code; that is never a reason to leave it out. Leave a type out only when the cloud itself can't do what Radius needs, and say exactly what is missing.
- Don't commit, push, or create repos unless the person asks. Leave the changes for them to review. When you run `rad cloud init` again, don't pass `--org`.
- If the person has an account with the cloud, ask before running anything against it: `rad cloud test --live` creates real resources, which can cost money.

## Steps

1. **Find the specs.** Do this when `cloud.yaml` has no `specs`, or the person names a service whose spec isn't in `spec/`. For each service the person names, find its API spec in Google's Discovery format or OpenAPI 3, published by the cloud itself: on its own site, such as a link on the API reference page, or in its official source repository. Never use a mirror, a collection someone else keeps, or a spec you wrote or generated. Take the current stable version, not a beta, unless the service has only a beta. Tell the person each link, why you chose it (the page that links it, and its version), and anything you rejected. Then run `rad cloud init <name> --dir . --spec <link> --spec <link>` in this folder; it keeps the specs and settings already there. A `--spec` may also be the page of the cloud's API reference that lists all its APIs: init then reads every spec it links to, which adds many types, so pass one only when the person wants them all. Add only the services the person named. If a service has no spec, say so, and add its types with a schema of their own and Go code (step 2).

2. **Pick the types.** Read `cloud.yaml`. When the person names services or types, they are the whole job: work only on those, and leave every other type in `cloud.yaml` as it is, with no fixes and no tests. `rad cloud publish` leaves out a type with no test, so they cost nothing. Work on each type with no file in `tests/` only when the person asks to finish the whole plugin. A type's files are named after it in lower case with hyphens, such as `gcp-widgets-widget.yaml` for `GCP.Widgets/Widget`.

   A type the person names may not be in `cloud.yaml`: its API may have no spec `rad cloud init` reads, or may not be REST at all, such as one that speaks the S3 or SQS protocol. Add it to `types` with a schema of its own instead of a spec, `{type: <Type>, schema: code/<type>.yaml}`, where the file gives the type's fields as JSON Schema with links to the docs, and serve it with Go code (step 8).

3. **Check sign-in and scope.** Find the cloud's authentication page. Check `credentials` in `cloud.yaml` against it: the kind of credential, and for an API key the header it goes in. Check `scope` against the URLs of the API reference, such as `regions` in `/v1/regions/{region}/...`. If `rad cloud init` got one wrong, fix it, and put the link in a comment above it.

   Write each credential kind's `description` for the person who fills in a sign-in form: one short sentence in plain words that says where to get the values, such as "Create an API key in the cloud's console, under IAM." Leave out headers, signing, and which calls use which field; those go in a comment above the kind, with the links.

   A scope segment can also be one the API takes outside its URLs, such as a project that a request names in a header, a body field, or the credential, when the docs say resources belong to it. Add it to `scope` in `cloud.yaml` in order, and to the `scope:` of every test. A REST type can send it in its create body with an `api.body` template, such as `body: {project_id: "{project}"}`, and Go code reads it with `scope.Value("projects")`. The person's environment then sets it, such as `rad env update <env> --cloud-scope <cloud>=projects/<id>/regions/<region>`, and recipes read it from `context.clouds.<cloud>`. Radius refuses a new scope while the cloud's resources exist, so settle the scope before the plugin is installed.

   When the cloud groups resources in projects, accounts, or anything like them, and the docs say a resource belongs to one, the environment decides which: make it a scope segment and send it with every call that creates or finds the resource. Never rely on a default that comes with the credential, such as an API key's preferred project. The person can't see or choose that default from Radius, and resources would land wherever the key points.

4. **Find the docs.** For each type, find the cloud's REST reference for the resource (its fields), the reference of each method Radius calls (create, read, update, delete, and the operation resource if calls are long-running), and the guide pages about creating and changing the resource. `rad cloud init`'s output lists each type's methods, and the spec in `spec/` has their paths. Prefer the cloud's own pages to blogs and forums.

5. **Write the rules, `fixes/<type>.yaml`.** `fixes/README.md` shows the format. Add a rule when a page says:
   - a field is set by the cloud, output only, or read-only: `readOnlyProperties`
   - a field can't change after create, or changing it needs a new resource: `createOnlyProperties`
   - a field is sent but never returned, such as a password: `writeOnlyProperties`
   - the cloud returns a value in another form than it was sent, such as upper case: `propertyTransform`
   - the cloud doesn't keep a list's order: `unordered`
   - names are unique beyond the scope, such as across a project's locations or globally: `metadata.identityScope`, set to one of `cloud.yaml`'s scope segments in the singular, the broadest that holds, such as `project`
   - a resource can take a while to read back after create: `api.waitAfterCreate`
   - the cloud raises a number by itself, so a smaller template value isn't a change: `autoIncreasedProperties`
   - a field can change only in a call of its own: `api.update.alone`
   - an error means another operation on the resource is in progress, and the call can be sent again: `api.busy`
   - the API takes an idempotency key or request ID on writes, so a write sent twice applies once: `api.requestIdParam`, set to the query parameter's name. Radius sends a write again when it can't tell whether the cloud got it, such as when the plugin restarts in between
   - the spec has a rule wrong: `removeReadOnlyProperties`, `removeCreateOnlyProperties`, or `removeRequired`
   - a field looks like a secret, by name or description, but the docs say it only names one, such as a reference to a stored secret: `notSecretProperties`
   - creating the resource, or turning it on, can't be undone, though the API has a delete, such as a commitment that lasts until it ends: `permanent`, set to the reason. `rad cloud test --live` then refuses the type unless the person passes `--allow-permanent`
   - how an update without a field mask treats an object or a map it gets: `api.update.mask`. `fields`, the default, sends each changed top-level field whole, for an API that replaces each field it gets. `none` sends a JSON merge patch, for an API whose docs say it merges objects, such as one that takes `application/merge-patch+json`. If the docs don't say, leave the default: a merge patch to an API that replaces fields would drop the other keys of a map.

   Never add a parameter that skips one of the cloud's safety checks or a grace period, such as `force`, `ignoreWarnings`, or `skipGracePeriod`. The person hasn't asked for it, so the cloud must refuse, and Radius shows its answer. To give the person a way to ask, add a boolean to `properties`, list it in `radiusOnlyProperties`, and put it in the call's query, such as `ignoreWarnings: "{ignoreWarnings}"`. Radius never sends such a property to the cloud as a property.

   Check nested fields too. When the resource page links another page for a field, such as the resource of each entry of a list, read that page and add its rules under the field's path, such as `/properties/parts/*/serial`.

   Write each as `{path: /properties/<field>, source: "<link> (<the words that say so>)"}`. Quote the docs' words. Paths of nested fields go through the field names, such as `/properties/config/size`.

6. **Write the test, `tests/<type>.yaml`.** `tests/README.md` shows the format. Copy requests and replies from the docs' examples: request bodies from the method pages and guides, replies from their example responses. When a page shows only part of a reply, fill in the rest only from fields and values other doc pages give, and link them in `sources`. Cover, as the docs allow:
   - create: the read that finds nothing, the create call, the polls of its operation, and the read after
   - the same deploy again, which only reads
   - one or two common changes, and a change the docs say can't be made, with `fails:`
   - for each map or object the template can change, such as environment variables or labels, a change to one key that keeps another, so the test shows what the update sends
   - an operation that fails, if the docs show how one reports it
   - delete

   Radius calls in a fixed pattern. Create: read (404), create, poll the operation until done if it returns one, then read. When the cloud picks a resource's identifier, such as a UUID in the create's reply, `rad cloud init`'s output says "the cloud picks the identifier", and create has no read first: create, then read until it is ready. The deploy's `want:` checks the identifier the cloud returned. Radius finds a create whose reply was lost by listing and matching the field init's output names; a test of that is worth adding only if the docs show the list call's reply. Unchanged deploy: one read. Change: read, update, poll, read. Delete: delete, poll, and for a call that isn't long-running, read until 404. Use `${var}` for names, and `vars:` for their values.

7. **Run `rad cloud test --dir .`** and read each failure:
   - An unexpected call means Radius called something the test doesn't list. Check the docs: if the call is right, the test missed it; if not, a rule is missing or wrong.
   - A request body that doesn't match means the example or a rule is wrong. A field Radius sends that the docs say is set by the cloud needs a read-only rule. A field the update sends that can't change needs a create-only rule.
   - An unchanged deploy that updates means the reply differs from what was deployed: the cloud fills in a default, changes case, or reorders a list. Find the rule the docs give.

   Fix it with a rule from the docs, or by correcting a copied example, and run the test again until it passes.

   Then read the "Check these" list at the end of the output, and resolve each item from the docs: a field that looks like a secret gets `writeOnlyProperties` or `notSecretProperties`, and a map or object no test changes gets the step from step 6. An item the docs don't settle goes in your report. If an error says Radius doesn't support something, don't work around it in the test: go to step 8.

8. **Write Go code, only when files can't say it.** Some types need calls no rule describes, such as an action after create before the resource is ready, a call that must come before an update, or a reply Radius can't read. Then the type gets Go code in `code/`, which wraps the REST handler Radius builds from the files and adds only what is missing. It needs the Go toolchain.

   - Write `code/<type>.go` in `package code`. In an `init` function, call `server.Register("<Type>", func(schema *rest.Schema, client *rest.Client) cloudresource.Handler { ... })`, and return a struct that embeds `*rest.Handler` from `rest.NewHandler(schema, client)` and overrides only the methods it must.
   - Run `rad cloud test` once. It writes `go.mod`, pinned to the Radius version of this `rad`, and builds `code/` into the plugin. Then read the API with `go doc github.com/radius-project/radius/pkg/plugin/rest`, `go doc github.com/radius-project/radius/pkg/plugin/server`, and `go doc github.com/radius-project/radius/pkg/ucp/cloudresource`. `cloudresource.Handler` is the contract: `Read`, `Create`, `Update`, `Delete`, and `Progress`, which Radius calls until an operation is done. `rest.Handler.Send` sends several calls as one update, one after another.
   - Keep the code small, give each call a documentation link in a comment, and cover it in the type's test like any other call.
   - **A create of several calls.** When a create takes more than one call, such as one that makes the resource and one that sets its tags, the resource exists once the first succeeds. If a later call fails, return a `*cloudresource.Failure` with `Outcome: cloudresource.OutcomePartial`, so Radius keeps track of the resource and the next deploy or delete finds it. `OutcomeRejected` tells Radius the cloud made nothing, so Radius forgets the resource, and it is left behind in the cloud. Use `OutcomeRejected` only for a refusal of the first call. Add a test step where the later call fails.

   Code is the last resort: first check the docs for a rule in step 5 that fits.

   **A type whose API isn't REST with a token header.** Some APIs, such as ones that speak the S3 or SQS protocol, sign each request with the credential instead of taking a token. The type then has no `api` block, and its Go code implements `cloudresource.Handler` itself:

   - **The credential.** Radius sends the plugin only the credential fields its kind lists in `send`. In `cloud.yaml`, list every field the person registers in the kind's `fields`, such as `fields: [access_key, secret_key]`, and the ones the code signs with in `send`, such as `send: [access_key, secret_key]`, with a link to the page that says the API needs them. If the header of the other types takes one of them, set the kind's `apiKey.field` to it. Every field is treated as secret; list one the docs say isn't, such as an access key ID, in `notSecret`. The person then registers each field with `rad credential register cloud <name> --kind <kind> --file access_key=<file> --file secret_key=<file>`.
   - **Signing.** The code reads the fields with `rest.CredentialField(ctx, "access_key")` and signs with them, with the cloud's own signing scheme or a maintained library for it. Don't create other credentials, such as temporary keys, on each call to sign with: when the stored key can sign, use it. Extra credentials cost calls, need cleanup, and are left behind when a call fails. Keep the fields out of logs, errors, and the bodies of calls given to `Send`, which Radius saves.
   - **Sending.** Build each request with `net/http`, sign it, and send it with the client's `DoHTTP`, which returns the reply as it is. In `rad cloud test` it goes to the fake instead of the cloud, so the same code runs against both. `go doc github.com/radius-project/radius/pkg/plugin/rest Client.DoHTTP` says more.
   - **Errors.** Return `cloudresource.ErrNotFound` when the resource doesn't exist, a `*cloudresource.Failure` with `ClientError` for a refusal the template caused, such as a name that belongs to someone else, and a `*cloudresource.CredentialError` for a refused credential. A call whose outcome is unknown returns the error as it is, and Radius tries again.
   - **Tests.** A test's request and reply can be text with headers, such as XML: see `tests/README.md`.

9. **Report** to the person, per type: each rule added with its link; the rules left out because the docs don't say, with what you'd need to know; every example that isn't a direct copy and where its values came from; any Go code and why files couldn't do it; and the `rad cloud test` result.

   If the person has an account with the cloud, offer to replace the doc examples with real replies: `rad cloud test --live --save --scope <segment>=<value> tests/<type>.yaml`, with `RADIUS_CLOUD_TOKEN_COMMAND` set to a command that prints a token or API key, such as `gcloud auth print-access-token`. For a type whose Go code signs requests with the credential's fields, pass the person's credential instead, with `--credential-kind <kind> --credential-file <field>=<path>` for each field. Real replies are better than examples pieced together from docs. It creates and deletes real resources, so run it only when the person agrees.

   Then tell the person the next steps, once they have reviewed the result: `rad cloud publish <registry>/plugin-<name>:<tag>` builds and pushes the plugin's image, and `rad cloud install <image it printed>` installs it in Radius. `rad cloud publish --canvas-file <file>` also writes the cloud's description for the Radius Canvas, which goes to the Canvas's repo in a pull request. Don't change the person's app repo.
