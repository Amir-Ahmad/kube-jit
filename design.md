## Overview
- Workloads wanting to access the Kubernetes API server connect to the proxy instead.
- The proxy authenticates the caller and evaluates their associated policies.
  - If auto-approved, the proxy forwards the request and returns the result.
  - If approval is required, the proxy contacts the configured approval gateway (initially Telegram).
  - If no matching policy exists, the request is denied.
- The workload's ServiceAccount should have no direct permissions to perform protected operations. This is left to the user to configure.
- Existing Kubernetes tooling, including kubectl, should work without modification beyond client configuration.

## Authentication and authorisation
- Use projected ServiceAccount tokens with a dedicated k8s-jit-proxy audience.
- Use TokenReview to authenticate callers.
- Each policy references an existing execution ServiceAccount. Administrators manage the account and its Kubernetes RBAC bindings.
- Use SubjectAccessReview against the execution ServiceAccount to determine whether a policy permits the requested operation.
- Forward authorised requests using Kubernetes impersonation of the execution ServiceAccount.
- Restrict the proxy's impersonation permissions to configured execution ServiceAccounts.

## Approvals

The approver can choose to:
- Approve once - authorise the specific request, including its request body.
- Approve for X minutes - grant access to the entire matching policy for the specified duration.
- Deny - reject the request.

For example, approving an Edit policy for 15 minutes allows the workload to perform any operation the execution ServiceAccount's RBAC allows during that period, even if the initial request was only to edit some labels.

The approval notification should clearly communicate the requested operation and the scope of a timed approval.

## CRDs
- JITAccessPolicy (cluster-scoped): subjects, executionServiceAccount (namespace, name), approval (mode, approvalGatewayRef.name, allowedMinutes). The execution ServiceAccount's RBAC determines which namespaces and cluster-scoped resources are accessible.
- JITAccessRequest: spec for the request, and status for the decision and validity.
- JITApprovalGateway: Config for the provider, telegram initially.

## Out of scope
- Streaming operations other than watch (exec, attach, port-forward, following logs).
- Custom authorisation engines beyond Kubernetes RBAC.

## Stack:
- mise for dependencies and as a task runner
- golang
- client-go, controller-gen, and controller-runtime libraries
- Run both the proxy and controller as a single deployment
- tests: unit tests. e2e tests in kind.
