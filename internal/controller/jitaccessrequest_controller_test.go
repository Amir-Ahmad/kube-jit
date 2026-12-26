package controller

import (
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
	"github.com/Amir-Ahmad/kube-jit/internal/approval"
)

var req = ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "proxy", Name: "request"}}

func fixture(t *testing.T) *JITAccessRequestReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := jit.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	q := &jit.JITAccessRequest{
		ObjectMeta: metav1.ObjectMeta{Namespace: req.Namespace, Name: req.Name, UID: "uid"},
		Spec: jit.RequestSpec{
			Caller:                  jit.ServiceAccount{Namespace: "work", Name: "reader"},
			CallerUID:               "reader-uid",
			ExecutionServiceAccount: jit.ServiceAccount{Namespace: "work", Name: "editor"},
			PolicyRef:               jit.PolicyRef{Name: "edit", UID: "policy", Generation: 2},
			Approval: jit.Approval{
				Mode:               "Manual",
				ApprovalGatewayRef: &jit.NameRef{Name: "team"},
				AllowedMinutes:     []int32{15},
			},
			ExpiresAt: metav1.NewTime(now.Add(time.Minute)),
		},
	}
	p := &jit.JITAccessPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "edit", UID: "policy", Generation: 2},
		Spec: jit.PolicySpec{
			Subjects:                []jit.ServiceAccount{q.Spec.Caller},
			ExecutionServiceAccount: q.Spec.ExecutionServiceAccount,
			Approval:                q.Spec.Approval,
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(q).WithObjects(q, p).Build()
	return &JITAccessRequestReconciler{Client: c, APIReader: c, clock: func() time.Time { return now }}
}

func request(t *testing.T, r *JITAccessRequestReconciler) *jit.JITAccessRequest {
	t.Helper()
	var q jit.JITAccessRequest
	if err := r.APIReader.Get(t.Context(), req.NamespacedName, &q); err != nil {
		t.Fatal(err)
	}
	return &q
}

func withPrompt(t *testing.T) *JITAccessRequestReconciler {
	t.Helper()
	r := fixture(t)
	q := request(t, r)
	q.Status.Prompt = &jit.PromptReceipt{Provider: "test", MessageID: "msg-5"}
	if err := r.Status().Update(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDecisions(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		minutes      int32
		accepted     bool
	}{
		{"once", "ApprovedOnce", 0, true},
		{"deny", "Denied", 0, true},
		{"timed", "ApprovedTimed", 15, true},
		{"unlisted minutes", "ApprovedTimed", 30, false},
		{"unexpected duration", "ApprovedOnce", 15, false},
		{"invalid action", "Unknown", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := withPrompt(t)
			d := approval.Decision{Action: tc.action, Minutes: tc.minutes, ApproverID: "test:T123:U44"}
			ok, err := r.Decide(t.Context(), request(t, r), d)
			if err != nil || ok != tc.accepted {
				t.Fatalf("accepted=%v err=%v", ok, err)
			}
			s := request(t, r).Status
			if !ok {
				if s.Decision != "" {
					t.Fatalf("unexpected decision: %+v", s)
				}
				return
			}
			if s.Decision != tc.action || s.ApproverID != d.ApproverID || s.DecidedAt == nil {
				t.Fatalf("unexpected status: %+v", s)
			}
			if tc.minutes > 0 {
				if s.ValidUntil == nil || !s.ValidUntil.Time.Equal(r.now().Add(15*time.Minute)) {
					t.Fatalf("unexpected grant deadline: %v", s.ValidUntil)
				}
			} else if s.ValidUntil != nil {
				t.Fatal("unexpected timed grant")
			}

			// A decision deadline must not overwrite an existing decision or shorten a grant.
			now := r.now().Add(2 * time.Minute)
			r.clock = func() time.Time { return now }
			if _, err := r.Reconcile(t.Context(), req); err != nil || request(t, r).Status.Decision != tc.action {
				t.Fatalf("decision overwritten: %v", err)
			}
		})
	}
}

func TestDecisionRequiresMatchingProvider(t *testing.T) {
	r := withPrompt(t)
	for _, id := range []string{"", "test:", "U44", "other:U44"} {
		ok, err := r.Decide(t.Context(), request(t, r), approval.Decision{Action: "ApprovedOnce", ApproverID: id})
		if err != nil || ok || request(t, r).Status.Decision != "" {
			t.Fatalf("approver=%q accepted=%v err=%v", id, ok, err)
		}
	}
}

func TestConcurrentDecision(t *testing.T) {
	r := withPrompt(t)
	stale := request(t, r)
	if ok, err := r.Decide(t.Context(), request(t, r), approval.Decision{Action: "Denied", ApproverID: "test:U44"}); !ok || err != nil {
		t.Fatalf("first decision: accepted=%v err=%v", ok, err)
	}
	ok, err := r.Decide(t.Context(), stale, approval.Decision{Action: "ApprovedOnce", ApproverID: "test:U45"})
	if ok || !apierrors.IsConflict(err) || request(t, r).Status.Decision != "Denied" {
		t.Fatalf("stale decision: accepted=%v err=%v", ok, err)
	}
}

func TestStaleOrExpired(t *testing.T) {
	for _, want := range []string{"Denied", "Expired"} {
		t.Run(want, func(t *testing.T) {
			r := withPrompt(t)
			q := request(t, r)
			if want == "Denied" {
				var p jit.JITAccessPolicy
				if err := r.Get(t.Context(), client.ObjectKey{Name: "edit"}, &p); err != nil {
					t.Fatal(err)
				}
				p.Generation++
				if err := r.Update(t.Context(), &p); err != nil {
					t.Fatal(err)
				}
			} else {
				r.clock = func() time.Time { return q.Spec.ExpiresAt.Time }
			}
			d := approval.Decision{Action: "ApprovedTimed", ApproverID: "test:U44", Minutes: 15}
			if ok, err := r.Decide(t.Context(), q, d); err != nil || ok {
				t.Fatalf("accepted=%v err=%v", ok, err)
			}
			s := request(t, r).Status
			if s.Decision != want || s.ValidUntil != nil || s.ApproverID != "" {
				t.Fatalf("unexpected status: %+v", s)
			}
		})
	}
}

func TestMissingGatewayExpires(t *testing.T) {
	r := fixture(t)
	deadline := request(t, r).Spec.ExpiresAt.Time
	r.clock = func() time.Time { return deadline.Add(-time.Second) }
	res, err := r.Reconcile(t.Context(), req)
	if err != nil || res.RequeueAfter != time.Second {
		t.Fatalf("retry=%v err=%v", res, err)
	}
	r.clock = func() time.Time { return deadline }
	if _, err := r.Reconcile(t.Context(), req); err != nil || request(t, r).Status.Decision != "Expired" {
		t.Fatalf("did not expire: %v", err)
	}
}
