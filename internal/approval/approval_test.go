package approval

import (
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

func TestGatewayForRequest(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	require.NoError(t, jit.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	q := &jit.JITAccessRequest{Namespace: "proxy"}
	_, err := GatewayForRequest(ctx, c, q)
	require.ErrorContains(t, err, "missing approval gateway reference")

	q.Spec.Approval.ApprovalGatewayRef = &jit.NameRef{Name: "team"}
	other := &jit.JITApprovalGateway{Namespace: "other", Name: "team"}
	require.NoError(t, c.Create(ctx, other))
	_, err = GatewayForRequest(ctx, c, q)
	require.True(t, apierrors.IsNotFound(err), "must not resolve across namespaces: %v", err)

	local := &jit.JITApprovalGateway{Namespace: q.Namespace, Name: "team", Finalizers: []string{"example.org/cleanup"}}
	require.NoError(t, c.Create(ctx, local))
	g, err := GatewayForRequest(ctx, c, q)
	require.NoError(t, err)
	require.Equal(t, q.Namespace, g.Namespace)
	require.NoError(t, c.Delete(ctx, local))
	_, err = GatewayForRequest(ctx, c, q)
	require.ErrorContains(t, err, "terminating")
}
