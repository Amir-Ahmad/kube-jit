# Install kube-jit

```sh
kubectl apply -f https://github.com/Amir-Ahmad/kube-jit/releases/latest/download/install.yaml
```

## TLS

kube-jit requires TLS for its API server proxy, which is available at https://kube-jit.kube-jit.svc.

Choose one certificate setup:

- **cert-manager with DNS-01:** Set your ClusterIssuer and domain in [certificate.yaml](examples/certificate.yaml), then apply it. Set `tls-server-name` in [workload.yaml](examples/workload.yaml) to the same domain. The client connects to the internal Service but verifies the public name. No Ingress is needed.
- **Private CA:** Issue a certificate with `DNS:kube-jit.kube-jit.svc` in its subject alternative names. Create the Secret with the command below. In [workload.yaml](examples/workload.yaml), replace `tls-server-name` with `certificate-authority: /etc/kube-jit/ca.crt` and add your CA bundle as `data.ca.crt` in the ConfigMap.

```sh
# Private CA only
kubectl -n kube-jit create secret tls kube-jit-tls --cert=tls.crt --key=tls.key
```

The proxy reloads certificates when the Secret changes.

## Give a workload read access

[access.yaml](examples/access.yaml) lets `demo/requester` list pods through the proxy. Bind permissions to the **execution ServiceAccount**, not the requester. Grant the proxy `get` and `impersonate` only on named execution accounts.

[workload.yaml](examples/workload.yaml) runs `kubectl get pods` using a kubeconfig and a projected token with audience `k8s-jit-proxy`. Copy the volume, mount, `serviceAccountName` and `KUBECONFIG` into your own Pod template.

From the repository root, after adjusting TLS:

```sh
kubectl -n kube-jit rollout status deployment/kube-jit
kubectl apply -f docs/examples/access.yaml
kubectl apply -f docs/examples/workload.yaml
kubectl -n demo logs jit-test  # should list jit-test
```

## Telegram approvals

Set `chatID` and `approverIDs` in [telegram.yaml](examples/telegram.yaml) to your numeric Telegram user ID. Save the token in `./bot-token` without a trailing newline.

```sh
kubectl -n kube-jit create secret generic telegram --from-file=token=./bot-token
kubectl apply -f docs/examples/telegram.yaml
```

To request approval, replace `args` in `workload.yaml` and recreate the test Pod:

```yaml
args: [patch, configmap, example, --type=merge, -p, '{"data":{"test":"approved"}}']
```

`Auto` policies take precedence over `Manual`. Timed approval grants the entire matching policy. Omit `allowedMinutes` for one-time approvals only.

## Controller settings

[Deployment](../config/deployment.yaml) environment variables:

| Variable | Default | Purpose |
| --- | --- | --- |
| `PROXY_NAMESPACE` | Pod namespace in the release | Required for gateways, requests and leader election. |
| `REQUEST_RETENTION` | `24h` | Keep completed requests for this duration. `0` disables cleanup. |
| `ENABLE_PREVIEWS` | `true` | Include CREATE, UPDATE, PATCH, DELETE and EXEC previews in manual requests. Keep cleanup enabled to limit etcd usage. |
