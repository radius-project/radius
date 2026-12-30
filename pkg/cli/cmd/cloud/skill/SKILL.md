---
name: finish-plugin
description: Finish a Radius plugin's repo that rad cloud init started. For each type, add the field rules the API specs leave out to fixes/, with a documentation link for each, copy example requests and replies from the cloud's documentation into tests/, and run rad cloud test until it passes. Use when asked to finish, complete, or add tests and fixes for a type in a Radius plugin's repo.
---

# Finish a plugin

A plugin adds a cloud to Radius. Its repo holds `cloud.yaml`, the cloud's API specs in `spec/`, field rules in `fixes/`, and examples in `tests/`. `rad cloud init` wrote `cloud.yaml` and `spec/` and found the types. The specs leave out some rules, and Radius installs only the types that have a test. This skill fills in `fixes/` and `tests/` for a type, from the cloud's documentation, and runs `rad cloud test`. A person reviews the result.

## Rules

- Every rule and every example comes from the cloud's documentation, and has a link to the page. If the docs don't say, leave the rule out and list it for the person. Don't guess.
- Never write an example from this folder's own files: not from `spec/`, not from `cloud.yaml`, not from `fixes/`. A test written from the plugin's own files checks the plugin against itself. You may read `spec/` to learn field names, never to make up a request or a reply.
- Never change an example only to make a test pass. When a test fails, find out from the docs whether the example or a rule is wrong. Change an example only when the docs show it was copied wrong, and say so.
- Don't edit `spec/`, and in `cloud.yaml` change nothing but what the person asked for.

## Steps

1. **Pick the types.** Read `cloud.yaml`. Work on the types the person named, or else on each type with no file in `tests/`. A type's files are named after it in lower case with hyphens, such as `gcp-widgets-widget.yaml` for `GCP.Widgets/Widget`.

2. **Find the docs.** For each type, find the cloud's REST reference for the resource (its fields), the reference of each method Radius calls (create, read, update, delete, and the operation resource if calls are long-running), and the guide pages about creating and changing the resource. `cloud.yaml` and `rad cloud init`'s output list the calls. Prefer the cloud's own pages to blogs and forums.

3. **Write the rules, `fixes/<type>.yaml`.** `fixes/README.md` shows the format. Add a rule when a page says:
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
   - the spec has a rule wrong: `removeReadOnlyProperties`, `removeCreateOnlyProperties`, or `removeRequired`

   Check nested fields too. When the resource page links another page for a field, such as the resource of each entry of a list, read that page and add its rules under the field's path, such as `/properties/parts/*/serial`.

   Write each as `{path: /properties/<field>, source: "<link> (<the words that say so>)"}`. Quote the docs' words. Paths of nested fields go through the field names, such as `/properties/config/size`.

4. **Write the test, `tests/<type>.yaml`.** `tests/README.md` shows the format. Copy requests and replies from the docs' examples: request bodies from the method pages and guides, replies from their example responses. When a page shows only part of a reply, fill in the rest only from fields and values other doc pages give, and link them in `sources`. Cover, as the docs allow:
   - create: the read that finds nothing, the create call, the polls of its operation, and the read after
   - the same deploy again, which only reads
   - one or two common changes, and a change the docs say can't be made, with `fails:`
   - an operation that fails, if the docs show how one reports it
   - delete

   Radius calls in a fixed pattern. Create: read (404), create, poll the operation until done if it returns one, then read. Unchanged deploy: one read. Change: read, update, poll, read. Delete: delete, poll, and for a call that isn't long-running, read until 404. Use `${var}` for names, and `vars:` for their values.

5. **Run `rad cloud test --dir .`** and read each failure:
   - An unexpected call means Radius called something the test doesn't list. Check the docs: if the call is right, the test missed it; if not, a rule is missing or wrong.
   - A request body that doesn't match means the example or a rule is wrong. A field Radius sends that the docs say is set by the cloud needs a read-only rule. A field the update sends that can't change needs a create-only rule.
   - An unchanged deploy that updates means the reply differs from what was deployed: the cloud fills in a default, changes case, or reorders a list. Find the rule the docs give.

   Fix it with a rule from the docs, or by correcting a copied example, and run the test again until it passes.

6. **Report** to the person, per type: each rule added with its link; the rules left out because the docs don't say, with what you'd need to know; every example that isn't a direct copy and where its values came from; and the `rad cloud test` result.
