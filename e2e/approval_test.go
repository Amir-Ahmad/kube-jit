package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

// Use the API server's Service proxy so the mock needn't expose a host port.
type mockBot struct {
	api            rest.Interface
	account, token string
}

type mockState struct {
	Sent, Failures int
	Answers        map[string]string
}

func newMockBot(t *testing.T) mockBot {
	api, err := kubernetes.NewForConfig(kindConfig(t))
	require.NoError(t, err)
	deployment, err := api.AppsV1().Deployments("kube-jit").Get(t.Context(), "kube-jit", metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(deployment.Spec.Template.Spec.Containers[0].Image, "kube-jit-e2e:"), "run mise run e2e to deploy the mock-enabled controller")
	id := strconv.FormatInt(time.Now().UnixNano(), 10)
	b := mockBot{api.CoreV1().RESTClient(), id, id + ":test"}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := b.post(ctx, "reset", nil)
		assert.NoError(t, err)
	})
	return b
}

func (b mockBot) post(ctx context.Context, method string, body any) ([]byte, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return b.api.Post().Namespace("kube-jit").Resource("services").Name("telegram-mock:8080").SubResource("proxy").Suffix("bot"+b.token, method).Body(data).DoRaw(ctx)
}

func (b mockBot) state(t *testing.T) mockState {
	t.Helper()
	data, err := b.post(t.Context(), "state", nil)
	require.NoError(t, err)
	var s mockState
	require.NoError(t, json.Unmarshal(data, &s))
	return s
}

type click struct {
	ID, Data string
	Message  int
	User     int64
}

func (b mockBot) click(t *testing.T, q *jit.JITAccessRequest, actions ...click) {
	t.Helper()
	id, err := strconv.Atoi(q.Status.Prompt.MessageID)
	require.NoError(t, err)
	for i := range actions {
		actions[i].Message = id
		actions[i].Data = string(q.UID) + ":" + actions[i].Data
	}
	_, err = b.post(t.Context(), "click", actions)
	require.NoError(t, err)
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		data, err := b.post(t.Context(), "state", nil)
		require.NoError(check, err)
		var s mockState
		require.NoError(check, json.Unmarshal(data, &s))
		for _, a := range actions {
			assert.Contains(check, s.Answers, a.ID)
		}
	}, 30*time.Second, 250*time.Millisecond)
}

type approvalFlow struct {
	client.Client
	bot     mockBot
	secret  *corev1.Secret
	gateway *jit.JITApprovalGateway
	q       *jit.JITAccessRequest
}

func newGateway(t *testing.T, c client.Client, b mockBot) (*corev1.Secret, *jit.JITApprovalGateway) {
	t.Helper()
	meta := metav1.ObjectMeta{Namespace: "kube-jit", GenerateName: "e2e-"}
	secret := &corev1.Secret{ObjectMeta: meta, Data: map[string][]byte{"token": []byte(b.token)}}
	createForTest(t, c, secret)
	g := &jit.JITApprovalGateway{ObjectMeta: meta, Spec: jit.GatewaySpec{Telegram: &jit.Telegram{
		BotTokenSecretRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: secret.Name}, Key: "token"}, ChatID: -1, ApproverIDs: []int64{44},
	}}}
	createForTest(t, c, g)
	return secret, g
}

func startFlow(t *testing.T, b mockBot) *approvalFlow {
	t.Helper()
	c := kindClient(t)
	secret, g := newGateway(t, c, b)
	q := newRequest(time.Now().Add(3 * time.Minute))
	q.Spec.Approval.ApprovalGatewayRef.Name = g.Name
	q.Spec.Approval.AllowedMinutes = []int32{15}
	bindPolicy(t, c, q)
	submit(t, c, q)
	return &approvalFlow{c, b, secret, g, q}
}

func (f *approvalFlow) refresh(t *testing.T) {
	t.Helper()
	require.NoError(t, f.Get(t.Context(), client.ObjectKeyFromObject(f.q), f.q))
}

func (f *approvalFlow) waitPrompt(t *testing.T, timeout time.Duration) {
	t.Helper()
	key := client.ObjectKeyFromObject(f.q)
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		require.NoError(check, f.Get(t.Context(), key, f.q))
		assert.Empty(check, f.q.Status.Decision)
		p := f.q.Status.Prompt
		require.NotNil(check, p)
		assert.Equal(check, "telegram", p.Provider)
		assert.Equal(check, f.bot.account, p.AccountID)
		assert.Equal(check, fmt.Sprint(f.gateway.Spec.Telegram.ChatID), p.DestinationID)
	}, timeout, 250*time.Millisecond)
}

