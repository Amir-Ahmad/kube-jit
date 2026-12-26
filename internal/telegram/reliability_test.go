package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
	"github.com/Amir-Ahmad/kube-jit/internal/approval"
)

const goodUpdate = `{"update_id":9,"callback_query":{"id":"good","message":{"message_id":5,"chat":{"id":-1}},"data":"uid:once","from":{"id":44}}}`

func TestCallbackBeforeCacheObservesReceipt(t *testing.T) {
	p, b, key := fixture(t)
	b.http.Transport = transport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/getUpdates") {
			return reply("[" + goodUpdate + "]")
		}
		return reply("true")
	})
	calls := 0
	p.handle = func(context.Context, *jit.JITAccessRequest, approval.Decision) (bool, error) {
		calls++
		return true, nil
	}
	// Another request is keeping the bot active. This prompt is only in the API server.
	keys := map[string]client.ObjectKey{}
	s := &botState{namespace: key.Namespace, offset: 9}
	require.NoError(t, p.pollBot(t.Context(), b, keys, s))
	require.Equal(t, 1, calls)
	require.EqualValues(t, 10, s.offset)
}

func TestBrokenRequestDoesNotBlockBatch(t *testing.T) {
	p, b, key := fixture(t)
	var q jit.JITAccessRequest
	require.NoError(t, p.apiReader.Get(t.Context(), key, &q))
	q.Name, q.UID, q.ResourceVersion = "broken", "broken", ""
	q.Spec.Approval.ApprovalGatewayRef.Name = "missing"
	require.NoError(t, p.cache.(client.Client).Create(t.Context(), &q))
	keys := map[string]client.ObjectKey{"uid": key, "broken": client.ObjectKeyFromObject(&q)}
	const bad = `{"update_id":8,"callback_query":{"id":"bad","message":{"message_id":5,"chat":{"id":-1}},"data":"broken:once","from":{"id":44}}}`
	answers := 0
	b.http.Transport = transport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/getUpdates") {
			return reply("[" + bad + "," + goodUpdate + "]")
		}
		answers++
		return reply("true")
	})
	calls := 0
	p.handle = func(context.Context, *jit.JITAccessRequest, approval.Decision) (bool, error) {
		calls++
		return true, nil
	}
	s := &botState{namespace: key.Namespace, offset: 8}
	for range maxAttempts {
		_ = p.pollBot(t.Context(), b, keys, s)
		require.Equal(t, 1, calls, "healthy callback should run immediately and only once")
		if s.offset == 10 {
			break
		}
	}
	require.EqualValues(t, 10, s.offset)
	require.Equal(t, 2, answers)
}

func TestClickBeforeReceiptWrite(t *testing.T) {
	p, b, key := fixture(t)
	var q jit.JITAccessRequest
	c := p.cache.(client.Client)
	require.NoError(t, c.Get(t.Context(), key, &q))
	msg := q.Status.Prompt
	q.Status.Prompt = nil
	require.NoError(t, c.Status().Update(t.Context(), &q))
	require.NotEmpty(t, pendingPrompt(&q))
	b.http.Transport = transport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/getUpdates") {
			return reply("[" + goodUpdate + "]")
		}
		return reply("true")
	})
	calls := 0
	p.handle = func(context.Context, *jit.JITAccessRequest, approval.Decision) (bool, error) {
		calls++
		return true, nil
	}
	s := &botState{namespace: key.Namespace, offset: 9}
	keys := map[string]client.ObjectKey{"uid": key}
	require.ErrorIs(t, p.pollBot(t.Context(), b, keys, s), errNotReady)
	require.EqualValues(t, 9, s.offset)
	q.Status.Prompt = msg
	require.NoError(t, c.Status().Update(t.Context(), &q))
	require.NoError(t, p.pollBot(t.Context(), b, keys, s))
	require.Equal(t, 1, calls)
	require.EqualValues(t, 10, s.offset)
}

