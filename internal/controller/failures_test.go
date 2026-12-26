package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
	"github.com/Amir-Ahmad/kube-jit/internal/approval"
)

func TestCachedRequestLifecycle(t *testing.T) {
	r, p := withGateway(t)
	q := request(t, r)
	q.Status.Prompt = &jit.PromptReceipt{Provider: "test", DestinationID: "channel-A"}
	require.NoError(t, r.Status().Update(t.Context(), q))
	r.APIReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*jit.JITAccessRequest); ok {
			t.Fatal("unexpected live request read")
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	r.Retention = time.Hour
	now := r.now()
	r.clock = func() time.Time { return now }
	for _, wait := range []time.Duration{time.Minute, 0, time.Hour, 0} {
		res, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, wait, res.RequeueAfter)
		now = now.Add(wait)
	}
	require.Zero(t, p.sends)
	require.True(t, apierrors.IsNotFound(r.Get(t.Context(), req.NamespacedName, q)))
}

func TestStalePendingCacheDoesNotSend(t *testing.T) {
	for name, mutate := range map[string]func(*jit.JITAccessRequest){
		"decided":     func(q *jit.JITAccessRequest) { q.Status.Decision = "Denied" },
		"terminating": func(q *jit.JITAccessRequest) { now := metav1.Now(); q.DeletionTimestamp = &now },
		"replaced":    func(q *jit.JITAccessRequest) { q.UID = "replacement" },
		"delivered": func(q *jit.JITAccessRequest) {
			q.Status.Prompt = &jit.PromptReceipt{Provider: "test", DestinationID: "channel-A"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, p := withGateway(t)
			r.APIReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				err := c.Get(ctx, key, obj, opts...)
				if q, ok := obj.(*jit.JITAccessRequest); ok && err == nil {
					mutate(q)
				}
				return err
			}})
			_, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.Zero(t, p.sends)
		})
	}
}

func TestPolicyBinding(t *testing.T) {
	r := fixture(t)
	for name, mutate := range map[string]func(*jit.RequestSpec){
		"recreated policy":        func(s *jit.RequestSpec) { s.PolicyRef.UID = "new" },
		"generation":              func(s *jit.RequestSpec) { s.PolicyRef.Generation++ },
		"wrong caller namespace":  func(s *jit.RequestSpec) { s.Caller.Namespace = "other" },
		"wrong execution account": func(s *jit.RequestSpec) { s.ExecutionServiceAccount.Name = "other" },
		"wrong gateway":           func(s *jit.RequestSpec) { s.Approval.ApprovalGatewayRef.Name = "other" },
		"expanded duration":       func(s *jit.RequestSpec) { s.Approval.AllowedMinutes = []int32{15, 30} },
	} {
		t.Run(name, func(t *testing.T) {
			q := request(t, r)
			mutate(&q.Spec)
			valid, err := r.validPolicy(t.Context(), q.Spec)
			require.NoError(t, err)
			require.False(t, valid)
		})
	}
}

func TestPolicyReadFailureRemainsPending(t *testing.T) {
	r, p := withGateway(t)
	outage := errors.New("policy unavailable")
	r.APIReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*jit.JITAccessPolicy); ok {
			return outage
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	res, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, res.RequeueAfter)
	require.Zero(t, p.sends)
	q := request(t, r)
	q.Status.Prompt = &jit.PromptReceipt{Provider: "test"}
	ok, err := r.Decide(t.Context(), q, approval.Decision{Action: "ApprovedOnce", ApproverID: "test:44"})
	require.ErrorIs(t, err, outage)
	require.False(t, ok)
	require.Empty(t, request(t, r).Status.Decision)
	r.APIReader = r.Client
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, 1, p.sends)
}

func TestAmbiguousReceiptWrite(t *testing.T) {
	for name, persist := range map[string]bool{"lost response": true, "lost write": false} {
		t.Run(name, func(t *testing.T) {
			r, p := withGateway(t)
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if persist {
					require.NoError(t, c.SubResource(sub).Update(ctx, obj, opts...))
				}
				return context.DeadlineExceeded
			}})
			res, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, 1, p.sends)
			if persist {
				require.Nil(t, p.disabled)
				require.NotNil(t, request(t, r).Status.Prompt)
				require.Equal(t, time.Minute, res.RequeueAfter)
			} else {
				require.NotNil(t, p.disabled)
				require.Nil(t, request(t, r).Status.Prompt)
				require.Equal(t, 15*time.Second, res.RequeueAfter)
			}
		})
	}
}

func TestExpiresDuringDelivery(t *testing.T) {
	r, p := withGateway(t)
	deadline := request(t, r).Spec.ExpiresAt.Time
	p.onSend = func() { r.clock = func() time.Time { return deadline } }
	res, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, time.Millisecond, res.RequeueAfter)
	require.NotNil(t, p.disabled)
	require.Nil(t, request(t, r).Status.Prompt)
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "Expired", request(t, r).Status.Decision)
}