func TestTelegramApproval(t *testing.T) {
	for _, tc := range []struct{ button, decision string }{{"once", "ApprovedOnce"}, {"15", "ApprovedTimed"}, {"deny", "Denied"}} {
		t.Run(tc.decision, func(t *testing.T) {
			b := newMockBot(t)
			f := startFlow(t, b)
			f.waitPrompt(t, 45*time.Second)
			if tc.button == "once" {
				b.click(t, f.q, click{ID: "unauthorized", Data: "once", User: 99})
				f.refresh(t)
				require.Empty(t, f.q.Status.Decision)
				require.Empty(t, f.q.Status.ApproverID)
			}
			// Deliver duplicate and conflicting clicks before polling stops for this bot.
			other := "deny"
			if tc.button == "deny" {
				other = "once"
			}
			b.click(t, f.q,
				click{ID: "valid", Data: tc.button, User: 44},
				click{ID: "duplicate", Data: tc.button, User: 44},
				click{ID: "conflict", Data: other, User: 44})
			f.refresh(t)
			s := f.q.Status
			require.Equal(t, tc.decision, s.Decision)
			require.Equal(t, "telegram:44", s.ApproverID)
			require.NotNil(t, s.DecidedAt)
			if tc.button == "15" {
				require.NotNil(t, s.ValidUntil)
				require.Equal(t, 15*time.Minute, s.ValidUntil.Sub(s.DecidedAt.Time))
			} else {
				require.Nil(t, s.ValidUntil)
			}
			state := b.state(t)
			require.Equal(t, 1, state.Sent)
			require.Equal(t, "Decision recorded.", state.Answers["valid"])
			require.Contains(t, state.Answers["duplicate"], "no longer pending")
			require.Contains(t, state.Answers["conflict"], "no longer pending")
		})
	}
}

func TestGatewayAndSecretRotation(t *testing.T) {
	f := startFlow(t, newMockBot(t))
	f.waitPrompt(t, 45*time.Second)
	f.gateway.Spec.Telegram.ChatID = -2
	require.NoError(t, f.Update(t.Context(), f.gateway))
	f.waitPrompt(t, 10*time.Second)
	require.Equal(t, 2, f.bot.state(t).Sent)
	f.bot = newMockBot(t)
	f.secret.Data["token"] = []byte(f.bot.token)
	require.NoError(t, f.Update(t.Context(), f.secret))
	f.waitPrompt(t, 45*time.Second)
	f.bot.click(t, f.q, click{ID: "rotated", Data: "once", User: 44})
	f.refresh(t)
	require.Equal(t, "ApprovedOnce", f.q.Status.Decision)
}

func TestDeliveryRecoveryAndLeaderFailover(t *testing.T) {
	b := newMockBot(t)
	_, err := b.post(t.Context(), "fail-next", nil)
	require.NoError(t, err)
	f := startFlow(t, b)
	f.waitPrompt(t, time.Minute)
	require.Equal(t, 1, b.state(t).Failures)

	key := client.ObjectKey{Namespace: "kube-jit", Name: "kube-jit"}
	var lease coordinationv1.Lease
	require.NoError(t, f.Get(t.Context(), key, &lease))
	require.NotNil(t, lease.Spec.HolderIdentity)
	// controller-runtime identifies the lease holder as <hostname>_<uuid>.
	leader, _, _ := strings.Cut(*lease.Spec.HolderIdentity, "_")
	var pod corev1.Pod
	require.NoError(t, f.Get(t.Context(), client.ObjectKey{Namespace: key.Namespace, Name: leader}, &pod))
	require.NoError(t, f.Delete(t.Context(), &pod, client.Preconditions{UID: &pod.UID}))
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		var next coordinationv1.Lease
		require.NoError(check, f.Get(t.Context(), key, &next))
		require.NotNil(check, next.Spec.HolderIdentity)
		assert.NotEmpty(check, *next.Spec.HolderIdentity)
		assert.NotEqual(check, *lease.Spec.HolderIdentity, *next.Spec.HolderIdentity)
	}, time.Minute, 500*time.Millisecond)
	b.click(t, f.q, click{ID: "after-restart", Data: "once", User: 44})
	f.refresh(t)
	require.Equal(t, "ApprovedOnce", f.q.Status.Decision)
	require.Equal(t, 1, b.state(t).Sent)
}
