## Overview

```mermaid
flowchart LR
    Workload -->|Request + token| Proxy{"Proxy:<br/>matching policy?"}
    Proxy -->|Auto or active grant| API["Kubernetes API<br/>as execution ServiceAccount"]
    Proxy -->|Manual| Approval{"Human<br/>approval?"}
    Approval -->|Approved| API
    Approval -->|Denied or expired| Denied[Request denied]
    Proxy -->|No match| Denied
```

- Workloads wanting to access the Kubernetes API server connect to the proxy instead.
- The proxy authenticates the caller and checks `Auto` policies before `Manual` policies. Within each mode, it checks policies in alphabetical order by name.
  - The first matching policy determines whether approval is required.
  - If no policy matches, the proxy denies the request.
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

For a manual policy without an active timed approval, the proxy creates a `JITAccessRequest` and holds the original HTTP request open for up to two minutes. The controller sends the request through the configured approval gateway and records the decision. PUT and PATCH requests can include a preview of the changes.

The approver can choose to:
- Approve once - authorise only the waiting request, not a retry, even if identical.
- Approve for X minutes - grant access to the entire matching policy for the specified duration.
- Deny - reject the request.

For example, approving an Edit policy for 15 minutes allows the workload to perform any operation the execution ServiceAccount's RBAC allows during that period, even if the initial request was only to edit some labels.

After approval, the proxy rechecks the caller's identity, the policy and the execution ServiceAccount's permissions before forwarding the request.

A timed approval applies only to the requesting ServiceAccount and the approved version of the policy. Recreating the caller's ServiceAccount or changing the policy spec invalidates the grant.

## CRDs
- JITAccessPolicy (cluster-scoped): subjects, executionServiceAccount (namespace, name), approval (mode, approvalGatewayRef.name, allowedMinutes). The execution ServiceAccount's RBAC determines which namespaces and cluster-scoped resources are accessible.
- JITAccessRequest (proxy namespace): request details, decision and expiry.
- JITApprovalGateway (proxy namespace): configures the approval provider and who can approve requests. Telegram is currently the only supported provider.

## Out of scope
- Streaming operations other than watch (exec, attach, port-forward, following logs).
- Custom authorisation engines beyond Kubernetes RBAC.
