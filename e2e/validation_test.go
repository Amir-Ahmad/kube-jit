package e2e

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

func TestRequestValidation(t *testing.T) {
	c := kindClient(t)
	for _, minutes := range []int32{0, 2881} {
		q := newRequest(time.Now().Add(time.Minute))
		q.Spec.Approval.AllowedMinutes = []int32{minutes}
		err := c.Create(t.Context(), q, client.DryRunAll)
		require.True(t, apierrors.IsInvalid(err), "minutes %d: %v", minutes, err)
	}
	q := newRequest(time.Now().Add(time.Minute))
	bindPolicy(t, c, q)
	submit(t, c, q)
	q.Spec.ExecutionServiceAccount.Name = "other"
	err := c.Update(t.Context(), q, client.DryRunAll)
	require.True(t, apierrors.IsInvalid(err), "changed request spec: %v", err)
	require.ErrorContains(t, err, "Request is immutable")
}

func TestControllerRBAC(t *testing.T) {
	admin := kindClient(t)
	cfg := kindConfig(t)
	cfg.Impersonate.UserName = "system:serviceaccount:kube-jit:kube-jit"
	c, err := client.New(cfg, client.Options{Scheme: admin.Scheme()})
	require.NoError(t, err)
	ctx := t.Context()
	require.NoError(t, c.List(ctx, &jit.JITAccessRequestList{}, client.InNamespace("kube-jit")))
	q := newRequest(time.Now().Add(time.Minute))
	require.NoError(t, c.Create(ctx, q, client.DryRunAll))
	outside := newRequest(time.Now().Add(time.Minute))
	outside.Namespace = "default"
	for name, err := range map[string]error{
		"list secrets":             c.List(ctx, &corev1.SecretList{}, client.InNamespace("kube-jit")),
		"read outside namespace":   c.List(ctx, &jit.JITAccessRequestList{}, client.InNamespace("default")),
		"create outside namespace": c.Create(ctx, outside, client.DryRunAll),
		"update request spec":      c.Update(ctx, q, client.DryRunAll),
	} {
		require.True(t, apierrors.IsForbidden(err), "%s: %v", name, err)
	}
}
