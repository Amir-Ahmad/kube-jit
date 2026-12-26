package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
	"github.com/Amir-Ahmad/kube-jit/internal/approval"
)

type fakeProvider struct {
	onSend   func()
	sends    int
	disabled *jit.PromptReceipt
}

func (*fakeProvider) Matches(p *jit.PromptReceipt) bool {
	return p != nil && p.Provider == "test" && p.DestinationID == "channel-A"
}

func (p *fakeProvider) Send(context.Context, *jit.JITAccessRequest) (*jit.PromptReceipt, error) {
	p.sends++
	if p.onSend != nil {
		p.onSend()
	}
	return &jit.PromptReceipt{Provider: "test", DestinationID: "channel-A", MessageID: "msg-5"}, nil
}

func (p *fakeProvider) Disable(_ context.Context, receipt *jit.PromptReceipt) error {
	p.disabled = receipt
	return nil
}

func withGateway(t *testing.T) (*JITAccessRequestReconciler, *fakeProvider) {
	t.Helper()
	r := fixture(t)
	g := &jit.JITApprovalGateway{ObjectMeta: metav1.ObjectMeta{Name: "team", Namespace: req.Namespace}}
	require.NoError(t, r.Create(t.Context(), g))
	p := &fakeProvider{}
	r.Resolve = func(_ context.Context, _ client.Reader, gateway *jit.JITApprovalGateway) (approval.Provider, error) {
		require.Equal(t, client.ObjectKeyFromObject(g), client.ObjectKeyFromObject(gateway))
		return p, nil
	}
	return r, p
}

func TestReceiptConflictDoesNotResend(t *testing.T) {
	r, p := withGateway(t)
	p.onSend = func() {
		// An unrelated metadata change races delivery.
		q := request(t, r)
		q.Labels = map[string]string{"changed": "true"}
		require.NoError(t, r.Update(t.Context(), q))
	}
	for range 2 {
		_, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
	}
	require.Equal(t, 1, p.sends)
	require.Nil(t, p.disabled)
	require.Equal(t, "msg-5", request(t, r).Status.Prompt.MessageID)
}

func TestProviderChangeReplacesPromptOnce(t *testing.T) {
	r, p := withGateway(t)
	q := request(t, r)
	q.Status.Prompt = &jit.PromptReceipt{Provider: "other", DestinationID: "channel-A", MessageID: "msg-5"}
	require.NoError(t, r.Status().Update(t.Context(), q))
	for range 2 {
		res, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, time.Minute, res.RequeueAfter)
	}
	require.Equal(t, 1, p.sends)
	require.Equal(t, "test", request(t, r).Status.Prompt.Provider)
}

func TestRejectEmptyCallerUID(t *testing.T) {
	r := fixture(t)
	q := request(t, r)
	q.Spec.CallerUID = ""
	valid, err := r.validPolicy(t.Context(), q.Spec)
	require.NoError(t, err)
	require.False(t, valid)
}

func TestRetention(t *testing.T) {
	for _, tc := range []struct {
		decision string
		minutes  int32
		window   time.Duration
	}{
		{"ApprovedTimed", 15, 15 * time.Minute},
		{"ApprovedOnce", 0, time.Minute},
		{"Denied", 0, 0},
		{"Expired", 0, 0},
	} {
		t.Run(tc.decision, func(t *testing.T) {
			r := fixture(t)
			start := r.now()
			require.NoError(t, r.finish(t.Context(), request(t, r), tc.decision, "", tc.minutes))
			r.Retention = 20 * time.Second
			res, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, tc.window+r.Retention, res.RequeueAfter)
			now := start.Add(res.RequeueAfter)
			r.clock = func() time.Time { return now }
			r.Retention = 0
			_, err = r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, tc.decision, request(t, r).Status.Decision)
			r.Retention = 20 * time.Second
			_, err = r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.True(t, apierrors.IsNotFound(r.Get(t.Context(), req.NamespacedName, &jit.JITAccessRequest{})))
		})
	}
}

func TestReceiptRacePreservesWinningPrompt(t *testing.T) {
	r, p := withGateway(t)
	winner := &jit.PromptReceipt{Provider: "test", DestinationID: "channel-A", MessageID: "msg-6"}
	p.onSend = func() {
		q := request(t, r)
		q.Status.Prompt = winner
		require.NoError(t, r.Status().Update(t.Context(), q))
	}
	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, winner, request(t, r).Status.Prompt)
	require.NotNil(t, p.disabled)
	require.Equal(t, "msg-5", p.disabled.MessageID)
}
