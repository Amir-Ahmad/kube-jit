package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	authn "k8s.io/api/authentication/v1"
	authz "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

type fixture struct {
	client.Client
	t         *testing.T
	h         *Handler
	token     authn.TokenReviewStatus
	sar       authz.SubjectAccessReviewStatus
	reviews   []authz.SubjectAccessReviewSpec
	decide    func(*jit.JITAccessRequest)
	onForward func(*http.Request)
	forwarded int
	fail      bool
}

func (f *fixture) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	switch v := obj.(type) {
	case *authn.TokenReview:
		require.Equal(f.t, authn.TokenReviewSpec{Token: "caller-token", Audiences: []string{"k8s-jit-proxy"}}, v.Spec)
		v.Status = f.token
	case *authz.SubjectAccessReview:
		if f.fail {
			return errors.New("offline")
		}
		f.reviews = append(f.reviews, v.Spec)
		v.Status = f.sar
	case *jit.JITAccessRequest:
		require.Equal(f.t, "proxy", v.Namespace)
		require.NotNil(f.t, f.decide)
		f.decide(v)
		return f.Client.Create(ctx, v, opts...)
	default:
		f.t.Fatalf("unexpected write %T", obj)
	}
	return nil
}

func (f *fixture) RoundTrip(r *http.Request) (*http.Response, error) {
	f.forwarded++
	if f.onForward != nil {
		f.onForward(r)
	}
	require.Equal(f.t, "api.test", r.URL.Host)
	require.Equal(f.t, "Bearer proxy-token", r.Header.Get("Authorization"))
	require.Equal(f.t, []string{"system:serviceaccount:exec:editor"}, r.Header.Values("Impersonate-User"))
	for _, k := range []string{"Impersonate-Group", "Impersonate-Extra-Abc", "X-Remote-User", "Cookie", "X-Forwarded-For"} {
		require.Empty(f.t, r.Header.Values(k))
	}
	require.Empty(f.t, r.Trailer)
	if r.Method == "PATCH" {
		require.Equal(f.t, patchURI, r.URL.RequestURI())
		require.Equal(f.t, "application/merge-patch+json", r.Header.Get("Content-Type"))
		data, err := io.ReadAll(r.Body)
		require.NoError(f.t, err)
		require.Equal(f.t, patch, string(data))
	}
	return &http.Response{StatusCode: 202, Header: http.Header{"Warning": {"test"}}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
}

func setup(t *testing.T, mode string) *fixture {
	scheme := runtime.NewScheme()
	require.NoError(t, jit.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	p := &jit.JITAccessPolicy{ObjectMeta: metav1.ObjectMeta{Name: "policy", UID: "policy-id", Generation: 4}, Spec: jit.PolicySpec{
		Subjects: []jit.ServiceAccount{{Namespace: "work", Name: "caller"}}, ExecutionServiceAccount: jit.ServiceAccount{Namespace: "exec", Name: "editor"}, Approval: jit.Approval{Mode: mode, ApprovalGatewayRef: &jit.NameRef{Name: "gateway"}},
	}}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "exec", Name: "editor"}}
	f := &fixture{t: t, Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(p, sa).Build(), token: authn.TokenReviewStatus{Authenticated: true, Audiences: []string{audience}, User: authn.UserInfo{Username: "system:serviceaccount:work:caller", UID: "caller-id"}}, sar: authz.SubjectAccessReviewStatus{Allowed: true}}
	h, err := New(&rest.Config{Host: "https://api.test", BearerToken: "proxy-token", Transport: f}, f, f, "proxy")
	require.NoError(t, err)
	f.h = h
	return f
}

const patchURI = "/apis/apps/v1/namespaces/ns/deployments/demo/scale?fieldManager=app&dryRun=All"
const patch = `{"spec":{"replicas":2}}`

func (f *fixture) call(method, uri string, want int) {
	r := httptest.NewRequest(method, uri, nil)
	if method == "PATCH" {
		r = httptest.NewRequest(method, uri, strings.NewReader(patch))
		r.Header.Set("Content-Type", "application/merge-patch+json")
	}
	r.Header.Set("Authorization", "Bearer caller-token")
	for _, k := range []string{"Impersonate-User", "Impersonate-Group", "Impersonate-Extra-Abc", "X-Remote-User", "Cookie", "X-Forwarded-For"} {
		r.Header.Set(k, "forged")
	}
	r.Trailer = http.Header{"Impersonate-User": {"forged"}}
	w := httptest.NewRecorder()
	before := f.forwarded
	f.h.ServeHTTP(w, r)
	require.Equal(f.t, want, w.Code, w.Body.String())
	if want == 202 {
		require.Equal(f.t, "ok", w.Body.String())
		require.Equal(f.t, "test", w.Header().Get("Warning"))
		before++
	}
	require.Equal(f.t, before, f.forwarded)
}

