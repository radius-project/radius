# Infrastructure for Radius tests

This directory includes the infrastructure templates to deploy test environments for Radius.

- [radius](./radius/): includes the legacy Radius environment that functional tests deploy.

The AKS cluster for the long-running tests is provisioned with OpenTofu in [radius-project/wellknown](https://github.com/radius-project/wellknown/tree/main/modules/20-functional-tests/submodules/lrtest).
