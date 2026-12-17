# Security design notes

This directory holds the Radius component threat models. Each model follows the [threat model template](../templates/threat-model-template.md).

## Current models

The current set describes Radius [v0.62.0](https://github.com/radius-project/radius/releases/tag/v0.62.0).

| Model                                                                        | Scope                                                                     |
|------------------------------------------------------------------------------|---------------------------------------------------------------------------|
| [Applications RP](2026-11-applications-rp-component-threat-model-v0.62.0.md) | Core and portable resource providers, workload targets                    |
| [Controller](2026-11-controller-component-threat-model-v0.62.0.md)           | DeploymentTemplate, DeploymentResource and Flux reconcilers               |
| [Dashboard](2026-11-dashboard-component-threat-model-v0.62.0.md)             | Backstage-based Dashboard, guest access, Kubernetes authority             |
| [UCP](2026-11-ucp-component-threat-model-v0.62.0.md)                         | API routing, storage, shared controls, common-control matrix, UCP threats |
| [Dynamic RP](2026-11-dynamic-rp-component-threat-model-v0.62.0.md)           | Resource-type schemas, sensitive fields, keys, secret outputs             |
| [Recipe execution](2026-11-recipe-execution-threat-model-v0.62.0.md)         | Bicep and Terraform recipes, state, credentials, BuildKit                 |
| [CLI](2026-11-cli-component-threat-model-v0.62.0.md)                         | Workstation tools, install and upgrade, graphs, state archives            |

Each shared threat has one owning component model, and the other models link to it instead of repeating it. The UCP model owns the common-control matrix and the UCP threats (for example direct-caller access, plain HTTP and audit trail). Other components own their shared threats too: for example, Dynamic RP owns key lifetime and recipe execution owns live Terraform state. Follow the link in each model's Shared threats table to find the owner.

## Historical models

The `2024-08-*` and `2024-11-*` models describe older releases. Keep them unchanged. They are a record, not current guidance.

## Versioning rule

- Name a model `YYYY-MM-<component>-component-threat-model-v<release>.md`. The date is when the model was written. The version is the Radius release that the source links point to.
- Link to source at the release commit, not to `main`.
- To update a model, copy it to a new versioned file and edit the copy. Do not overwrite an earlier version.
- Keep threat IDs stable between versions. Do not reuse a retired ID.

## When to re-model

Update the models when one of these happens:

- A release changes a component's listeners, authentication, default configuration, storage or deployment topology.
- A release adds or removes a component, or changes who can run recipes or builds.
- A fix listed in a model's Action Items ships. Update the status of the related threat.
- A security review finds a gap in a model.

Otherwise, review each model at least once a year against the latest stable release.

## Tracking

Each model's Action Items table links to a tracking issue. Record confirmed vulnerabilities in the private security process, not in these files.
