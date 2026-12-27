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

func TestPatchPreview(t *testing.T) {
	unavailable := &jit.EditDiff{Notice: "Unavailable"}
	for _, tc := range []struct {
		media, body string
		want        *jit.EditDiff
	}{
		{"merge-patch+json", `{"metadata":{"annotations":{"example.org/a":"private","old":null}}}`, &jit.EditDiff{Changes: []jit.FieldChange{
			{Op: "patch", Path: "/metadata/annotations/example.org~1a", After: `"private"`}, {Op: "remove", Path: "/metadata/annotations/old"},
		}}},
		{"strategic-merge-patch+json", `{"spec":{"template":{"spec":{"containers":[{"name":"private"}]}}}}`, &jit.EditDiff{Changes: []jit.FieldChange{{Op: "patch", Path: "/spec/template/spec/containers", After: `[{"name":"private"}]`}}}},
		{"json-patch+json", `[{"op":"replace","path":"/spec/replicas","value":7},{"op":"move","from":"/a","path":"/b"}]`, &jit.EditDiff{Changes: []jit.FieldChange{
			{Op: "replace", Path: "/spec/replicas", After: "7"}, {Op: "move", Path: "/b", From: "/a"},
		}}},
		{"apply-patch+yaml", "metadata:\n  annotations:\n    key: private", &jit.EditDiff{Notice: "Apply", Changes: []jit.FieldChange{{Op: "patch", Path: "/metadata/annotations/key", After: `"private"`}}}},
		{"merge-patch+json", `invalid`, unavailable},
		{"unknown", `{}`, unavailable},
	} {
		r := httptest.NewRequest("PATCH", deployment, nil)
		r.Header.Set("Content-Type", "application/"+tc.media)
		info, ok := operation(r)
		require.True(t, ok)
		got := (&Handler{}).editPreview(r, info, r.Header, []byte(tc.body), jit.ServiceAccount{})
		require.Equal(t, tc.want, got)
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
	preview := func() *jit.EditDiff {
		return h.editPreview(r, info, r.Header, body, jit.ServiceAccount{Namespace: "exec", Name: "editor"})
	}
	require.Equal(t, []jit.FieldChange{
		{Op: "add", Path: "/metadata/annotations/new", After: `"secret"`},
		{Op: "remove", Path: "/metadata/annotations/old", Before: `"private"`},
		{Op: "change", Path: "/spec/containers/0/image", Before: `"v1"`, After: `"v2"`},
	}, preview().Changes)
	status = 403
	require.Equal(t, "Unavailable", preview().Notice)
	info.Resource = "secrets"
	require.Equal(t, &jit.EditDiff{Notice: "Hidden"}, preview())
}

func TestPreviewBound(t *testing.T) {
	body := `[{"op":"remove","path":"/a\nb"},{"op":"remove","path":"/` + strings.Repeat("a", maxPreviewBytes) + `"}]`
	got := jsonPatchPreview([]byte(body))
	require.True(t, got.Truncated)
	require.Equal(t, []jit.FieldChange{{Op: "remove", Path: "/a\nb"}}, got.Changes)
}
