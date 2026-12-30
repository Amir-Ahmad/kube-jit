package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

const execURI = "/api/v1/namespaces/work/pods/demo/exec?command=ls&command=-la&container=app&stderr=true&stdout=true"

func execRequest(uri string) *http.Request {
	r := httptest.NewRequest("GET", uri, nil)
	r.Header.Set("Authorization", "Bearer caller-token")
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Sec-WebSocket-Version", "13")
	r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	r.Header.Set("Sec-WebSocket-Protocol", "v5.channel.k8s.io")
	return r
}

func TestExecRestrictions(t *testing.T) {
	f := setup(t, "Auto")
	f.sar.Allowed = false
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, execRequest(execURI))
	require.Equal(t, 403, w.Code)
	require.Equal(t, "exec", f.reviews[0].ResourceAttributes.Subresource)
	require.Zero(t, f.forwarded)
	for _, suffix := range []string{"&stdin=true", "&stdin=false&stdin=true", "&stdin=1", "&tty=true", "&container=b", "&watch=true", "&command=" + strings.Repeat("a", 1500)} {
		_, ok := operation(execRequest(execURI + suffix))
		require.False(t, ok, suffix)
	}
	for _, path := range []string{"attach", "exec/extra", "portforward", "log"} {
		_, ok := operation(execRequest(strings.Replace(execURI, "exec?", path+"?", 1)))
		require.False(t, ok, path)
	}
	r := execRequest(execURI)
	r.Header.Set("Upgrade", "SPDY/3.1")
	_, ok := operation(r)
	require.False(t, ok)
}

func TestExecPreviewDisabled(t *testing.T) {
	f := setup(t, "Manual")
	f.h.EnablePreviews = false
	f.decide = func(q *jit.JITAccessRequest) {
		require.Equal(t, "exec", q.Spec.Verb)
		require.Nil(t, q.Spec.Preview)
		q.Status.Decision = "Denied"
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, execRequest(execURI))
	require.Equal(t, 403, w.Code)
}

func TestExecApprovals(t *testing.T) {
	for _, decision := range []string{"ApprovedOnce", "ApprovedTimed"} {
		t.Run(decision, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setup(t, "Manual")
				f.h.EnablePreviews = true
				f.decide = func(q *jit.JITAccessRequest) {
					require.Equal(t, "exec", q.Spec.Verb)
					require.Equal(t, "Container: \"app\"\nCommand: [\"ls\" \"-la\"]", q.Spec.Preview.Content)
					time.Sleep(45 * time.Second)
					q.Status.Decision = decision
					if decision == "ApprovedTimed" {
						until := metav1.NewTime(time.Now().Add(5 * time.Minute))
						q.Status.ValidUntil = &until
					}
				}
				f.onForward = func(r *http.Request) {
					require.Equal(t, execURI, r.URL.RequestURI())
					start := time.Now()
					<-r.Context().Done()
					require.Equal(t, time.Minute, time.Since(start))
				}
				w := httptest.NewRecorder()
				f.h.ServeHTTP(w, execRequest(execURI))
				require.Equal(t, 202, w.Code)
				require.Len(t, f.reviews, 4)
				for i, verb := range []string{"create", "get", "create", "get"} {
					require.Equal(t, verb, f.reviews[i].ResourceAttributes.Verb)
				}
				f.onForward = nil
				f.decide = func(q *jit.JITAccessRequest) { q.Status.Decision = "Denied" }
				w = httptest.NewRecorder()
				f.h.ServeHTTP(w, execRequest(execURI+"&command=/tmp"))
				if decision == "ApprovedTimed" {
					require.Equal(t, 202, w.Code)
				} else {
					require.Equal(t, 403, w.Code)
				}
			})
		})
	}
}

func TestExecUpgrade(t *testing.T) {
	f := setup(t, "Auto")
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer proxy-token" || r.Header.Get("Impersonate-User") != "system:serviceaccount:exec:editor" || r.Header.Get("Sec-WebSocket-Protocol") != "v5.channel.k8s.io" || r.Header.Get("Cookie") != "" {
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "websocket")
		w.Header().Set("Sec-WebSocket-Protocol", "v5.channel.k8s.io")
		w.WriteHeader(101)
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		io.WriteString(conn, "\x82\x03\x01ok")
	}))
	defer backend.Close()
	h, err := New(&rest.Config{Host: backend.URL, Transport: backend.Client().Transport, BearerToken: "proxy-token"}, f, f, "proxy")
	require.NoError(t, err)
	server := httptest.NewServer(h)
	defer server.Close()
	r, err := http.NewRequestWithContext(t.Context(), "GET", server.URL+execURI, nil)
	require.NoError(t, err)
	r.Header = execRequest(execURI).Header
	r.Header.Set("Cookie", "forged")
	resp, err := server.Client().Do(r)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, 101, resp.StatusCode)
	frame := make([]byte, 5)
	_, err = io.ReadFull(resp.Body, frame)
	require.NoError(t, err)
	require.Equal(t, "\x82\x03\x01ok", string(frame))
}
