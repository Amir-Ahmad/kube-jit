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
	authz "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

const proxyNS = "kube-jit"
const proxyAudience = "k8s-jit-proxy"

type proxyFixture struct {
	client.Client
	k                     kubernetes.Interface
	caller, execution     *corev1.ServiceAccount
	impersonation, access *rbac.Role
	url, bearer, ns, maps string
	http                  *http.Client
}

func newProxy(t *testing.T) *proxyFixture {
	t.Helper()
	c := kindClient(t)
	require.NoError(t, rbac.AddToScheme(c.Scheme()))
	k, err := kubernetes.NewForConfig(kindConfig(t))
	require.NoError(t, err)
	// Never give a test execution account write access to the proxy namespace.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "jit-proxy-"}}
	createForTest(t, c, ns)
	f := &proxyFixture{Client: c, k: k, ns: ns.Name, maps: "/api/v1/namespaces/" + ns.Name + "/configmaps"}
	f.caller = f.account(t, "caller")
	f.execution = f.account(t, "editor")
	f.impersonation = f.role(t, "proxy", proxyNS, "kube-jit", rbac.PolicyRule{APIGroups: []string{""}, Resources: []string{"serviceaccounts"}, ResourceNames: []string{f.execution.Name}, Verbs: []string{"get", "impersonate"}})
	f.access = f.role(t, "editor", ns.Name, f.execution.Name, rbac.PolicyRule{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"create", "get", "list", "watch", "patch", "update", "delete"}})
	f.bearer = f.token(t, proxyAudience)
	f.connect(t)
	return f
}

func (f *proxyFixture) account(t *testing.T, name string) *corev1.ServiceAccount {
	t.Helper()
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: name}}
	createForTest(t, f.Client, sa)
	return sa
}

func (f *proxyFixture) role(t *testing.T, name, ns, user string, rule rbac.PolicyRule) *rbac.Role {
	t.Helper()
	meta := metav1.ObjectMeta{Namespace: f.caller.Namespace, Name: name}
	role := &rbac.Role{ObjectMeta: meta, Rules: []rbac.PolicyRule{rule}}
	createForTest(t, f.Client, role)
	createForTest(t, f.Client, &rbac.RoleBinding{ObjectMeta: meta, RoleRef: rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "Role", Name: name}, Subjects: []rbac.Subject{{Kind: "ServiceAccount", Namespace: ns, Name: user}}})
	return role
}

func (f *proxyFixture) token(t *testing.T, audience string) string {
	t.Helper()
	tr, err := f.k.CoreV1().ServiceAccounts(f.caller.Namespace).CreateToken(t.Context(), f.caller.Name, &authn.TokenRequest{Spec: authn.TokenRequestSpec{Audiences: []string{audience}}}, metav1.CreateOptions{})
	require.NoError(t, err)
	return tr.Status.Token
}

func (f *proxyFixture) connect(t *testing.T) {
	t.Helper()
	var secret corev1.Secret
	require.NoError(t, f.Get(t.Context(), client.ObjectKey{Namespace: proxyNS, Name: "kube-jit-tls"}, &secret))
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(secret.Data[corev1.TLSCertKey]))
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "kube-jit.kube-jit.svc"}}
	f.http = &http.Client{Transport: transport, Timeout: 150 * time.Second}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig=../.kind/kubeconfig", "--context=kind-kube-jit", "-n", proxyNS, "port-forward", "--address=127.0.0.1", "service/kube-jit", ":443")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { transport.CloseIdleConnections(); cancel(); _ = cmd.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	addr, _, ok := strings.Cut(strings.TrimPrefix(line, "Forwarding from "), " -> ")
	require.True(t, ok, line)
	f.url = "https://" + addr
}

func (f *proxyFixture) policy(t *testing.T, execution *corev1.ServiceAccount, approval jit.Approval) *jit.JITAccessPolicy {
	t.Helper()
	return bindPolicy(t, f.Client, &jit.JITAccessRequest{Spec: jit.RequestSpec{
		Caller:                  jit.ServiceAccount{Namespace: f.caller.Namespace, Name: f.caller.Name},
		ExecutionServiceAccount: jit.ServiceAccount{Namespace: execution.Namespace, Name: execution.Name}, Approval: approval,
	}})
}

// Wait for the API server's RBAC cache, not an arbitrary sleep before a click.
func (f *proxyFixture) revoke(t *testing.T, role *rbac.Role, user, verb, name string) {
	t.Helper()
	role.Rules[0].Verbs = []string{"get"}
	require.NoError(t, f.Update(t.Context(), role))
	sar := &authz.SubjectAccessReview{Spec: authz.SubjectAccessReviewSpec{User: user, ResourceAttributes: &authz.ResourceAttributes{Namespace: role.Namespace, Verb: verb, Resource: role.Rules[0].Resources[0], Name: name}}}
	require.Eventually(t, func() bool {
		result, err := f.k.AuthorizationV1().SubjectAccessReviews().Create(t.Context(), sar, metav1.CreateOptions{})
		return err == nil && !result.Status.Allowed && result.Status.EvaluationError == ""
	}, 10*time.Second, 100*time.Millisecond)
}

type proxyResponse struct {
	code    int
	body    []byte
	err     error
	elapsed time.Duration
}