func TestDispatchRechecksProviderAndCredentials(t *testing.T) {
	p, b, key := fixture(t)
	c := p.cache.(client.Client)
	cb := callback{Data: "uid:once"}
	cb.From.ID, cb.Message.Chat.ID, cb.Message.ID = 44, -1, 5
	p.handle = func(context.Context, *jit.JITAccessRequest, approval.Decision) (bool, error) {
		t.Fatal("accepted a callback from a stale provider")
		return false, nil
	}
	var q jit.JITAccessRequest
	require.NoError(t, c.Get(t.Context(), key, &q))
	q.Status.Prompt.Provider = "other"
	require.NoError(t, c.Status().Update(t.Context(), &q))
	require.Empty(t, pendingPrompt(&q))
	ok, err := p.dispatch(t.Context(), key, b, cb)
	require.False(t, ok)
	require.ErrorIs(t, err, errNotReady, "a replacement prompt may still be in flight")

	q.Status.Prompt.Provider = "telegram"
	require.NoError(t, c.Status().Update(t.Context(), &q))
	var secret corev1.Secret
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: key.Namespace, Name: "bot"}, &secret))
	secret.Data["custom"] = []byte("123:rotated-token")
	require.NoError(t, c.Update(t.Context(), &secret))
	ok, err = p.dispatch(t.Context(), key, b, cb)
	require.NoError(t, err)
	require.False(t, ok)

	var gateway jit.JITApprovalGateway
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: key.Namespace, Name: "telegram"}, &gateway))
	gateway.Spec.Telegram = nil
	require.NoError(t, c.Update(t.Context(), &gateway))
	ok, err = p.dispatch(t.Context(), key, b, cb)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestPollingCredentialsRefreshAndRotation(t *testing.T) {
	p, _, key := fixture(t)
	c := p.cache.(client.WithWatch)
	var gets int
	p.apiReader = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		gets++
		return c.Get(ctx, key, obj, opts...)
	}})
	rotated := make(chan event.GenericEvent, 1)
	p.rotated = rotated
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	http.DefaultTransport = transport(func(*http.Request) (*http.Response, error) { return reply("[]") })
	poll := func() {
		require.NoError(t, p.pollOnce(t.Context()))
		p.workers.Wait()
	}
	poll()
	poll()
	require.Equal(t, 1, gets, "polling should only read one Secret, not a live gateway/Secret pair per tick")
	var secret corev1.Secret
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: key.Namespace, Name: "bot"}, &secret))
	secret.Data["custom"] = []byte("456:new-token")
	require.NoError(t, c.Update(t.Context(), &secret))
	gw := client.ObjectKey{Namespace: key.Namespace, Name: "telegram"}
	entry := p.gateways[gw]
	entry.refreshAt = time.Time{}
	p.gateways[gw] = entry
	poll()
	require.Equal(t, 2, gets)
	require.Len(t, rotated, 1)
	require.Equal(t, key, client.ObjectKeyFromObject((<-rotated).Object))
	require.NotNil(t, p.bots[456])
	require.Nil(t, p.bots[123])
}

func TestLongPollLifecycle(t *testing.T) {
	p, _, key := fixture(t)
	c := p.cache.(client.Client)
	var q jit.JITAccessRequest
	require.NoError(t, c.Get(t.Context(), key, &q))
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	started := make(chan int, 1)
	stopped := make(chan struct{}, 1)
	http.DefaultTransport = transport(func(req *http.Request) (*http.Response, error) {
		var payload struct{ Timeout int }
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			return nil, err
		}
		started <- payload.Timeout
		<-req.Context().Done()
		stopped <- struct{}{}
		return nil, req.Context().Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- p.Start(ctx) }()
	defer func() { cancel(); require.NoError(t, <-done) }()
	select {
	case timeout := <-started:
		require.Equal(t, 30, timeout)
	case <-time.After(time.Second):
		t.Fatal("no initial long poll")
	}
	q.Status.Decision = "Denied"
	require.NoError(t, c.Status().Update(ctx, &q))
	p.signal()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("poll not canceled after final decision")
	}
}

func TestIndependentBotsPollConcurrently(t *testing.T) {
	p, _, key := fixture(t)
	c := p.cache.(client.Client)
	var q jit.JITAccessRequest
	require.NoError(t, c.Get(t.Context(), key, &q))
	q.Name, q.UID, q.ResourceVersion = "other", "other", ""
	q.Spec.Approval.ApprovalGatewayRef.Name = "other"
	q.Status.Prompt.AccountID = "456"
	require.NoError(t, c.Create(t.Context(), &q))
	var g jit.JITApprovalGateway
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: key.Namespace, Name: "telegram"}, &g))
	g.Name, g.UID, g.ResourceVersion = "other", "", ""
	g.Spec.Telegram.BotTokenSecretRef.Name = "other"
	require.NoError(t, c.Create(t.Context(), &g))
	require.NoError(t, c.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: "other"}, Data: map[string][]byte{"custom": []byte("456:second")}}))

	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	var started atomic.Int32
	both := make(chan struct{})
	var timedOut atomic.Bool
	http.DefaultTransport = transport(func(req *http.Request) (*http.Response, error) {
		if started.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(time.Second):
			timedOut.Store(true)
		case <-req.Context().Done():
			return nil, errors.New("cancelled")
		}
		return reply("[]")
	})
	require.NoError(t, p.pollOnce(t.Context()))
	p.workers.Wait()
	require.EqualValues(t, 2, started.Load())
	require.False(t, timedOut.Load(), "the first bot blocked the second")
}
