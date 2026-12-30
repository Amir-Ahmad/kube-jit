package telegram

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

const token = "123:test-token"

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func reply(result string) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":` + result + `}`))}, nil
}

func TestSend(t *testing.T) {
	b, err := newBot(jit.Telegram{ChatID: -1}, token)
	if err != nil {
		t.Fatal(err)
	}
	b.http.Transport = transport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/bot"+token+"/sendMessage" {
			t.Fatal("unexpected Telegram method")
		}
		var body struct {
			Text      string `json:"text"`
			ParseMode string `json:"parse_mode"`
			Markup    struct {
				Rows [][]button `json:"inline_keyboard"`
			} `json:"reply_markup"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		require.Equal(t, "HTML", body.ParseMode)
		require.True(t, strings.HasPrefix(body.Text, "🗑️ <b>DELETE</b> <code>pods/demo</code>\nNamespace: <code>work</code>"))
		require.Contains(t, body.Text, "<b>Run as:</b> <code>jit/edit</code>")
		require.NotContains(t, body.Text, "SHA256")
		require.Contains(t, body.Text, `⏳ Expires <tg-time unix="1700000000" format="r">at 22:13:20 UTC</tg-time>`)
		require.Len(t, body.Markup.Rows, 2)
		require.Contains(t, body.Markup.Rows[1][0].Text, "Approve entire policy · 15 min")
		require.Equal(t, "uid:15", body.Markup.Rows[1][0].Data)
		return reply(`{"message_id":5,"chat":{"id":-1}}`)
	})
	q := &jit.JITAccessRequest{}
	q.UID = "uid"
	q.Spec.ExpiresAt.Time = time.Unix(1700000000, 0)
	q.Spec.ExecutionServiceAccount = jit.ServiceAccount{Namespace: "jit", Name: "edit"}
	q.Spec.Method = "DELETE"
	q.Spec.Verb = "delete"
	q.Spec.RequestSHA256 = strings.Repeat("a", 64)
	q.Spec.Path = "/api/v1/namespaces/work/pods/demo"
	q.Spec.Approval.AllowedMinutes = []int32{15}
	msg, err := b.Send(t.Context(), q)
	if err != nil || !b.Matches(msg) || *msg != (jit.PromptReceipt{Provider: "telegram", AccountID: "123", DestinationID: "-1", MessageID: "5"}) {
		t.Fatalf("message=%+v err=%v", msg, err)
	}
}

func TestPromptText(t *testing.T) {
	q := &jit.JITAccessRequest{}
	q.Spec.Method = "PATCH"
	q.Spec.Verb = "patch"
	q.Spec.Path = "/apis/apps/v1/namespaces/work/deployments/demo/scale"
	text := promptText(q)
	require.Contains(t, text, "<code>deployments.apps/demo/scale</code>")
	require.NotContains(t, text, "Timed approval")

	q.Spec.Preview = &jit.RequestPreview{Format: "diff", Content: `~ metadata.annotations["example.org/owner"]: "<b>&"
~ spec.containers[0].image: "old" → "new"`}
	text = promptText(q)
	require.Contains(t, text, `~ metadata.annotations[&#34;example.org/owner&#34;]: &#34;&lt;b&gt;&amp;&#34;`)
	require.Contains(t, text, `~ spec.containers[0].image: &#34;old&#34; → &#34;new&#34;`)

	q.Spec.Path = "/other/<b>&\nFake"
	text = promptText(q)
	require.Contains(t, text, `<code>/other/&lt;b&gt;&amp;\nFake</code>`)
	require.NotContains(t, text, q.Spec.Path)
}

func TestExecPrompt(t *testing.T) {
	q := &jit.JITAccessRequest{}
	q.Spec.Method, q.Spec.Verb, q.Spec.Path = "GET", "exec", "/api/v1/namespaces/work/pods/demo/exec"
	q.Spec.Preview = &jit.RequestPreview{Format: "text", Content: "Container: \"app\"\nCommand: [\"echo\" \"<b>&\"]"}
	text := promptText(q)
	require.Contains(t, text, "<b>EXEC</b> <code>pods/demo/exec</code>")
	require.Contains(t, text, `Container: &#34;app&#34;`)
	require.Contains(t, text, `Command: [&#34;echo&#34; &#34;&lt;b&gt;&amp;&#34;]`)
}

func TestPromptPreviewBudget(t *testing.T) {
	q := &jit.JITAccessRequest{}
	q.Spec.Method, q.Spec.Verb, q.Spec.Path = "PATCH", "patch", "/api/v1/namespaces/work/pods/demo"
	q.Spec.Preview = &jit.RequestPreview{Format: "diff", Content: strings.Repeat("+ metadata.annotations.key: \"a&b\"\n", 150)}
	text := promptText(q)
	require.LessOrEqual(t, len(text), 4096)
	require.Contains(t, text, "a&amp;b&#34;\n… preview truncated</code></pre>")
	require.Contains(t, text, "⏳ Expires")
	require.Equal(t, 150, strings.Count(q.Spec.Preview.Content, "\n"))
	q.Spec.Preview = &jit.RequestPreview{Format: "yaml", Content: "kind: Pod", Truncated: true}
	require.Contains(t, promptText(q), "<code class=\"language-yaml\">kind: Pod\n… preview truncated</code>")
}

func TestDisableOnlyOwnPrompt(t *testing.T) {
	b, err := newBot(jit.Telegram{ChatID: -1}, token)
	require.NoError(t, err)
	calls := 0
	b.http.Transport = transport(func(req *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, "/bot"+token+"/editMessageReplyMarkup", req.URL.Path)
		data, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.JSONEq(t, `{"chat_id":-1,"message_id":5,"reply_markup":{"inline_keyboard":[]}}`, string(data))
		return reply(`true`)
	})
	msg := b.receipt(5)
	msg.Provider = "other"
	require.False(t, b.Matches(&msg))
	require.Error(t, b.Disable(t.Context(), &msg))
	require.Zero(t, calls)
	msg.Provider = "telegram"
	require.NoError(t, b.Disable(t.Context(), &msg))
	require.Equal(t, 1, calls)
}

func TestTransportErrorRedactsToken(t *testing.T) {
	b, err := newBot(jit.Telegram{ChatID: -1}, token)
	if err != nil {
		t.Fatal(err)
	}
	b.http.Transport = transport(func(req *http.Request) (*http.Response, error) { return nil, errors.New(req.URL.String()) })
	if _, err := b.updates(t.Context(), 0); err == nil || strings.Contains(err.Error(), token) {
		t.Fatal("expected sanitized error")
	}
}
