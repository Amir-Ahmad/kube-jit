package telegram

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

func TestPollerRecoversAndStopsWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, _, _ := fixture(t)
		require.True(t, p.NeedLeaderElection())
		calls := 0
		p.cache = interceptor.NewClient(p.cache.(client.WithWatch), interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			calls++
			if calls == 1 {
				return errors.New("cache unavailable")
			}
			return c.List(ctx, list, opts...)
		}})
		old := http.DefaultTransport
		defer func() { http.DefaultTransport = old }()
		started, stopped := make(chan struct{}), make(chan struct{})
		http.DefaultTransport = transport(func(req *http.Request) (*http.Response, error) {
			close(started)
			<-req.Context().Done()
			close(stopped)
			return nil, req.Context().Err()
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- p.Start(ctx) }()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("no retry after failed list")
		}
		cancel()
		require.NoError(t, <-done)
		require.Equal(t, 2, calls)
		select {
		case <-stopped:
		default:
			t.Fatal("poller exited before its request stopped")
		}
	})
}

func TestInvalidBotCredentials(t *testing.T) {
	for _, token := range []string{"", "0:token", "123:secret/other", "999999999999999999999:overflow"} {
		_, err := newBot(jit.Telegram{}, token)
		require.Error(t, err)
	}
	p, _, key := fixture(t)
	g := &jit.JITApprovalGateway{}
	_, err := NewBot(t.Context(), p.apiReader, g)
	require.Error(t, err)
	require.NoError(t, p.apiReader.Get(t.Context(), client.ObjectKey{Namespace: key.Namespace, Name: "telegram"}, g))
	g.DeletionTimestamp = &g.CreationTimestamp
	_, err = NewBot(t.Context(), p.apiReader, g)
	require.ErrorContains(t, err, "terminating")
}

func TestSendRejectsBadResponses(t *testing.T) {
	for name, result := range map[string]string{"wrong chat": `{"message_id":5,"chat":{"id":-2}}`, "invalid id": `{"message_id":0,"chat":{"id":-1}}`, "malformed": "{"} {
		t.Run(name, func(t *testing.T) {
			_, b, _ := fixture(t)
			b.http.Transport = transport(func(*http.Request) (*http.Response, error) { return reply(result) })
			receipt, err := b.Send(t.Context(), &jit.JITAccessRequest{})
			require.Error(t, err)
			require.Nil(t, receipt)
			require.NotContains(t, err.Error(), b.token)
		})
	}
}
