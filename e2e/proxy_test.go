package e2e

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authn "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

func TestAPIProxy(t *testing.T) {
	c := kindClient(t)
	require.NoError(t, rbac.AddToScheme(c.Scheme()))
	k, err := kubernetes.NewForConfig(kindConfig(t))
	require.NoError(t, err)
	const ns = "kube-jit"
	account := func(prefix string) jit.ServiceAccount {
		sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, GenerateName: prefix}}
		createForTest(t, c, sa)
		return jit.ServiceAccount{Namespace: ns, Name: sa.Name}
	}
	caller, execution := account("caller-"), account("execution-")
	role := &rbac.Role{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, GenerateName: "impersonate-"},
		Rules:      []rbac.PolicyRule{{APIGroups: []string{""}, Resources: []string{"serviceaccounts"}, ResourceNames: []string{execution.Name}, Verbs: []string{"get", "impersonate"}}},
	}
	createForTest(t, c, role)
	createForTest(t, c, &rbac.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: role.Name},
		RoleRef:    rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "Role", Name: role.Name},
		Subjects:   []rbac.Subject{{Kind: "ServiceAccount", Namespace: ns, Name: "kube-jit"}},
	})
	token := func(audience string) string {
		tr, err := k.CoreV1().ServiceAccounts(ns).CreateToken(t.Context(), caller.Name, &authn.TokenRequest{Spec: authn.TokenRequestSpec{Audiences: []string{audience}}}, metav1.CreateOptions{})
		require.NoError(t, err)
		return tr.Status.Token
	}
	var secret corev1.Secret
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "kube-jit-tls"}, &secret))
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(secret.Data[corev1.TLSCertKey]))
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "kube-jit.kube-jit.svc"}}
	t.Cleanup(transport.CloseIdleConnections)
	hc := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig=../.kind/kubeconfig", "--context=kind-kube-jit", "-n", ns, "port-forward", "--address=127.0.0.1", "service/kube-jit", ":443")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	addr, _, ok := strings.Cut(strings.TrimPrefix(line, "Forwarding from "), " -> ")
	require.True(t, ok, line)
	call := func(bearer, path string, want int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "POST", "https://"+addr+path, strings.NewReader(`{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview"}`))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Impersonate-User", "untrusted")
		res, err := hc.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, want, res.StatusCode, string(body))
		return body
	}
	const self = "/apis/authentication.k8s.io/v1/selfsubjectreviews"
	call(token("other"), self, 401)
	bearer := token("k8s-jit-proxy")
	call(bearer, self, 403)
	bindPolicy(t, c, &jit.JITAccessRequest{Spec: jit.RequestSpec{Caller: caller, ExecutionServiceAccount: execution, Approval: jit.Approval{Mode: "Auto"}}})
	var result authn.SelfSubjectReview
	require.Equal(t, "no matching policy\n", string(call(bearer, "/api/v1/namespaces/kube-jit/secrets", 403)))
	require.NoError(t, json.Unmarshal(call(bearer, self, 201), &result))
	require.Equal(t, "system:serviceaccount:"+ns+":"+execution.Name, result.Status.UserInfo.Username)
}