func TestReviewAndForward(t *testing.T) {
	f := setup(t, "Auto")
	f.call("PATCH", patchURI, 202)
	require.Equal(t, authz.SubjectAccessReviewSpec{User: "system:serviceaccount:exec:editor", Groups: []string{"system:serviceaccounts", "system:serviceaccounts:exec", "system:authenticated"}, ResourceAttributes: &authz.ResourceAttributes{Group: "apps", Version: "v1", Namespace: "ns", Resource: "deployments", Name: "demo", Subresource: "scale", Verb: "patch"}}, f.reviews[0])
	f.call("GET", "/version", 202)
	require.Equal(t, &authz.NonResourceAttributes{Path: "/version", Verb: "get"}, f.reviews[1].NonResourceAttributes)
	f.call("GET", "/api/v1/pods?labelSelector=app%3Ddemo", 202)
	require.Equal(t, &authz.ResourceAttributes{Verb: "list", Version: "v1", Resource: "pods", LabelSelector: &authz.LabelSelectorAttributes{RawSelector: "app=demo"}}, f.reviews[2].ResourceAttributes)
}

func TestFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*fixture)
		code   int
	}{
		{"audience", func(f *fixture) { f.token.Audiences = nil }, 401},
		{"uid", func(f *fixture) { f.token.User.UID = "" }, 401},
		{"user", func(f *fixture) { f.token.User.Username = "user" }, 401},
		{"token error", func(f *fixture) { f.token.Error = "failed" }, 401},
		{"unmatched", func(f *fixture) { f.token.User.Username = "system:serviceaccount:other:caller" }, 403},
		{"denied", func(f *fixture) { f.sar.Allowed = false }, 403},
		{"evaluation error", func(f *fixture) { f.sar.EvaluationError = "failed" }, 403},
		{"review unavailable", func(f *fixture) { f.fail = true }, 503},
	} {
		t.Run(tc.name, func(t *testing.T) { f := setup(t, "Auto"); tc.mutate(f); f.call("PATCH", patchURI, tc.code) })
	}
}

func TestWatch(t *testing.T) {
	for _, decision := range []string{"Auto", "ApprovedOnce", "ApprovedTimed"} {
		t.Run(decision, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mode := "Manual"
				if decision == "Auto" {
					mode = "Auto"
				}
				f := setup(t, mode)
				f.decide = func(q *jit.JITAccessRequest) {
					require.Equal(t, "watch", q.Spec.Verb)
					q.Status.Decision = decision
					if decision == "ApprovedTimed" {
						until := metav1.NewTime(time.Now().Add(time.Minute))
						q.Status.ValidUntil = &until
					}
				}
				const uri = "/api/v1/pods?watch=true&timeoutSeconds=600&resourceVersion=42"
				f.onForward = func(r *http.Request) {
					require.Equal(t, uri, r.URL.RequestURI())
					time.Sleep(6 * time.Minute)
					require.NoError(t, r.Context().Err())
				}
				f.call("GET", uri, 202)
				require.Equal(t, "watch", f.reviews[0].ResourceAttributes.Verb)
				f.onForward = nil
				if mode == "Manual" {
					f.decide = func(q *jit.JITAccessRequest) { q.Status.Decision = "Denied" }
					f.call("GET", uri, 403)
				} else {
					f.call("GET", "/api/v1/watch/pods", 202)
					require.Equal(t, "watch", f.reviews[1].ResourceAttributes.Verb)
				}
			})
		})
	}
}

func TestUnsupported(t *testing.T) {
	f := setup(t, "Auto")
	for _, uri := range []string{"/api/v1/pods?watch=true&follow=true", "/api/v1/pods/demo?watch=true", "/api/v1/namespaces/a/pods/b/exec", "/api/v1/namespaces/a/pods/b/log?follow=1", "/api/v1/../pods", "/api/v1/pods%2Fexec"} {
		f.call("GET", uri, 400)
	}
	require.Empty(t, f.reviews)
}

