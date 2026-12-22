# Generating a custom build

If you are working on changes to the Radius services, you can test the functionality end to end
by creating a Radius installation with your code changes. For this, you need to:

- Choose a Kubernetes cluster to use for development.
- Build the Radius containers and push them to a container registry.
- Install Radius from these images.

## Instructions

Prerequisite: [Supported Kubernetes cluster](https://docs.radapp.io/guides/operations/kubernetes/overview)

Note that installing a custom build could corrupt existing data or installation. For these reasons, it might be useful to install the custom build on a clean test cluster.

1. Set environment variables for your docker registry and docker tag version.

   ```console
   export DOCKER_REGISTRY=ghcr.io/your-registry
   export DOCKER_IMAGE_TAG=latest
   ```

2. Log into your container registry and make sure you have permission to push images.

3. [Build Radius containers](../../contributing-code/contributing-code-building/README.md#build-the-container-images) and push them to your registry.

   ```console
   make docker-build docker-push
   ```

4. Use the image from your container registry to install the Radius control plane.

   ```console
   rad install kubernetes --chart deploy/Chart/ --set global.imageRegistry=ghcr.io/your-registry --set global.imageTag=latest
   ```

   To keep a test cluster separate from your default configuration, set `KUBECONFIG` to its kubeconfig file and pass `--context` to select its context. The older `--kubecontext` flag still works but is deprecated. Radius uses the same kubeconfig loading rules as kubectl and Helm, including for cert-manager installation and cleanup checks; it merges the files listed in `KUBECONFIG` without changing `~/.kube/config`.

   Installing from a custom build pulls every control-plane image for the first time, which can take a while on a slow connection. If the install times out, rerun the command above with `--reinstall --timeout 30m` added — a timed-out install leaves a release behind, so a plain retry is skipped. See [Troubleshooting Installation](./troubleshooting-installation.md#the-installation-times-out).

   For private registries that require authentication, first create a Kubernetes secret:

   ```console
   kubectl create secret docker-registry regcred \
     --docker-server=ghcr.io/your-registry \
     --docker-username=<username> \
     --docker-password=<password> \
     -n radius-system

   rad install kubernetes --chart deploy/Chart/ \
     --set global.imageRegistry=ghcr.io/your-registry \
     --set global.imageTag=latest \
     --set 'global.imagePullSecrets[0].name=regcred'
   ```

5. Use `rad init` command to set up the Radius workspace, environment, credentials, and provider as needed.
   The setup is ready for use!

`rad install kubernetes --skip-rbac` disables internal component authorization and its dry run, including stored values during reinstallation, without installing cert-manager. To exercise the internal authorization preflight instead, use `--set global.rbac.enabled=false --set global.rbac.dryRun=true`. User-RBAC testing uses the separate [dedicated-cluster walkthrough](../contributing-code-tests/user-rbac-poc.md).

If you run into issues using working with a custom build, please refer to [Troubleshooting Installation](./troubleshooting-installation.md)
