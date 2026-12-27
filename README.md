## kube-jit

kube-jit is a JIT proxy and controller for providing restricted access to Kubernetes API server.

See [design.md](design.md).

## Install

Apply the latest stable release, including the `kube-jit` namespace, CRDs, RBAC and controller Deployment:

```sh
kubectl apply -f https://github.com/Amir-Ahmad/kube-jit/releases/latest/download/install.yaml
```

## Local build

Build the controller on the host, then package it for the [sample Deployment](config/deployment.yaml):

```sh
ARCHES=$(go env GOARCH) mise run build
docker build -t kube-jit:dev .
IMAGE=kube-jit:dev mise run bundle  # writes bin/install.yaml
```

## Controller configuration

- `PROXY_NAMESPACE` (required): trusted proxy namespace for the controller and leader election. The sample Deployment sets it to the pod's namespace.
- `REQUEST_RETENTION` (optional): how long to keep completed requests after the decision or grant ends. Use a non-negative Go duration such as `1h`. Defaults to `24h`. Set `0` to disable cleanup.
- `ENABLE_EDIT_PREVIEWS` (optional, default `true`): set to `false` to disable diffs in new manual PUT and PATCH approval requests. Previews can bloat etcd over time; ensure that REQUEST_RETENTION is enabled.

## Testing

```sh
mise install

# unit tests
mise run test

# Bootstrap kind, deploy the controller and run Go e2e tests
mise run e2e

# Rerun against the existing deployment without rebuilding
RUN_E2E=1 go test -count=1 -v ./e2e/...

# Delete the cluster
mise run kind:down
```
