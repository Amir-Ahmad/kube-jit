package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

const deployment = "/apis/apps/v1/namespaces/ns/deployments/demo"
const configMaps = "/api/v1/namespaces/ns/configmaps"

func TestRequestPreview(t *testing.T) {
	for _, tc := range []struct{ method, path, media, body, format, content string }{
		{"POST", configMaps, "json", `{"metadata":{"name":"demo"},"kind":"ConfigMap"}`, "yaml", "kind: ConfigMap\nmetadata:\n  name: demo"},
		{"POST", configMaps, "yaml", "kind: ConfigMap\nmetadata:\n  generateName: test-", "yaml", "kind: ConfigMap\nmetadata:\n  generateName: test-"},
		{"POST", configMaps, "json", `invalid`, "text", "Preview unavailable"},
		{"POST", "/api/v1/namespaces/ns/secrets", "json", `{"stringData":{"key":"secret"}}`, "text", "Sensitive resource hidden"},
		{"POST", "/apis/authentication.k8s.io/v1/tokenreviews", "json", `{"spec":{"token":"secret"}}`, "text", "Sensitive resource hidden"},
		{"DELETE", deployment, "", "", "text", `Delete "` + deployment + `"`},
		{"DELETE", configMaps + "?labelSelector=app%3Ddemo", "", "", "text", `Delete "` + configMaps + "\"\nlabelSelector: \"app=demo\""},
		{"PATCH", deployment, "merge-patch+json", `{"metadata":{"annotations":{"example.org/a":"private","old":null}}}`, "diff", `~ metadata.annotations["example.org/a"]: "private"
- metadata.annotations.old`},
		{"PATCH", deployment, "strategic-merge-patch+json", `{"spec":{"template":{"spec":{"containers":[{"name":"private"}]}}}}`, "diff", `~ spec.template.spec.containers: [{"name":"private"}]`},
		{"PATCH", deployment, "json-patch+json", `[{"op":"replace","path":"/spec/replicas","value":7},{"op":"move","from":"/a","path":"/b"}]`, "diff", "~ spec.replicas: 7\nmove a → b"},
		{"PATCH", deployment, "apply-patch+yaml", "metadata:\n  annotations:\n    key: private", "diff", "Apply: omitted fields may also change\n~ metadata.annotations.key: \"private\""},
		{"PATCH", deployment, "merge-patch+json", `invalid`, "text", "Preview unavailable"},
		{"PATCH", deployment, "unknown", `{}`, "text", "Preview unavailable"},
	} {
		t.Run(tc.method+"/"+tc.media, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.media != "" {
				r.Header.Set("Content-Type", "application/"+tc.media)
			}
			info, ok := operation(r)
			require.True(t, ok)
			got := (&Handler{}).requestPreview(r, info, r.Header, []byte(tc.body), jit.ServiceAccount{})
			require.Equal(t, &jit.RequestPreview{Format: tc.format, Content: tc.content}, got)
		})
	}
}

type previewTransport func(*http.Request) (*http.Response, error)

func (f previewTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUpdatePreview(t *testing.T) {
	r := httptest.NewRequest("PUT", deployment+"?fieldManager=app", nil)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer caller")
	info, ok := operation(r)
	require.True(t, ok)
	live := `{"metadata":{"annotations":{"old":"private","same":"same"}},"spec":{"containers":[{"image":"v1"}]}}`
	body := []byte(`{"metadata":{"annotations":{"new":"secret","same":"same"}},"spec":{"containers":[{"image":"v2"}]}}`)
	status := 200
	h := Handler{target: &url.URL{Scheme: "https", Host: "api.test"}, transport: previewTransport(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "GET", req.Method)
		require.Equal(t, "https://api.test"+deployment, req.URL.String())
		require.Equal(t, "system:serviceaccount:exec:editor", req.Header.Get("Impersonate-User"))
		require.Empty(t, req.Header.Get("Authorization"))
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(live))}, nil
	})}
	preview := func() *jit.RequestPreview {
		return h.requestPreview(r, info, r.Header, body, jit.ServiceAccount{Namespace: "exec", Name: "editor"})
	}
	require.Equal(t, &jit.RequestPreview{Format: "diff", Content: `+ metadata.annotations.new: "secret"
- metadata.annotations.old: "private"
~ spec.containers[0].image: "v1" → "v2"`}, preview())
	status = 403
	require.Equal(t, "Preview unavailable", preview().Content)
	info.Resource = "secrets"
	require.Equal(t, "Sensitive resource hidden", preview().Content)
}

func TestPreviewBound(t *testing.T) {
	body := `[{"op":"remove","path":"/a\nb"},{"op":"remove","path":"/` + strings.Repeat("a", maxPreviewBytes) + `"}]`
	got := jsonPatchPreview([]byte(body))
	require.True(t, got.Truncated)
	require.Equal(t, `- ["a\nb"]`, got.Content)
	got = boundedPreview("yaml", "kind: Pod\n"+strings.Repeat("&", maxPreviewBytes))
	require.True(t, got.Truncated)
	require.Equal(t, "kind: Pod", got.Content)
	require.LessOrEqual(t, len(jsonValue(got)), maxPreviewBytes)
}
