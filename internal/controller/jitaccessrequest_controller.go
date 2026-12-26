package controller

import (
	"context"
	"reflect"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
	"github.com/Amir-Ahmad/kube-jit/internal/telegram"
)

// JITAccessRequestReconciler reconciles manual access requests.
type JITAccessRequestReconciler struct {
	client.Client
	APIReader client.Reader
	Scheme    *runtime.Scheme
	clock     func() time.Time
}

func (r *JITAccessRequestReconciler) now() time.Time {
	if r.clock != nil {
		return r.clock()
	}
	return time.Now()
}

// +kubebuilder:rbac:groups=kube-jit.amir-ahmad.github.io,resources=jitaccesspolicies,verbs=get
// +kubebuilder:rbac:groups=kube-jit.amir-ahmad.github.io,namespace=kube-jit,resources=jitaccessrequests,verbs=get;list;watch
// +kubebuilder:rbac:groups=kube-jit.amir-ahmad.github.io,namespace=kube-jit,resources=jitaccessrequests/status,verbs=update
// +kubebuilder:rbac:groups=kube-jit.amir-ahmad.github.io,namespace=kube-jit,resources=jitapprovalgateways,verbs=get
// +kubebuilder:rbac:groups="",namespace=kube-jit,resources=secrets,verbs=get
// +kubebuilder:rbac:groups="",namespace=kube-jit,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=coordination.k8s.io,namespace=kube-jit,resources=leases,verbs=get;create;update

// Reconcile sends a prompt once and expires undecided requests at their deadline.
func (r *JITAccessRequestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var q jit.JITAccessRequest
	if err := r.APIReader.Get(ctx, req.NamespacedName, &q); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if q.Status.Decision != "" || q.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	if !r.now().Before(q.Spec.ExpiresAt.Time) {
		return ctrl.Result{}, r.finish(ctx, &q, "Expired", 0, 0)
	}
	valid, err := r.validPolicy(ctx, q.Spec)
	if err == nil && !valid {
		return ctrl.Result{}, r.finish(ctx, &q, "Denied", 0, 0)
	}
	if err == nil {
		err = r.notify(ctx, &q)
	}
	// A missing gateway or delivery failure must not back off past the deadline.
	if err != nil {
		log.FromContext(ctx).Error(err, "Cannot deliver approval prompt")
	}
	return ctrl.Result{RequeueAfter: max(time.Millisecond, min(15*time.Second, q.Spec.ExpiresAt.Sub(r.now())))}, nil
}

func (r *JITAccessRequestReconciler) validPolicy(ctx context.Context, s jit.RequestSpec) (bool, error) {
	var p jit.JITAccessPolicy
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: s.PolicyRef.Name}, &p); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return p.DeletionTimestamp == nil && p.UID == s.PolicyRef.UID && p.Generation == s.PolicyRef.Generation &&
		s.Approval.Mode == "Manual" && s.Approval.ApprovalGatewayRef != nil && reflect.DeepEqual(p.Spec.Approval, s.Approval) &&
		p.Spec.ExecutionServiceAccount == s.ExecutionServiceAccount && slices.Contains(p.Spec.Subjects, s.Caller), nil
}

func (r *JITAccessRequestReconciler) notify(ctx context.Context, q *jit.JITAccessRequest) error {
	bot, err := telegram.ForRequest(ctx, r.APIReader, q)
	if err != nil {
		return err
	}
	if bot.Matches(q.Status.TelegramMessage) || !r.now().Before(q.Spec.ExpiresAt.Time) {
		return nil
	}
	msg, err := bot.Send(ctx, q)
	if err != nil {
		return err
	}
	q.Status.TelegramMessage = msg
	return r.Status().Update(ctx, q)
}

// decide runs on the same uncached snapshot the poller authenticated. Recheck the
// policy revision before committing a decision, even if the prompt is still live.
func (r *JITAccessRequestReconciler) decide(ctx context.Context, q *jit.JITAccessRequest, d telegram.Decision) (bool, error) {
	if q.Status.Decision != "" || q.DeletionTimestamp != nil {
		return false, nil
	}
	switch d.Action {
	case "ApprovedOnce", "Denied":
		if d.Minutes != 0 {
			return false, nil
		}
	case "ApprovedTimed":
		if d.Minutes < 1 || d.Minutes > 2880 || !slices.Contains(q.Spec.Approval.AllowedMinutes, d.Minutes) {
			return false, nil
		}
	default:
		return false, nil
	}
	valid, err := r.validPolicy(ctx, q.Spec)
	if err != nil {
		return false, err
	}
	if !valid {
		return false, r.finish(ctx, q, "Denied", 0, 0)
	}
	err = r.finish(ctx, q, d.Action, d.ApproverID, d.Minutes)
	return err == nil && q.Status.Decision == d.Action, err
}

// Status().Update checks resourceVersion so competing decisions cannot overwrite each other.
func (r *JITAccessRequestReconciler) finish(ctx context.Context, q *jit.JITAccessRequest, decision string, user int64, minutes int32) error {
	now := metav1.NewTime(r.now().UTC().Truncate(time.Second))
	if !now.Before(&q.Spec.ExpiresAt) {
		decision, user, minutes = "Expired", 0, 0
	}
	q.Status.Decision, q.Status.ApproverID, q.Status.DecidedAt = decision, user, &now
	if minutes > 0 {
		until := metav1.NewTime(now.Add(time.Duration(minutes) * time.Minute))
		q.Status.ValidUntil = &until
	}
	return r.Status().Update(ctx, q)
}

// SetupWithManager sets up the controller with the Manager.
func (r *JITAccessRequestReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := telegram.SetupWithManager(mgr, r.decide); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&jit.JITAccessRequest{}).
		Complete(r)
}
