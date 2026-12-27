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

func TestLoadConfig(t *testing.T) {
	t.Setenv("PROXY_NAMESPACE", "proxy")
	t.Setenv("REQUEST_RETENTION", "")
	t.Setenv("ENABLE_EDIT_PREVIEWS", "")
	c, err := loadConfig()
	require.NoError(t, err)
	require.Equal(t, config{Namespace: "proxy", Retention: 24 * time.Hour, EnableEditPreviews: true}, c)

	t.Setenv("ENABLE_EDIT_PREVIEWS", "false")
	c, err = loadConfig()
	require.NoError(t, err)
	require.False(t, c.EnableEditPreviews)

	t.Setenv("REQUEST_RETENTION", "1h")
	c, err = loadConfig()
	require.NoError(t, err)
	require.Equal(t, time.Hour, c.Retention)

	t.Setenv("REQUEST_RETENTION", "-1s")
	_, err = loadConfig()
	require.ErrorContains(t, err, "non-negative")
	t.Setenv("REQUEST_RETENTION", "invalid")
	_, err = loadConfig()
	require.ErrorContains(t, err, "invalid duration")

	t.Setenv("REQUEST_RETENTION", "0")
	c, err = loadConfig()
	require.NoError(t, err)
	require.Zero(t, c.Retention)

	t.Setenv("PROXY_NAMESPACE", "")
	_, err = loadConfig()
	require.ErrorContains(t, err, "PROXY_NAMESPACE")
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
