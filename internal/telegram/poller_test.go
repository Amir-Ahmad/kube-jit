package telegram

import (
	"context"
	"errors"
	"net/http"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
	"github.com/Amir-Ahmad/kube-jit/internal/approval"
)

func fixture(t *testing.T) (*poller, *Bot, client.ObjectKey) {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := jit.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	q := &jit.JITAccessRequest{ObjectMeta: metav1.ObjectMeta{Namespace: "proxy", Name: "request", UID: "uid"}}
	q.Spec.Approval.ApprovalGatewayRef = &jit.NameRef{Name: "telegram"}
	q.Status.Prompt = &jit.PromptReceipt{Provider: "telegram", AccountID: "123", DestinationID: "-1", MessageID: "5"}
	g := &jit.JITApprovalGateway{ObjectMeta: metav1.ObjectMeta{Namespace: q.Namespace, Name: "telegram"}}
	g.Spec.Telegram = &jit.Telegram{
		ChatID:            -1,
		ApproverIDs:       []int64{44},
		BotTokenSecretRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "bot"}, Key: "custom"},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: q.Namespace, Name: "bot"},
		Data:       map[string][]byte{"custom": []byte(token)},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(q).WithIndex(q, pendingIndex, pendingPrompt).WithObjects(q, g, secret).Build()
	b, err := NewBot(t.Context(), c, g)
	if err != nil {
		t.Fatal(err)
	}
	return newPoller(c, c, nil, nil), b, client.ObjectKeyFromObject(q)
}

func (p *poller) pollBot(ctx context.Context, b *Bot, keys map[string]client.ObjectKey, s *botState) error {
	updates, err := b.updates(ctx, s.offset)
	if err != nil {
		return err
	}
	return p.process(ctx, b, keys, s, updates)
}

func TestDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, data, want    string
		user, chat, message int64
	}{
		{"once", "uid:once", "ApprovedOnce", 44, -1, 5},
		{"deny", "uid:deny", "Denied", 44, -1, 5},
		{"unknown approver", "uid:once", "", 42, -1, 5},
		{"other chat", "uid:once", "", 44, -2, 5},
		{"other prompt", "uid:once", "", 44, -1, 6},
		{"recreated request", "other:once", "", 44, -1, 5},
		{"invalid action", "uid:approve", "", 44, -1, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, b, key := fixture(t)
			var got approval.Decision
			p.handle = func(_ context.Context, _ *jit.JITAccessRequest, d approval.Decision) (bool, error) {
				got = d
				return true, nil
			}
			cb := callback{Data: tc.data}
			cb.From.ID, cb.Message.Chat.ID, cb.Message.ID = tc.user, tc.chat, tc.message
			ok, err := p.dispatch(t.Context(), key, b, cb)
			if err != nil || ok != (tc.want != "") || got.Action != tc.want {
				t.Fatalf("accepted=%v decision=%+v err=%v", ok, got, err)
			}
		})
	}
}

func TestRetryUntilDecisionRecorded(t *testing.T) {
	p, b, key := fixture(t)
	keys := map[string]client.ObjectKey{"uid": key}
	var answered int
	b.http.Transport = transport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/bot" + token + "/getUpdates":
			return reply(`[{"update_id":8,"callback_query":{"id":"query","message":{"message_id":5,"chat":{"id":-1}},"data":"uid:15","from":{"id":44}}}]`)
		case "/bot" + token + "/answerCallbackQuery":
			answered++
			return reply(`true`)
		default:
			t.Fatal("unexpected API call")
			return nil, nil
		}
	})
	conflict := errors.New("conflict")
	p.handle = func(context.Context, *jit.JITAccessRequest, approval.Decision) (bool, error) { return false, conflict }
	s := &botState{offset: 8, namespace: key.Namespace}
	err := p.pollBot(t.Context(), b, keys, s)
	if !errors.Is(err, conflict) || s.offset != 8 || answered != 0 {
		t.Fatalf("offset=%d answered=%d err=%v", s.offset, answered, err)
	}
	p.handle = func(_ context.Context, q *jit.JITAccessRequest, d approval.Decision) (bool, error) {
		if q.UID != "uid" || d != (approval.Decision{Action: "ApprovedTimed", ApproverID: "telegram:44", Minutes: 15}) {
			t.Fatalf("unexpected decision: %+v", d)
		}
		return true, nil
	}
	err = p.pollBot(t.Context(), b, keys, s)
	if err != nil || s.offset != 9 || answered != 1 {
		t.Fatalf("offset=%d answered=%d err=%v", s.offset, answered, err)
	}
}
