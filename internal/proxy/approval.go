package proxy

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"time"

	authn "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/endpoints/request"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

func digest(r *http.Request, headers http.Header, body []byte) string {
	hash := sha256.New()
	fmt.Fprintf(hash, "%s %s\r\n", r.Method, r.URL.RequestURI())
	headers.Write(hash)
	hash.Write([]byte("\r\n"))
	hash.Write(body)
	return fmt.Sprintf("%x", hash.Sum(nil))
}

func (h *Handler) approve(r *http.Request, info *request.RequestInfo, review authn.TokenReviewStatus, caller jit.ServiceAccount, p *jit.JITAccessPolicy, headers http.Header, body []byte) (bool, error) {
	ctx := r.Context()
	ref := jit.PolicyRef{Name: p.Name, UID: p.UID, Generation: p.Generation}
	labels := client.MatchingLabels{"kube-jit.amir-ahmad.github.io/policy-uid": string(p.UID)}
	var grants jit.JITAccessRequestList
	if err := h.reader.List(ctx, &grants, client.InNamespace(h.namespace), labels); err != nil {
		return false, err
	}
	for i := range grants.Items {
		q := &grants.Items[i]
		if q.DeletionTimestamp == nil && q.Spec.PolicyRef == ref && q.Spec.MatchesCaller(review) && q.Spec.ExecutionServiceAccount == p.Spec.ExecutionServiceAccount && timed(q) {
			return true, nil
		}
	}
	var preview *jit.EditDiff
	if h.EnableEditPreviews {
		preview = h.editPreview(r, info, headers, body, p.Spec.ExecutionServiceAccount)
	}
	deadline := time.Now().Add(2 * time.Minute).Truncate(time.Second)
	spec := jit.RequestSpec{
		Caller: caller, CallerUID: types.UID(review.User.UID), PolicyRef: ref,
		ExecutionServiceAccount: p.Spec.ExecutionServiceAccount, Approval: p.Spec.Approval,
		Method: r.Method, Verb: info.Verb, Path: r.URL.Path, EditPreview: preview,
		RequestSHA256: digest(r, headers, body), ExpiresAt: metav1.NewTime(deadline),
	}
	q := &jit.JITAccessRequest{ObjectMeta: metav1.ObjectMeta{Namespace: h.namespace, GenerateName: "access-", Labels: labels}, Spec: spec}
	if err := h.writer.Create(ctx, q); err != nil {
		return false, err
	}
	// A one-time decision can only resume the originating in-memory request.
	// Never look one up by digest, even for an identical concurrent operation.
	current, err := h.waitDecision(ctx, q, deadline)
	if err != nil {
		return false, err
	}
	if current.UID != q.UID || current.DeletionTimestamp != nil || current.Spec.RequestSHA256 != spec.RequestSHA256 || current.Spec.PolicyRef != ref || (current.Status.Decision != "ApprovedOnce" && !timed(&current)) {
		return false, nil
	}
	// All three authorization inputs may have changed while waiting.
	fresh, identity, err := h.authenticate(r)
	if err != nil || identity != caller || !current.Spec.MatchesCaller(fresh) {
		return false, err
	}
	var live jit.JITAccessPolicy
	if err := h.reader.Get(ctx, client.ObjectKeyFromObject(p), &live); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if live.UID != p.UID || live.Generation != p.Generation || live.DeletionTimestamp != nil {
		return false, nil
	}
	ok, err := h.allowed(ctx, p.Spec.ExecutionServiceAccount, info)
	return ok && time.Now().Before(deadline) && (current.Status.Decision == "ApprovedOnce" || timed(&current)), err
}

// WatchDecisions shares the manager's watch across all pending HTTP requests.
// Events only wake waiters; authorization always uses an uncached read.
func (h *Handler) WatchDecisions(c cache.Cache) error {
	informer, err := c.GetInformer(context.Background(), &jit.JITAccessRequest{})
	if err != nil {
		return err
	}
	_, err = informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: h.notify,
		UpdateFunc: func(old, next any) {
			if old.(*jit.JITAccessRequest).UID != next.(*jit.JITAccessRequest).UID {
				h.notify(old)
			}
			h.notify(next)
		},
		DeleteFunc: h.notify,
	})
	return err
}

func (h *Handler) notify(obj any) {
	if tombstone, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	q, ok := obj.(*jit.JITAccessRequest)
	if !ok {
		return
	}
	if ch, ok := h.waiters.Load(q.UID); ok {
		select {
		case ch.(chan struct{}) <- struct{}{}:
		default:
		}
	}
}

func (h *Handler) waitDecision(ctx context.Context, q *jit.JITAccessRequest, deadline time.Time) (jit.JITAccessRequest, error) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	// Subscribe before reading to cover decisions racing Create or the first Get.
	wake := make(chan struct{}, 1)
	h.waiters.Store(q.UID, wake)
	defer h.waiters.Delete(q.UID)
	for {
		var current jit.JITAccessRequest
		if err := h.reader.Get(ctx, client.ObjectKeyFromObject(q), &current); err != nil {
			return current, err
		}
		if current.UID != q.UID || current.DeletionTimestamp != nil || current.Status.Decision != "" {
			return current, nil
		}
		select {
		case <-ctx.Done():
			return current, ctx.Err()
		case <-wake:
		}
	}
}

func timed(q *jit.JITAccessRequest) bool {
	return q.Status.Decision == "ApprovedTimed" && q.Status.ValidUntil != nil && time.Now().Before(q.Status.ValidUntil.Time)
}
