// Command telegram-mock implements the subset of the Telegram Bot API used by kind tests.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"
)

type prompt struct {
	Chat   int64 `json:"chat_id"`
	Markup struct {
		Rows [][]struct {
			Data string `json:"callback_data"`
		} `json:"inline_keyboard"`
	} `json:"reply_markup"`
}

type update struct {
	ID       int `json:"update_id"`
	Callback any `json:"callback_query"`
}

type bot struct {
	changed  chan struct{}
	prompts  []prompt
	queue    []update
	next     int
	answers  map[string]string
	failNext bool
	failures int
}

func main() {
	var mu sync.Mutex
	bots := map[string]*bot{}
	http.HandleFunc("/{bot}/{method}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		key := r.PathValue("bot")
		b := bots[key]
		if b == nil {
			b = &bot{changed: make(chan struct{}), answers: map[string]string{}}
			bots[key] = b
		}
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		dec := json.NewDecoder(r.Body)
		var result any = true
		switch r.PathValue("method") {
		case "sendMessage":
			if b.failNext {
				b.failNext = false
				b.failures++
				w.WriteHeader(503)
				return
			}
			var p prompt
			if dec.Decode(&p) != nil {
				w.WriteHeader(400)
				return
			}
			b.prompts = append(b.prompts, p)
			result = map[string]any{"message_id": len(b.prompts), "chat": map[string]int64{"id": p.Chat}}
		case "getUpdates":
			var in struct{ Offset, Timeout int }
			if dec.Decode(&in) != nil {
				w.WriteHeader(400)
				return
			}
			b.queue = slices.DeleteFunc(b.queue, func(u update) bool { return u.ID < in.Offset })
			if len(b.queue) == 0 && in.Timeout > 0 {
				changed := b.changed
				mu.Unlock()
				select {
				case <-changed:
				case <-r.Context().Done():
				case <-time.After(time.Duration(in.Timeout) * time.Second):
				}
				mu.Lock()
			}
			result = b.queue
		case "answerCallbackQuery":
			var a struct {
				ID   string `json:"callback_query_id"`
				Text string `json:"text"`
			}
			if dec.Decode(&a) != nil {
				w.WriteHeader(400)
				return
			}
			b.answers[a.ID] = a.Text
		case "editMessageReplyMarkup":
			var edit struct {
				ID int `json:"message_id"`
			}
			if dec.Decode(&edit) != nil || edit.ID < 1 || edit.ID > len(b.prompts) {
				w.WriteHeader(400)
				return
			}
			b.prompts[edit.ID-1].Markup.Rows = nil
		case "fail-next":
			b.failNext = true
		case "state":
			enc.Encode(map[string]any{"sent": len(b.prompts), "answers": b.answers, "failures": b.failures})
			return
		case "reset":
			close(b.changed)
			delete(bots, key)
		case "click":
			// Queue all clicks in a single poll, using only buttons actually sent by the controller.
			var clicks []struct {
				ID, Data string
				Message  int
				User     int64
			}
			if dec.Decode(&clicks) != nil {
				w.WriteHeader(400)
				return
			}
			for _, c := range clicks {
				if c.Message < 1 || c.Message > len(b.prompts) {
					w.WriteHeader(404)
					return
				}
				p := b.prompts[c.Message-1]
				found := false
				for _, row := range p.Markup.Rows {
					for _, button := range row {
						if button.Data == c.Data {
							found = true
						}
					}
				}
				if !found {
					http.Error(w, "button not found on message "+strconv.Itoa(c.Message), 400)
					return
				}
				b.next++
				b.queue = append(b.queue, update{b.next, map[string]any{"id": c.ID, "data": c.Data, "from": map[string]int64{"id": c.User}, "message": map[string]any{"message_id": c.Message, "chat": map[string]int64{"id": p.Chat}}}})
			}
			close(b.changed)
			b.changed = make(chan struct{})
		default:
			http.Error(w, fmt.Sprintf("unknown method %s", r.PathValue("method")), 404)
			return
		}
		enc.Encode(map[string]any{"ok": true, "result": result})
	})
	log.Fatal(http.ListenAndServe(":8080", nil))
}
