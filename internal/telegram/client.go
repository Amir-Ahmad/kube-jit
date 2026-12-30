package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

const providerName = "telegram"
const longPoll = 30 * time.Second

// The kind test image overrides this at link time, never from gateway input.
var apiURL = "https://api.telegram.org"

// Bot is a Telegram client configured for a single approval gateway.
type Bot struct {
	config jit.Telegram
	id     int64
	token  string
	http   *http.Client
}

var tokenFormat = regexp.MustCompile(`^([1-9][0-9]*):[a-zA-Z0-9_-]+$`)

// NewBot resolves the gateway's credentials directly from its Secret.
func NewBot(ctx context.Context, reader client.Reader, gateway *jit.JITApprovalGateway) (*Bot, error) {
	config := gateway.Spec.Telegram
	if config == nil {
		return nil, errors.New("missing Telegram configuration")
	}
	ref := config.BotTokenSecretRef
	var secret corev1.Secret
	if err := reader.Get(ctx, client.ObjectKey{Namespace: gateway.Namespace, Name: ref.Name}, &secret); err != nil {
		return nil, err
	}
	if gateway.DeletionTimestamp != nil || secret.DeletionTimestamp != nil {
		return nil, errors.New("gateway or Secret is terminating")
	}
	return newBot(*config, string(secret.Data[ref.Key]))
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

func (b *Bot) receipt(id int64) jit.PromptReceipt {
	return jit.PromptReceipt{
		Provider:      providerName,
		AccountID:     strconv.FormatInt(b.id, 10),
		DestinationID: strconv.FormatInt(b.config.ChatID, 10),
		MessageID:     strconv.FormatInt(id, 10),
	}
}

func (b *Bot) messageID(msg *jit.PromptReceipt) (int64, bool) {
	if msg == nil {
		return 0, false
	}
	id, err := strconv.ParseInt(msg.MessageID, 10, 64)
	return id, err == nil && id > 0 && *msg == b.receipt(id)
}

// Matches reports whether a persisted prompt belongs to the current bot and chat.
func (b *Bot) Matches(msg *jit.PromptReceipt) bool {
	_, ok := b.messageID(msg)
	return ok
}

// Telegram puts the credential in the URL. Never return transport errors or response bodies.
func (b *Bot) call(ctx context.Context, method string, payload, result any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/bot"+b.token+"/"+method, bytes.NewReader(data))
	if err != nil {
		return errors.New("invalid Telegram request")
	}
	req.Header.Set("Content-Type", "application/json")
	httpClient := b.http
	if method == "getUpdates" {
		pollClient := *b.http
		pollClient.Timeout += longPoll
		httpClient = &pollClient
	}
	resp, err := httpClient.Do(req)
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

// Escape both Telegram HTML and control characters in request-derived text.
func promptValue(v string) string {
	quoted := strconv.Quote(v)
	return html.EscapeString(quoted[1 : len(quoted)-1])
}

func target(s jit.RequestSpec) string {
	resolver := request.RequestInfoFactory{APIPrefixes: sets.NewString("api", "apis"), GrouplessAPIPrefixes: sets.NewString("api")}
	info, err := resolver.NewRequestInfo(&http.Request{Method: s.Method, URL: &url.URL{Path: s.Path}})
	if err != nil || !info.IsResourceRequest || len(info.Parts) > 3 {
		return "<code>" + promptValue(s.Path) + "</code>"
	}
	resource := info.Resource
	if info.APIGroup != "" {
		resource += "." + info.APIGroup
	}
	if info.Name != "" {
		resource += "/" + info.Name
	}
	if info.Subresource != "" {
		resource += "/" + info.Subresource
	}
	result := "<code>" + promptValue(resource) + "</code>"
	if info.Namespace != "" && info.Resource != "namespaces" {
		result += "\nNamespace: <code>" + promptValue(info.Namespace) + "</code>"
	}
	return result
}

func promptText(q *jit.JITAccessRequest) string {
	s := q.Spec
	icon := "🔐"
	if s.Verb == "delete" || s.Verb == "deletecollection" {
		icon = "🗑️"
	}
	heading := fmt.Sprintf("%s <b>%s</b> %s", icon, promptValue(strings.ToUpper(s.Verb)), target(s))
	// Exec must show every argument. Telegram limits text after HTML parsing.
	if s.Verb == "exec" && s.Preview != nil {
		heading += "\n<code>" + html.EscapeString(s.Preview.Content) + "</code>"
		s.Preview = nil
	}
	details := fmt.Sprintf("\n\n<b>Caller:</b> <code>%s/%s</code>\n<b>Policy:</b> <code>%s</code>\n<b>Run as:</b> <code>%s/%s</code>\n\n⏳ Expires <tg-time unix=\"%d\" format=\"r\">at %s UTC</tg-time>",
		promptValue(s.Caller.Namespace), promptValue(s.Caller.Name),
		promptValue(s.PolicyRef.Name), promptValue(s.ExecutionServiceAccount.Namespace), promptValue(s.ExecutionServiceAccount.Name),
		s.ExpiresAt.Unix(), s.ExpiresAt.UTC().Format(time.TimeOnly))
	return heading + renderPreview(s.Preview, 4096-len(heading)-len(details)) + details
}

// Send posts the approval prompt and returns its receipt for request status.
func (b *Bot) Send(ctx context.Context, q *jit.JITAccessRequest) (*jit.PromptReceipt, error) {
	return b.sendPrompt(ctx, promptText(q), string(q.UID)+":", q.Spec.Approval.AllowedMinutes)
}

func (b *Bot) sendPrompt(ctx context.Context, text, prefix string, minutes []int32) (*jit.PromptReceipt, error) {
	rows := [][]button{{{"✅ Approve once", prefix + "once"}, {"❌ Deny", prefix + "deny"}}}
	for _, m := range minutes {
		rows = append(rows, []button{{fmt.Sprintf("⏱️ Approve entire policy · %d min", m), prefix + fmt.Sprint(m)}})
	}
	var msg message
	err := b.call(ctx, "sendMessage", map[string]any{
		"chat_id": b.config.ChatID, "text": text, "parse_mode": "HTML", "reply_markup": map[string]any{"inline_keyboard": rows},
		"link_preview_options": map[string]bool{"is_disabled": true},
	}, &msg)
	if err != nil {
		return nil, err
	}
	if msg.ID <= 0 || msg.Chat.ID != b.config.ChatID {
		return nil, errors.New("invalid Telegram message receipt")
	}
	receipt := b.receipt(msg.ID)
	return &receipt, nil
}

// Disable removes the buttons on a known duplicate without deleting the audit text.
func (b *Bot) Disable(ctx context.Context, msg *jit.PromptReceipt) error {
	id, ok := b.messageID(msg)
	if !ok {
		return errors.New("invalid Telegram message receipt")
	}
	return b.call(ctx, "editMessageReplyMarkup", map[string]any{
		"chat_id": b.config.ChatID, "message_id": id,
		"reply_markup": map[string]any{"inline_keyboard": [][]button{}},
	}, nil)
}

func (b *Bot) updates(ctx context.Context, offset int64) ([]update, error) {
	var updates []update
	err := b.call(ctx, "getUpdates", map[string]any{"offset": offset, "timeout": int(longPoll.Seconds()), "allowed_updates": []string{"callback_query"}}, &updates)
	return updates, err
}

func (b *Bot) answer(ctx context.Context, cb callback, text string) error {
	return b.call(ctx, "answerCallbackQuery", map[string]string{"callback_query_id": cb.ID, "text": text}, nil)
}
