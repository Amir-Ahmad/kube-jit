package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

type manualProxy struct {
	*proxyFixture
	bot    mockBot
	policy *jit.JITAccessPolicy
	labels client.MatchingLabels
}

const change = `{"data":{"value":"approved"}}`

func newManualProxy(t *testing.T) *manualProxy {
	t.Helper()
	f := newProxy(t)
	createForTest(t, f.Client, &corev1.ConfigMap{Name: "demo", Namespace: f.ns, Data: map[string]string{"value": "original"}})
	bot := newMockBot(t)
	_, g := newGateway(t, f.Client, bot)
	policy := f.policy(t, f.execution, jit.Approval{Mode: "Manual", ApprovalGatewayRef: &jit.NameRef{Name: g.Name}, AllowedMinutes: []int32{15}})
	labels := client.MatchingLabels{"kube-jit.amir-ahmad.github.io/policy-uid": string(policy.UID)}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		assert.NoError(t, f.DeleteAllOf(ctx, &jit.JITAccessRequest{}, client.InNamespace(proxyNS), labels))
	})
	return &manualProxy{f, bot, policy, labels}
}

// Observe the proxy-created request; never submit an approval on the caller's behalf.
func (f *manualProxy) pending(t *testing.T, body string) (*jit.JITAccessRequest, <-chan proxyResponse) {
	t.Helper()
	path := f.maps + "/demo"
	done := f.send(t, "PATCH", path, body)
	q := f.waitPrompt(t, done)
	require.Equal(t, path, q.Spec.Path)
	require.Equal(t, "patch", q.Spec.Verb)
	return q, done
}

func (f *manualProxy) waitPrompt(t *testing.T, done <-chan proxyResponse) *jit.JITAccessRequest {
	t.Helper()
	var q *jit.JITAccessRequest
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(30 * time.Second)
	for q == nil {
		select {
		case res := <-done:
			t.Fatalf("proxy returned before decision: HTTP %d (%v): %s", res.code, res.err, res.body)
		case <-deadline:
			t.Fatalf("no pending prompt for %s", f.policy.Name)
		case <-tick.C:
			var list jit.JITAccessRequestList
			require.NoError(t, f.List(t.Context(), &list, client.InNamespace(proxyNS), f.labels))
			for i := range list.Items {
				item := &list.Items[i]
				if item.Status.Decision == "" && item.Status.Prompt != nil {
					q = item
					break
				}
			}
		}
	}
	require.Equal(t, f.bot.account, q.Status.Prompt.AccountID)
	require.Equal(t, f.caller.UID, q.Spec.CallerUID)
	require.Equal(t, f.policy.Generation, q.Spec.PolicyRef.Generation)
	require.Len(t, q.Spec.RequestSHA256, 64)
	return q
}

func (f *manualProxy) decision(t *testing.T, q *jit.JITAccessRequest, want string) {
	t.Helper()
	require.NoError(t, f.Get(t.Context(), client.ObjectKeyFromObject(q), q))
	require.Equal(t, want, q.Status.Decision)
}

func (f *manualProxy) click(t *testing.T, q *jit.JITAccessRequest, button string) {
	t.Helper()
	f.bot.click(t, q, click{ID: string(q.UID), User: 44, Data: button})
}

func TestProxyApproveOnce(t *testing.T) {
	f := newManualProxy(t)
	first, done := f.pending(t, change)
	f.click(t, first, "once")
	response(t, done, 200)
	f.decision(t, first, "ApprovedOnce")
	f.checkValue(t, "approved")

	// Restore the resource independently so even an identical replay is observable.
	var cm corev1.ConfigMap
	require.NoError(t, f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "demo"}, &cm))
	cm.Data["value"] = "restored"
	require.NoError(t, f.Update(t.Context(), &cm))
	replay, done := f.pending(t, change)
	require.NotEqual(t, first.UID, replay.UID)
	require.Equal(t, first.Spec.RequestSHA256, replay.Spec.RequestSHA256)
	f.checkValue(t, "restored")
	f.click(t, replay, "deny")
	response(t, done, 403)
	f.decision(t, replay, "Denied")
	f.checkValue(t, "restored")

	changed, done := f.pending(t, `{"data":{"value":"different"}}`)
	require.NotEqual(t, first.Spec.RequestSHA256, changed.Spec.RequestSHA256)
	f.click(t, changed, "deny")
	response(t, done, 403)
	f.checkValue(t, "restored")
}

