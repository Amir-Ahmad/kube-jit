package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

// Bot is a Telegram client configured for a single approval gateway.
type Bot struct {
	config jit.Telegram
	id     int64
	token  string
	http   *http.Client
}

var tokenFormat = regexp.MustCompile(`^([1-9][0-9]*):[a-zA-Z0-9_-]+$`)

func gatewayKey(q *jit.JITAccessRequest) client.ObjectKey {
	return client.ObjectKey{Namespace: q.Namespace, Name: q.Spec.Approval.ApprovalGatewayRef.Name}
}

// ForRequest resolves the gateway and its Secret directly for delivery and authorization.
func ForRequest(ctx context.Context, reader client.Reader, q *jit.JITAccessRequest) (*Bot, error) {
	if q.Spec.Approval.ApprovalGatewayRef == nil {
		return nil, errors.New("missing approval gateway reference")
	}
	var gateway jit.JITApprovalGateway
	if err := reader.Get(ctx, gatewayKey(q), &gateway); err != nil {
		return nil, err
	}
	return loadBot(ctx, reader, &gateway)
}

func loadBot(ctx context.Context, reader client.Reader, gateway *jit.JITApprovalGateway) (*Bot, error) {
	config := gateway.Spec.Telegram
	ref := config.BotTokenSecretRef
	var secret corev1.Secret
	if err := reader.Get(ctx, client.ObjectKey{Namespace: gateway.Namespace, Name: ref.Name}, &secret); err != nil {
		return nil, err
	}
	if gateway.DeletionTimestamp != nil || secret.DeletionTimestamp != nil {
		return nil, errors.New("gateway or Secret is terminating")
	}
	return newBot(config, string(secret.Data[ref.Key]))
}

func newBot(t jit.Telegram, token string) (*Bot, error) {
	match := tokenFormat.FindStringSubmatch(token)
	if match == nil {
		return nil, errors.New("invalid or missing Telegram bot token")
	}
	id, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return nil, errors.New("invalid Telegram bot ID")
	}
	return &Bot{config: t, id: id, token: token, http: &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// Matches reports whether a persisted prompt belongs to the current bot and chat.
func (b *Bot) Matches(msg *jit.TelegramMessage) bool {
	return msg != nil && msg.BotID == b.id && msg.ChatID == b.config.ChatID
}

// Telegram puts the credential in the URL. Never return transport errors or response bodies.
func (b *Bot) call(ctx context.Context, method string, payload, result any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.telegram.org/bot"+b.token+"/"+method, bytes.NewReader(data))
	if err != nil {
		return errors.New("invalid Telegram request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.http.Do(req)
	if err != nil {
		return fmt.Errorf("Telegram %s failed", method)
	}
	defer resp.Body.Close()
	envelope := struct {
		OK     bool `json:"ok"`
		Result any  `json:"result"`
	}{Result: result}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&envelope) != nil || !envelope.OK {
		return fmt.Errorf("Telegram %s failed (HTTP %d)", method, resp.StatusCode)
	}
	return nil
}

type button struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

type message struct {
	ID   int64 `json:"message_id"`
	Chat struct {
		ID int64 `json:"id"`
	} `json:"chat"`
}

type callback struct {
	ID   string `json:"id"`
	From struct {
		ID int64 `json:"id"`
	} `json:"from"`
	Message message `json:"message"`
	Data    string  `json:"data"`
}

func (cb callback) parts() (string, string) {
	uid, action, _ := strings.Cut(cb.Data, ":")
	return uid, action
}

type update struct {
	ID       int64    `json:"update_id"`
	Callback callback `json:"callback_query"`
}

// Send posts the approval prompt and returns its receipt for request status.
func (b *Bot) Send(ctx context.Context, q *jit.JITAccessRequest) (*jit.TelegramMessage, error) {
	s := q.Spec
	text := fmt.Sprintf("Kubernetes access request %s\nCaller: %s/%s\nPolicy: %s (generation %d)\nRun as: %s/%s\nOperation: %q %q %q\nRequest SHA256: %s\nDecide before: %s UTC\nApprove once authorizes only this exact request.",
		q.Name, s.Caller.Namespace, s.Caller.Name, s.PolicyRef.Name, s.PolicyRef.Generation, s.ExecutionServiceAccount.Namespace, s.ExecutionServiceAccount.Name,
		s.Verb, s.Method, s.Path, s.RequestSHA256, s.ExpiresAt.UTC().Format(time.DateTime))
	prefix := string(q.UID) + ":"
	rows := [][]button{{{"Approve once", prefix + "once"}, {"Deny", prefix + "deny"}}}
	if len(s.Approval.AllowedMinutes) > 0 {
		text += "\nTimed approval grants the ENTIRE policy: every operation allowed by the execution ServiceAccount's RBAC."
		for _, m := range s.Approval.AllowedMinutes {
			rows = append(rows, []button{{fmt.Sprintf("Approve entire policy for %d min", m), prefix + fmt.Sprint(m)}})
		}
	}
	var msg message
	err := b.call(ctx, "sendMessage", map[string]any{
		"chat_id": b.config.ChatID, "text": text, "reply_markup": map[string]any{"inline_keyboard": rows},
		"link_preview_options": map[string]bool{"is_disabled": true},
	}, &msg)
	if err != nil {
		return nil, err
	}
	if msg.ID <= 0 || msg.Chat.ID != b.config.ChatID {
		return nil, errors.New("invalid Telegram message receipt")
	}
	return &jit.TelegramMessage{BotID: b.id, ChatID: msg.Chat.ID, MessageID: msg.ID}, nil
}

// Disable removes the buttons on a known duplicate without deleting the audit text.
func (b *Bot) Disable(ctx context.Context, msg *jit.TelegramMessage) error {
	return b.call(ctx, "editMessageReplyMarkup", map[string]any{
		"chat_id": msg.ChatID, "message_id": msg.MessageID,
		"reply_markup": map[string]any{"inline_keyboard": [][]button{}},
	}, nil)
}

func (b *Bot) updates(ctx context.Context, offset int64) ([]update, error) {
	var updates []update
	err := b.call(ctx, "getUpdates", map[string]any{"offset": offset, "allowed_updates": []string{"callback_query"}}, &updates)
	return updates, err
}

func (b *Bot) answer(ctx context.Context, cb callback, text string) error {
	return b.call(ctx, "answerCallbackQuery", map[string]string{"callback_query_id": cb.ID, "text": text}, nil)
}
