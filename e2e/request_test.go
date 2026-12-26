package e2e

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

func TestMain(m *testing.M) {
	log.SetLogger(logr.Discard())
	os.Exit(m.Run())
}

func TestRequestDecision(t *testing.T) {
	c := kindClient(t)
	for _, tc := range []struct {
		name      string
		expiresIn time.Duration
		want      string
	}{
		{"expired", -time.Minute, "Expired"},
		{"missing_policy", time.Hour, "Denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := createRequest(t, c, time.Now().Add(tc.expiresIn))

			var got jit.JITAccessRequest
			require.EventuallyWithT(t, func(check *assert.CollectT) {
				require.NoError(check, c.Get(t.Context(), key, &got))
				assert.NotEmpty(check, got.Status.Decision)
			}, time.Minute, 250*time.Millisecond, "waiting for decision on %s", key)

			assert.Equal(t, tc.want, got.Status.Decision)
			assert.NotNil(t, got.Status.DecidedAt)
			assert.Nil(t, got.Status.ValidUntil)
		})
	}
}

func kindConfig(t *testing.T) *rest.Config {
	t.Helper()
	if os.Getenv("RUN_E2E") != "1" {
		t.Skip("set RUN_E2E=1 to run against kind")
	}
	config, err := clientcmd.LoadFromFile("../.kind/kubeconfig")
	require.NoError(t, err, "run mise run kind:deploy first")
	cfg, err := clientcmd.NewNonInteractiveClientConfig(*config, "kind-kube-jit", &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	require.NoError(t, err)

	return cfg
}

func kindClient(t *testing.T) client.Client {
	t.Helper()
	cfg := kindConfig(t)
	scheme := runtime.NewScheme()
	require.NoError(t, coordinationv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, jit.AddToScheme(scheme))
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return c
}

func createForTest(t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	require.NoError(t, c.Create(t.Context(), obj))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		assert.NoError(t, client.IgnoreNotFound(c.Delete(ctx, obj)))
	})
}

func bindPolicy(t *testing.T, c client.Client, q *jit.JITAccessRequest) *jit.JITAccessPolicy {
	policy := &jit.JITAccessPolicy{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "e2e-"},
		Spec:       jit.PolicySpec{Subjects: []jit.ServiceAccount{q.Spec.Caller}, ExecutionServiceAccount: q.Spec.ExecutionServiceAccount, Approval: q.Spec.Approval},
	}
	createForTest(t, c, policy)
	q.Spec.PolicyRef = jit.PolicyRef{Name: policy.Name, UID: policy.UID, Generation: policy.Generation}
	return policy
}

func TestPolicyChangeWakesPendingRequest(t *testing.T) {
	c := kindClient(t)
	q := newRequest(time.Now().Add(time.Minute))
	policy := bindPolicy(t, c, q)
	key := submit(t, c, q)
	// The missing gateway keeps this request pending. A policy event must
	// invalidate it before the next 15-second delivery retry.
	var got jit.JITAccessRequest
	require.Never(t, func() bool {
		return c.Get(t.Context(), key, &got) == nil && got.Status.Decision != ""
	}, time.Second, 100*time.Millisecond)
	policy.Spec.Approval.AllowedMinutes = []int32{5}
	require.NoError(t, c.Update(t.Context(), policy))
	require.Eventually(t, func() bool {
		return c.Get(t.Context(), key, &got) == nil && got.Status.Decision == "Denied"
	}, 5*time.Second, 100*time.Millisecond)
}

func TestRequiresCallerUID(t *testing.T) {
	c := kindClient(t)
	q := newRequest(time.Now().Add(time.Minute))
	q.Spec.CallerUID = ""
	err := c.Create(t.Context(), q, client.DryRunAll)
	require.True(t, apierrors.IsInvalid(err), "expected invalid caller UID, got %v", err)
}

func TestRequestRetention(t *testing.T) {
	c := kindClient(t)
	key := createRequest(t, c, time.Now().Add(-time.Minute))
	var q jit.JITAccessRequest
	require.Eventually(t, func() bool {
		return c.Get(t.Context(), key, &q) == nil && q.Status.Decision == "Expired"
	}, time.Minute, 250*time.Millisecond)
	// Simulate a decision older than the kind deployment's one-hour retention.
	old := metav1.NewTime(time.Now().Add(-30 * 24 * time.Hour))
	q.Status.DecidedAt = &old
	require.NoError(t, c.Status().Update(t.Context(), &q))
	require.Eventually(t, func() bool {
		return apierrors.IsNotFound(c.Get(t.Context(), key, &q))
	}, 10*time.Second, 250*time.Millisecond)
}

func newRequest(expiresAt time.Time) *jit.JITAccessRequest {
	return &jit.JITAccessRequest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-jit", GenerateName: "e2e-"},
		Spec: jit.RequestSpec{
			Caller:                  jit.ServiceAccount{Namespace: "default", Name: "caller"},
			CallerUID:               "e2e-caller",
			PolicyRef:               jit.PolicyRef{Name: "e2e-missing", UID: "e2e-policy", Generation: 1},
			ExecutionServiceAccount: jit.ServiceAccount{Namespace: "default", Name: "executor"},
			Approval:                jit.Approval{Mode: "Manual", ApprovalGatewayRef: &jit.NameRef{Name: "missing"}},
			Method:                  "GET",
			Verb:                    "list",
			Path:                    "/api/v1/namespaces/default/pods",
			RequestSHA256:           strings.Repeat("0", 64),
			ExpiresAt:               metav1.NewTime(expiresAt),
		},
	}
}

func createRequest(t *testing.T, c client.Client, expiresAt time.Time) client.ObjectKey {
	t.Helper()
	return submit(t, c, newRequest(expiresAt))
}

func submit(t *testing.T, c client.Client, request *jit.JITAccessRequest) client.ObjectKey {
	t.Helper()
	createForTest(t, c, request)
	return client.ObjectKeyFromObject(request)
}
