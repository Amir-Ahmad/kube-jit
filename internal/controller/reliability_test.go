package controller

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func withGateway(t *testing.T) *JITAccessRequestReconciler {
	t.Helper()
	r := fixture(t)
	require.NoError(t, corev1.AddToScheme(r.Scheme))
	g := &jit.JITApprovalGateway{ObjectMeta: metav1.ObjectMeta{Name: "telegram", Namespace: req.Namespace}}
	g.Spec.Telegram.ChatID = -1
	g.Spec.Telegram.BotTokenSecretRef = corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "bot"}, Key: "token"}
	require.NoError(t, r.Create(t.Context(), g))
	require.NoError(t, r.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "bot", Namespace: req.Namespace}, Data: map[string][]byte{"token": []byte("123:test")}}))
	return r
}

func TestReceiptConflictDoesNotResend(t *testing.T) {
	r := withGateway(t)
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	sends := 0
	http.DefaultTransport = roundTrip(func(h *http.Request) (*http.Response, error) {
		require.True(t, strings.HasSuffix(h.URL.Path, "/sendMessage"))
		sends++
		// An unrelated metadata change races delivery.
		if sends == 1 {
			q := request(t, r)
			q.Labels = map[string]string{"changed": "true"}
			require.NoError(t, r.Update(t.Context(), q))
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":5,"chat":{"id":-1}}}`))}, nil
	})
	for range 2 {
		_, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
	}
	require.Equal(t, 1, sends)
	require.Equal(t, int64(5), request(t, r).Status.TelegramMessage.MessageID)
}

func TestDeliveredPromptRequeuesAtDeadline(t *testing.T) {
	r := withGateway(t)
	q := request(t, r)
	q.Status.TelegramMessage = &jit.TelegramMessage{BotID: 123, ChatID: -1, MessageID: 5}
	require.NoError(t, r.Status().Update(t.Context(), q))
	res, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, time.Minute, res.RequeueAfter)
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
			require.NoError(t, r.finish(t.Context(), request(t, r), tc.decision, 0, tc.minutes))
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
	r := withGateway(t)
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	var disabled bool
	http.DefaultTransport = roundTrip(func(h *http.Request) (*http.Response, error) {
		if strings.HasSuffix(h.URL.Path, "/editMessageReplyMarkup") {
			disabled = true
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":5,"chat":{"id":-1}}}`))}, nil
	})
	winner := &jit.TelegramMessage{BotID: 123, ChatID: -1, MessageID: 6}
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		q := request(t, r)
		q.Status.TelegramMessage = winner
		require.NoError(t, c.Status().Update(ctx, q))
		return c.Status().Update(ctx, obj, opts...)
	}})
	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, winner, request(t, r).Status.TelegramMessage)
	require.True(t, disabled)
}