func (f *proxyFixture) send(t *testing.T, method, path, body string) <-chan proxyResponse {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, f.url+path, strings.NewReader(body))
	require.NoError(t, err)
	if f.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+f.bearer)
	}
	req.Header.Set("Content-Type", "application/json")
	if method == "PATCH" {
		req.Header.Set("Content-Type", "application/merge-patch+json")
	}
	req.Header.Set("Impersonate-User", "untrusted")
	req.Header.Set("Impersonate-Group", "untrusted")
	done := make(chan proxyResponse, 1)
	go func() {
		start := time.Now()
		res, err := f.http.Do(req)
		if err != nil {
			done <- proxyResponse{err: err}
			return
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		done <- proxyResponse{res.StatusCode, data, err, time.Since(start)}
	}()
	return done
}

func response(t *testing.T, done <-chan proxyResponse, want int) []byte {
	t.Helper()
	select {
	case res := <-done:
		require.NoError(t, res.err)
		require.Equal(t, want, res.code, string(res.body))
		t.Logf("proxy HTTP %d in %v", res.code, res.elapsed.Round(time.Millisecond))
		return res.body
	case <-time.After(15 * time.Second):
		t.Fatal("proxy did not return after authorization")
	}
	return nil
}

func (f *proxyFixture) call(t *testing.T, method, path, body string, want int) []byte {
	t.Helper()
	return response(t, f.send(t, method, path, body), want)
}

func TestAPIProxy(t *testing.T) {
	f := newProxy(t)
	const self = "/apis/authentication.k8s.io/v1/selfsubjectreviews"
	const review = `{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview"}`
	f.call(t, "POST", self, review, 403)
	f.policy(t, f.execution, jit.Approval{Mode: "Auto"})
	for _, token := range []string{"", "not-a-token", f.token(t, "other")} {
		f.bearer = token
		f.call(t, "POST", self, review, 401)
	}
	f.bearer = f.token(t, proxyAudience)
	var result authn.SelfSubjectReview
	require.NoError(t, json.Unmarshal(f.call(t, "POST", self, review, 201), &result))
	require.Equal(t, "system:serviceaccount:"+f.execution.Namespace+":"+f.execution.Name, result.Status.UserInfo.Username)
	require.NotContains(t, result.Status.UserInfo.Groups, "untrusted")
	require.Equal(t, "no matching policy\n", string(f.call(t, "GET", "/api/v1/namespaces/kube-jit/secrets", "", 403)))
	f.revoke(t, f.impersonation, "system:serviceaccount:kube-jit:kube-jit", "impersonate", f.execution.Name)
	var status metav1.Status
	require.NoError(t, json.Unmarshal(f.call(t, "POST", self, review, 403), &status))
	require.Contains(t, status.Message, "impersonate")
}

func TestProxyCRUD(t *testing.T) {
	f := newProxy(t)
	auto := jit.Approval{Mode: "Auto"}
	f.policy(t, f.account(t, "no-access"), auto)
	const create = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"demo"},"data":{"value":"created"}}`
	f.call(t, "POST", f.maps, create, 403)
	f.policy(t, f.execution, auto)
	path := f.maps + "/demo"
	f.call(t, "POST", f.maps, create, 201)
	f.call(t, "POST", f.maps, create, 409)
	events := f.call(t, "GET", f.maps+"?watch=true&resourceVersion=0&timeoutSeconds=2", "", 200)
	require.Contains(t, string(events), `"ADDED"`)
	require.Contains(t, string(events), `"demo"`)
	var cm corev1.ConfigMap
	require.NoError(t, json.Unmarshal(f.call(t, "GET", path, "", 200), &cm))
	require.Equal(t, "created", cm.Data["value"])
	cm.Data["value"] = "updated"
	data, err := json.Marshal(cm)
	require.NoError(t, err)
	f.call(t, "PUT", path, string(data), 200)
	f.call(t, "PATCH", path+"?dryRun=All", `{"data":{"value":"dry"}}`, 200)
	f.checkValue(t, "updated")
	f.call(t, "PATCH", path, `{"data":{"value":"patched"}}`, 200)
	f.checkValue(t, "patched")
	f.call(t, "DELETE", path, "", 200)
	require.True(t, apierrors.IsNotFound(f.Get(t.Context(), client.ObjectKey{Namespace: f.caller.Namespace, Name: "demo"}, &corev1.ConfigMap{})))
	f.call(t, "GET", path, "", 404)
}

func (f *proxyFixture) checkValue(t *testing.T, want string) {
	t.Helper()
	var cm corev1.ConfigMap
	require.NoError(t, f.Get(t.Context(), client.ObjectKey{Namespace: f.caller.Namespace, Name: "demo"}, &cm))
	require.Equal(t, want, cm.Data["value"])
}

func TestProxyUnsupported(t *testing.T) {
	f := newProxy(t)
	f.policy(t, f.execution, jit.Approval{Mode: "Auto"})
	const pod = "/api/v1/namespaces/default/pods/demo/"
	for _, path := range []string{
		pod + "log?follow=true",
		pod + "exec", pod + "attach", pod + "portforward", "/api/v1/namespaces/default/services/demo/proxy",
	} {
		f.call(t, "GET", path, "", 400)
	}
}
