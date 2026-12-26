package telegram

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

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
			Text   string `json:"text"`
			Markup struct {
				Rows [][]button `json:"inline_keyboard"`
			} `json:"reply_markup"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(body.Text, "ENTIRE policy") || !strings.Contains(body.Text, "/pods/demo") || len(body.Markup.Rows) != 2 || body.Markup.Rows[1][0].Data != "uid:15" {
			t.Fatalf("bad prompt: %+v", body)
		}
		return reply(`{"message_id":5,"chat":{"id":-1}}`)
	})
	q := &jit.JITAccessRequest{}
	q.UID = "uid"
	q.Spec.Path = "/api/v1/namespaces/work/pods/demo"
	q.Spec.Approval.AllowedMinutes = []int32{15}
	msg, err := b.Send(t.Context(), q)
	if err != nil || !b.Matches(msg) || msg.MessageID != 5 {
		t.Fatalf("message=%+v err=%v", msg, err)
	}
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
