package e2e

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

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

func kindClient(t *testing.T) client.Client {
	t.Helper()
	if os.Getenv("RUN_E2E") != "1" {
		t.Skip("set RUN_E2E=1 to run against kind")
	}
	config, err := clientcmd.LoadFromFile("../.kind/kubeconfig")
	require.NoError(t, err, "run mise run kind:deploy first")
	cfg, err := clientcmd.NewNonInteractiveClientConfig(*config, "kind-kube-jit", &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	require.NoError(t, err)

	scheme := runtime.NewScheme()
	require.NoError(t, jit.AddToScheme(scheme))
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return c
}

func createRequest(t *testing.T, c client.Client, expiresAt time.Time) client.ObjectKey {
	t.Helper()
	request := &jit.JITAccessRequest{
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
	require.NoError(t, c.Create(t.Context(), request))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		assert.NoError(t, client.IgnoreNotFound(c.Delete(ctx, request)))
	})
	return client.ObjectKeyFromObject(request)
}
