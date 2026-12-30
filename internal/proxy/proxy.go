// Package proxy mediates Kubernetes API requests, including watches.
package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	authn "k8s.io/api/authentication/v1"
	authz "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

const audience = "k8s-jit-proxy"

var resolver = request.RequestInfoFactory{APIPrefixes: sets.NewString("api", "apis"), GrouplessAPIPrefixes: sets.NewString("api")}

type Handler struct {
	// EnablePreviews stores resource and exec previews on manual requests.
	EnablePreviews bool

	waiters   sync.Map      // request UID -> buffered wakeup channel
	reader    client.Reader // Direct reads: policy revocations must not wait for cache sync.
	writer    client.Writer
	namespace string
	target    *url.URL
	transport http.RoundTripper
	bodySlots chan struct{} // Bound memory held by requests awaiting approval.
}

func New(cfg *rest.Config, reader client.Reader, writer client.Writer, namespace string) (*Handler, error) {
	target, _, err := rest.DefaultServerUrlFor(cfg)
	if err != nil {
		return nil, err
	}
	if target.Scheme != "https" || cfg.Impersonate.UserName != "" {
		return nil, errors.New("proxy requires an HTTPS Kubernetes endpoint without preset impersonation")
	}
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, err
	}
	return &Handler{reader: reader, writer: writer, namespace: namespace, target: target, transport: transport, bodySlots: make(chan struct{}, 16)}, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	clientCtx := r.Context()
	ctx, cancel := context.WithTimeout(clientCtx, 4*time.Minute)
	defer cancel()
	r = r.WithContext(ctx)
	review, caller, err := h.authenticate(r)
	if err != nil {
		http.Error(w, "authentication unavailable", 503)
		return
	}
	if caller.Name == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "invalid service account token", 401)
		return
	}
	info, ok := operation(r)
	if !ok {
		http.Error(w, "unsupported Kubernetes operation", 400)
		return
	}
	if r.ContentLength != 0 {
		select {
		case h.bodySlots <- struct{}{}:
			defer func() { <-h.bodySlots }()
		default:
			http.Error(w, "too many pending requests", 429)
			return
		}
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 3<<20))
	if err != nil {
		http.Error(w, "invalid or oversized body", 413)
		return
	}
	p, err := h.policy(ctx, caller, info)
	if err != nil {
		http.Error(w, "authorization unavailable", 503)
		return
	}
	if p == nil {
		http.Error(w, "no matching policy", 403)
		return
	}
	// Rebuild rather than redact. In particular, never pass caller credentials,
	// impersonation, front-proxy identity headers, or trailers upstream.
	headers := http.Header{}
	for _, key := range []string{"Accept", "Content-Type", "Content-Encoding"} {
		if values := r.Header.Values(key); len(values) > 0 {
			headers[key] = values
		}
	}
	if info.Subresource == "exec" {
		execHeaders(headers, r.Header)
	}
	if p.Spec.Approval.Mode == "Manual" {
		allowed, err := h.approve(r, info, review, caller, p, headers, body)
		if err != nil {
			http.Error(w, "approval unavailable", 503)
			return
		}
		if !allowed {
			http.Error(w, "not approved", 403)
			return
		}
	}
	headers.Set("Impersonate-User", username(p.Spec.ExecutionServiceAccount))
	upstream := httputil.ReverseProxy{Transport: h.transport, Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(h.target)
		pr.Out.Header = headers
		pr.Out.Trailer = nil
		pr.Out.TransferEncoding = nil
		pr.Out.ContentLength = int64(len(body))
		pr.Out.Body = http.NoBody
		if len(body) > 0 {
			pr.Out.Body = io.NopCloser(bytes.NewReader(body))
		}
	}, ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
		http.Error(w, "Kubernetes API unavailable", 502)
	}}
	if info.Subresource == "exec" {
		// ReverseProxy closes the upgraded backend on context cancellation.
		execCtx, stop := context.WithTimeout(clientCtx, 60*time.Second)
		defer stop()
		r = r.WithContext(execCtx)
	}
	if info.Verb == "watch" {
		// Approval gates opening the stream, not its lifetime. Keep client
		// cancellation but drop the ordinary request and server write deadlines.
		r = r.WithContext(clientCtx)
		if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
			http.Error(w, "cannot start watch", 500)
			return
		}
		upstream.FlushInterval = -1
	}
	upstream.ServeHTTP(w, r)
}

func operation(r *http.Request) (*request.RequestInfo, bool) {
	switch r.Method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE":
	default:
		return nil, false
	}
	u := r.URL
	q, err := url.ParseQuery(u.RawQuery)
	clean := u.Path == "/" || path.Clean(u.Path) == strings.TrimSuffix(u.Path, "/")
	if err != nil || u.IsAbs() || u.RawPath != "" || !strings.HasPrefix(u.Path, "/") || !clean {
		return nil, false
	}
	info, err := resolver.NewRequestInfo(r)
	if err != nil || info.Verb == "proxy" {
		return nil, false
	}
	if info.Subresource == "exec" {
		return info, validExec(r, info, q)
	}
	if len(r.Header.Values("Upgrade")) != 0 {
		return nil, false
	}
	for _, v := range q["follow"] {
		if v != "false" && v != "0" {
			return nil, false
		}
	}
	if info.Verb == "watch" {
		if r.Method != http.MethodGet || r.ContentLength != 0 {
			return nil, false
		}
	} else {
		for _, v := range q["watch"] {
			if v != "false" && v != "0" {
				return nil, false
			}
		}
	}
	switch info.Subresource {
	case "attach", "portforward", "proxy":
		return nil, false
	}
	return info, true
}

