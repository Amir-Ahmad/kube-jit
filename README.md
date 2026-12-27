## kube-jit

kube-jit gives workloads just-in-time access to the Kubernetes API.

You can auto approve certain actions (such as reading non-sensitive resources), and require human approval otherwise.

![Telegram approval request to scale the nginx-demo deployment to five replicas](docs/images/telegram-approval.png)

## How it works

```mermaid
flowchart LR
    Workload -->|Request + token| Proxy{"Proxy:<br/>matching policy?"}
    Proxy -->|Auto or active grant| API["Kubernetes API<br/>as execution ServiceAccount"]
    Proxy -->|Manual| Approval{"Human<br/>approval?"}
    Approval -->|Approved| API
    Approval -->|Denied or expired| Denied[Request denied]
    Proxy -->|No match| Denied
```

See the [design guide](docs/design.md) for details on authentication, policies and approvals.

## Install

See the [installation guide](docs/install.md).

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
