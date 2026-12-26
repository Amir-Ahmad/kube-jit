export KIND_EXPERIMENTAL_PROVIDER=docker
export KUBECONFIG="$PWD/.kind/kubeconfig"
cluster=kube-jit

k() {
  kubectl --context "kind-$cluster" "$@"
}
