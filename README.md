## kube-jit

kube-jit is a JIT proxy and controller for providing restricted access to Kubernetes API server.

See [design.md](design.md).

Build the controller on the host, then package it for the [sample Deployment](config/deployment.yaml):

```sh
CGO_ENABLED=0 GOOS=linux go build -o bin/kube-jit ./cmd/kube-jit
docker build -t kube-jit:dev .
```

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