func TestProxyTimedGrant(t *testing.T) {
	f := newManualProxy(t)
	q, done := f.pending(t, change)
	f.click(t, q, "15")
	response(t, done, 200)
	f.decision(t, q, "ApprovedTimed")
	require.NotNil(t, q.Status.ValidUntil)
	f.checkValue(t, "approved")
	// The grant covers a different verb and a different body, but not new RBAC.
	f.call(t, "GET", f.maps, "", 200)
	f.call(t, "PATCH", f.maps+"/demo", `{"data":{"value":"reused"}}`, 200)
	f.checkValue(t, "reused")
	f.call(t, "GET", "/api/v1/namespaces/"+f.ns+"/secrets", "", 403)
	require.Equal(t, 1, f.bot.state(t).Sent)

	// Backdate the real grant rather than waiting fifteen minutes in CI.
	until := metav1.NewTime(time.Now().Add(-time.Second))
	decided := metav1.NewTime(until.Add(-15 * time.Minute))
	q.Status.ValidUntil, q.Status.DecidedAt = &until, &decided
	require.NoError(t, f.Status().Update(t.Context(), q))
	next, done := f.pending(t, change)
	f.click(t, next, "deny")
	response(t, done, 403)
	f.checkValue(t, "reused")
}

func TestProxyTimedGrantBinding(t *testing.T) {
	for _, tc := range []string{"recreated caller", "revised policy"} {
		t.Run(tc, func(t *testing.T) {
			f := newManualProxy(t)
			q, done := f.pending(t, change)
			f.click(t, q, "15")
			response(t, done, 200)
			f.decision(t, q, "ApprovedTimed")
			if tc == "recreated caller" {
				require.NoError(t, f.Delete(t.Context(), f.caller))
				f.caller = f.account(t, f.caller.Name)
				require.NotEqual(t, q.Spec.CallerUID, f.caller.UID)
				f.bearer = f.token(t, proxyAudience)
			} else {
				f.policy.Spec.Approval.AllowedMinutes = []int32{5, 15}
				require.NoError(t, f.Update(t.Context(), f.policy))
				require.Greater(t, f.policy.Generation, q.Spec.PolicyRef.Generation)
			}
			next, done := f.pending(t, `{"data":{"value":"not-authorized"}}`)
			f.click(t, next, "deny")
			response(t, done, 403)
			f.checkValue(t, "approved")
		})
	}
}

func TestProxyRevocation(t *testing.T) {
	t.Run("policy", func(t *testing.T) {
		f := newManualProxy(t)
		q, done := f.pending(t, change)
		f.policy.Spec.Approval.AllowedMinutes = []int32{5}
		require.NoError(t, f.Update(t.Context(), f.policy))
		response(t, done, 403)
		f.decision(t, q, "Denied")
		f.checkValue(t, "original")
	})
	t.Run("RBAC", func(t *testing.T) {
		f := newManualProxy(t)
		q, done := f.pending(t, change)
		f.revoke(t, f.access, "system:serviceaccount:"+f.ns+":"+f.execution.Name, "patch", "demo")
		f.click(t, q, "once")
		f.decision(t, q, "ApprovedOnce")
		require.Equal(t, "not approved\n", string(response(t, done, 403)))
		f.checkValue(t, "original")
	})
}

func TestProxyAutoBeforeManual(t *testing.T) {
	f := newManualProxy(t)
	f.proxyFixture.policy(t, f.execution, jit.Approval{Mode: "Auto"})
	f.call(t, "PATCH", f.maps+"/demo", change, 200)
	f.checkValue(t, "approved")
	require.Zero(t, f.bot.state(t).Sent)
	var requests jit.JITAccessRequestList
	require.NoError(t, f.List(t.Context(), &requests, client.InNamespace(proxyNS), f.labels))
	require.Empty(t, requests.Items)
}