func TestManualPreviewDisabled(t *testing.T) {
	f := setup(t, "Manual")
	f.h.EnableEditPreviews = false
	f.decide = func(q *jit.JITAccessRequest) {
		require.Nil(t, q.Spec.EditPreview)
		q.Status.Decision = "ApprovedOnce"
	}
	f.call("PATCH", patchURI, 202)
}

func TestManualOnce(t *testing.T) {
	f := setup(t, "Manual")
	f.h.EnableEditPreviews = true
	f.decide = func(q *jit.JITAccessRequest) {
		require.Equal(t, "caller-id", string(q.Spec.CallerUID))
		require.Equal(t, int64(4), q.Spec.PolicyRef.Generation)
		require.Equal(t, strings.Split(patchURI, "?")[0], q.Spec.Path)
		require.Equal(t, "patch", q.Spec.Verb)
		require.Equal(t, []jit.FieldChange{{Op: "patch", Path: "/spec/replicas", After: "2"}}, q.Spec.EditPreview.Changes)
		require.Len(t, q.Spec.RequestSHA256, 64)
		q.Status.Decision = "ApprovedOnce"
	}
	f.call("PATCH", patchURI, 202)
	require.Len(t, f.reviews, 2)
	f.decide = func(q *jit.JITAccessRequest) { q.Status.Decision = "Denied" }
	f.call("PATCH", patchURI, 403)
}

func TestManualRecheck(t *testing.T) {
	for _, change := range []func(*fixture){
		func(f *fixture) { f.token.User.UID = "replaced" },
		func(f *fixture) { f.token.Audiences = nil },
		func(f *fixture) { f.sar.Allowed = false },
		func(f *fixture) {
			require.NoError(t, f.Delete(t.Context(), &jit.JITAccessPolicy{ObjectMeta: metav1.ObjectMeta{Name: "policy"}}))
		},
	} {
		f := setup(t, "Manual")
		f.decide = func(q *jit.JITAccessRequest) { q.Status.Decision = "ApprovedOnce"; change(f) }
		f.call("PATCH", patchURI, 403)
	}
}

func TestDecisionWakeup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, "Manual")
		q := &jit.JITAccessRequest{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "proxy", UID: "original"}}
		require.NoError(t, f.Client.Create(t.Context(), q))
		start := time.Now()
		done := make(chan error, 1)
		go func() {
			current, err := f.h.waitDecision(t.Context(), q.DeepCopy(), start.Add(time.Minute))
			if err == nil && current.Status.Decision != "Denied" {
				err = errors.New("accepted stale event without live decision")
			}
			done <- err
		}()
		synctest.Wait()
		event := q.DeepCopy()
		event.Status.Decision = "ApprovedOnce"
		f.h.notify(event)
		synctest.Wait()
		require.Empty(t, done)
		q.Status.Decision = "Denied"
		require.NoError(t, f.Client.Update(t.Context(), q))
		f.h.notify(q)
		require.NoError(t, <-done)
		require.Equal(t, start, time.Now())
		_, waiting := f.h.waiters.Load(q.UID)
		require.False(t, waiting)
	})
}

func TestManualApprovalDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, "Manual")
		deadline := time.Now().Add(2 * time.Minute)
		f.decide = func(q *jit.JITAccessRequest) {
			require.True(t, q.Spec.ExpiresAt.Time.Equal(deadline))
			// Leave the request pending so the proxy's own timer must fire.
		}
		f.call("PATCH", patchURI, http.StatusServiceUnavailable)
		require.True(t, time.Now().Equal(deadline), "proxy returned at %v, want %v", time.Now(), deadline)
	})
}

func TestManualTimed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, "Manual")
		f.decide = func(q *jit.JITAccessRequest) {
			until := metav1.NewTime(time.Now().Add(time.Minute))
			q.Status = jit.RequestStatus{Decision: "ApprovedTimed", ValidUntil: &until}
		}
		f.call("PATCH", patchURI, 202)
		f.decide = func(q *jit.JITAccessRequest) { q.Status.Decision = "Denied" }
		f.call("GET", "/api/v1/pods", 202)
		f.token.User.UID = "replaced"
		f.call("GET", "/api/v1/pods", 403)
		f.token.User.UID = "caller-id"
		time.Sleep(time.Minute - time.Nanosecond)
		f.call("GET", "/api/v1/pods", 202)
		time.Sleep(time.Nanosecond)
		f.call("GET", "/api/v1/pods", 403)
	})
}
