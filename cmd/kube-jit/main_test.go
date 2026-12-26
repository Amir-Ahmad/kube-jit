package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
	"github.com/Amir-Ahmad/kube-jit/internal/telegram"
)

func TestInvalidStartup(t *testing.T) {
	require.ErrorContains(t, run(t.Context(), "proxy", -time.Second), "non-negative")
	require.ErrorContains(t, run(t.Context(), "", 0), "namespace")
}

func TestResolveProvider(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	g := &jit.JITApprovalGateway{ObjectMeta: metav1.ObjectMeta{Namespace: "proxy"}}
	_, err := resolveProvider(t.Context(), c, g)
	require.ErrorContains(t, err, "unsupported")
	g.Spec.Telegram = &jit.Telegram{BotTokenSecretRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "bot"}, Key: "token"}}
	_, err = resolveProvider(t.Context(), c, g)
	require.Error(t, err)
	require.NoError(t, c.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "bot", Namespace: "proxy"}, Data: map[string][]byte{"token": []byte("123:test")}}))
	provider, err := resolveProvider(t.Context(), c, g)
	require.NoError(t, err)
	require.IsType(t, &telegram.Bot{}, provider)
}
