package e2e

import (
	"context"
	"net/http"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

func TestProxyExec(t *testing.T) {
	f := newManualProxy(t)
	// Let kubectl discover the API and read the pod without granting that
	// automatic policy any access to pods/exec.
	reader := f.account(t, "reader")
	f.impersonation.Rules[0].ResourceNames = append(f.impersonation.Rules[0].ResourceNames, reader.Name)
	require.NoError(t, f.Update(t.Context(), f.impersonation))
	f.role(t, "reader", f.ns, reader.Name, rbac.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}})
	f.proxyFixture.policy(t, reader, jit.Approval{Mode: "Auto"})
	pod := &corev1.Pod{Name: "demo", Namespace: f.ns, Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name: "app", Image: "busybox:1.38.0", Command: []string{"sleep", "600"},
	}}}}
	createForTest(t, f.Client, pod)
	require.Eventually(t, func() bool {
		var current corev1.Pod
		return f.Get(t.Context(), client.ObjectKeyFromObject(pod), &current) == nil && current.Status.Phase == corev1.PodRunning
	}, 90*time.Second, time.Second)

	var secret corev1.Secret
	require.NoError(t, f.Get(t.Context(), client.ObjectKey{Namespace: proxyNS, Name: "kube-jit-tls"}, &secret))
	config := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(api.Config{
		Clusters:       map[string]*api.Cluster{"proxy": {Server: f.url, TLSServerName: "kube-jit.kube-jit.svc", CertificateAuthorityData: secret.Data[corev1.TLSCertKey]}},
		AuthInfos:      map[string]*api.AuthInfo{"caller": {Token: f.bearer}},
		Contexts:       map[string]*api.Context{"test": {Cluster: "proxy", AuthInfo: "caller", Namespace: f.ns}},
		CurrentContext: "test",
	}, config))
	run := func(args ...string) <-chan proxyResponse {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", config, "exec"}, args...)...)
		done := make(chan proxyResponse, 1)
		go func() {
			defer cancel()
			out, err := cmd.CombinedOutput()
			done <- proxyResponse{body: out, err: err}
		}()
		return done
	}
	ls := func() <-chan proxyResponse { return run("demo", "--", "ls", "/etc/hostname") }
	// kubectl falls back to SPDY on failed upgrades and can mask the original
	// status. Send the handshake directly for precise rejection assertions.
	checkUpgrade := func(options string, want int) {
		t.Helper()
		url := f.url + "/api/v1/namespaces/" + f.ns + "/pods/demo/exec?command=ls&container=app&stdout=true" + options
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		require.NoError(t, err)
		r.Header.Set("Authorization", "Bearer "+f.bearer)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		r.Header.Set("Sec-WebSocket-Protocol", "v5.channel.k8s.io")
		resp, err := f.http.Do(r)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, want, resp.StatusCode)
	}
	checkUpgrade("", http.StatusForbidden)
	require.Zero(t, f.bot.state(t).Sent)
	f.role(t, "exec", f.ns, f.execution.Name, rbac.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods/exec"}, Verbs: []string{"get", "create"}})

	done := ls()
	q := f.waitPrompt(t, done)
	require.Equal(t, "exec", q.Spec.Verb)
	require.Equal(t, "Container: \"app\"\nCommand: [\"ls\" \"/etc/hostname\"]", q.Spec.Preview.Content)
	f.click(t, q, "once")
	result := <-done
	require.NoError(t, result.err, string(result.body))
	require.Equal(t, "/etc/hostname\n", string(result.body))
	f.decision(t, q, "ApprovedOnce")

	done = ls()
	replay := f.waitPrompt(t, done)
	require.NotEqual(t, q.UID, replay.UID)
	f.click(t, replay, "deny")
	require.Error(t, (<-done).err)
	f.decision(t, replay, "Denied")

	done = ls()
	grant := f.waitPrompt(t, done)
	f.click(t, grant, "15")
	result = <-done
	require.NoError(t, result.err, string(result.body))
	f.decision(t, grant, "ApprovedTimed")
	result = <-run("demo", "--", "echo", "grant reused")
	require.NoError(t, result.err, string(result.body))
	require.Equal(t, "grant reused\n", string(result.body))
	result = <-run("demo", "--", "sh", "-c", "echo error-output >&2; exit 7")
	var exit *exec.ExitError
	require.ErrorAs(t, result.err, &exit)
	require.Equal(t, 7, exit.ExitCode())
	require.Contains(t, string(result.body), "error-output")
	checkUpgrade("&tty=true", http.StatusBadRequest)
	checkUpgrade("&stdin=true", http.StatusBadRequest)
	result = <-run("-i", "demo", "--", "echo", "unexpected")
	require.Error(t, result.err)
	require.NotContains(t, string(result.body), "unexpected")

	require.Equal(t, 3, f.bot.state(t).Sent)
}