func valid(sa jit.ServiceAccount) bool {
	return len(validation.IsDNS1123Label(sa.Namespace)) == 0 && len(validation.IsDNS1123Subdomain(sa.Name)) == 0
}
func username(sa jit.ServiceAccount) string {
	return "system:serviceaccount:" + sa.Namespace + ":" + sa.Name
}

func (h *Handler) authenticate(r *http.Request) (authn.TokenReviewStatus, jit.ServiceAccount, error) {
	var tr authn.TokenReview
	var caller jit.ServiceAccount
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if len(r.Header.Values("Authorization")) != 1 || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t") {
		return tr.Status, caller, nil
	}
	tr.Spec = authn.TokenReviewSpec{Token: token, Audiences: []string{audience}}
	if err := h.writer.Create(r.Context(), &tr); err != nil {
		return tr.Status, caller, err
	}
	s := tr.Status
	ns, name, _ := strings.Cut(strings.TrimPrefix(s.User.Username, "system:serviceaccount:"), ":")
	sa := jit.ServiceAccount{Namespace: ns, Name: name}
	if s.Authenticated && s.Error == "" && slices.Contains(s.Audiences, audience) && s.User.UID != "" && valid(sa) && username(sa) == s.User.Username {
		caller = sa
	}
	return s, caller, nil
}

func (h *Handler) policy(ctx context.Context, caller jit.ServiceAccount, info *request.RequestInfo) (*jit.JITAccessPolicy, error) {
	var policies jit.JITAccessPolicyList
	if err := h.reader.List(ctx, &policies); err != nil {
		return nil, err
	}
	slices.SortFunc(policies.Items, func(a, b jit.JITAccessPolicy) int { return strings.Compare(a.Name, b.Name) })
	for _, mode := range []string{"Auto", "Manual"} {
		for i := range policies.Items {
			p := &policies.Items[i]
			if p.DeletionTimestamp != nil || p.Spec.Approval.Mode != mode || !slices.Contains(p.Spec.Subjects, caller) || !valid(p.Spec.ExecutionServiceAccount) {
				continue
			}
			ok, err := h.allowed(ctx, p.Spec.ExecutionServiceAccount, info)
			if err != nil {
				return nil, err
			}
			if ok {
				return p, nil
			}
		}
	}
	return nil, nil
}

func (h *Handler) allowed(ctx context.Context, sa jit.ServiceAccount, i *request.RequestInfo) (bool, error) {
	spec := authz.SubjectAccessReviewSpec{User: username(sa), Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + sa.Namespace, "system:authenticated"}}
	if i.IsResourceRequest {
		a := &authz.ResourceAttributes{Namespace: i.Namespace, Verb: i.Verb, Group: i.APIGroup, Version: i.APIVersion, Resource: i.Resource, Subresource: i.Subresource, Name: i.Name}
		if i.FieldSelector != "" {
			a.FieldSelector = &authz.FieldSelectorAttributes{RawSelector: i.FieldSelector}
		}
		if i.LabelSelector != "" {
			a.LabelSelector = &authz.LabelSelectorAttributes{RawSelector: i.LabelSelector}
		}
		spec.ResourceAttributes = a
	} else {
		spec.NonResourceAttributes = &authz.NonResourceAttributes{Path: i.Path, Verb: i.Verb}
	}
	// WebSocket exec uses GET, but newer API servers also authorize create.
	if i.Subresource == "exec" {
		create := *spec.ResourceAttributes
		create.Verb = "create"
		ok, err := h.review(ctx, authz.SubjectAccessReviewSpec{User: spec.User, Groups: spec.Groups, ResourceAttributes: &create})
		if err != nil || !ok {
			return false, err
		}
	}
	if ok, err := h.review(ctx, spec); err != nil || !ok {
		return false, err
	}
	// Kubernetes can impersonate a name even after the account is deleted.
	var account corev1.ServiceAccount
	if err := h.reader.Get(ctx, client.ObjectKey{Namespace: sa.Namespace, Name: sa.Name}, &account); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return account.DeletionTimestamp == nil, nil
}

func (h *Handler) review(ctx context.Context, spec authz.SubjectAccessReviewSpec) (bool, error) {
	sar := authz.SubjectAccessReview{Spec: spec}
	if err := h.writer.Create(ctx, &sar); err != nil {
		return false, err
	}
	return sar.Status.Allowed && !sar.Status.Denied && sar.Status.EvaluationError == "", nil
}
