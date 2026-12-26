package controller

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/source"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
	"github.com/Amir-Ahmad/kube-jit/internal/approval"
)

// JITAccessRequestReconciler reconciles manual access requests.
type JITAccessRequestReconciler struct {
	client.Client
	APIReader client.Reader
	Resolve   approval.Resolver
	Retention time.Duration
	clock     func() time.Time
}

func (r *JITAccessRequestReconciler) now() time.Time {
	if r.clock != nil {
		return r.clock()
	}
	return time.Now()
}

// +kubebuilder:rbac:groups=kube-jit.amir-ahmad.github.io,resources=jitaccesspolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create
// +kubebuilder:rbac:groups=kube-jit.amir-ahmad.github.io,namespace=kube-jit,resources=jitaccessrequests,verbs=create;get;list;watch;delete
// +kubebuilder:rbac:groups=kube-jit.amir-ahmad.github.io,namespace=kube-jit,resources=jitaccessrequests/status,verbs=update
// +kubebuilder:rbac:groups=kube-jit.amir-ahmad.github.io,namespace=kube-jit,resources=jitapprovalgateways,verbs=get;list;watch
// +kubebuilder:rbac:groups="",namespace=kube-jit,resources=secrets,verbs=get
// +kubebuilder:rbac:groups="",namespace=kube-jit,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=coordination.k8s.io,namespace=kube-jit,resources=leases,verbs=get;create;update

// Reconcile delivers approval prompts and schedules decision and retention deadlines.
func (r *JITAccessRequestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var q jit.JITAccessRequest
	if err := r.Get(ctx, req.NamespacedName, &q); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if q.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	if q.Status.Decision != "" {
		return r.cleanup(ctx, &q)
	}
	if !r.now().Before(q.Spec.ExpiresAt.Time) {
		return ctrl.Result{}, r.finish(ctx, &q, "Expired", "", 0)
	}
	valid, err := r.validPolicy(ctx, q.Spec)
	if err == nil && !valid {
		return ctrl.Result{}, r.finish(ctx, &q, "Denied", "", 0)
	}
	if err == nil {
		err = r.notify(ctx, &q)
	}
	// Successfully delivered prompts only need their deadline and dependency events.
	after := q.Spec.ExpiresAt.Sub(r.now())
	if err != nil {
		log.FromContext(ctx).Error(err, "Cannot deliver approval prompt")
		after = min(15*time.Second, after)
	}
	return ctrl.Result{RequeueAfter: max(time.Millisecond, after)}, nil
}

func (r *JITAccessRequestReconciler) cleanup(ctx context.Context, q *jit.JITAccessRequest) (ctrl.Result, error) {
	if r.Retention <= 0 || q.Status.DecidedAt == nil {
		return ctrl.Result{}, nil
	}
	end := q.Status.DecidedAt.Time
	switch q.Status.Decision {
	case "ApprovedTimed":
		if q.Status.ValidUntil == nil {
			return ctrl.Result{}, nil
		}
		end = q.Status.ValidUntil.Time
	case "ApprovedOnce":
		// No consumption marker: keep the whole original request window.
		end = q.Spec.ExpiresAt.Time
	}
	if wait := end.Add(r.Retention).Sub(r.now()); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	err := r.Delete(ctx, q, client.Preconditions{UID: &q.UID, ResourceVersion: &q.ResourceVersion})
	return ctrl.Result{}, client.IgnoreNotFound(err)
}

func (r *JITAccessRequestReconciler) validPolicy(ctx context.Context, s jit.RequestSpec) (bool, error) {
	var p jit.JITAccessPolicy
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: s.PolicyRef.Name}, &p); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return s.CallerUID != "" && p.DeletionTimestamp == nil && p.UID == s.PolicyRef.UID && p.Generation == s.PolicyRef.Generation &&
		s.Approval.Mode == "Manual" && s.Approval.ApprovalGatewayRef != nil && reflect.DeepEqual(p.Spec.Approval, s.Approval) &&
		p.Spec.ExecutionServiceAccount == s.ExecutionServiceAccount && slices.Contains(p.Spec.Subjects, s.Caller), nil
}

func (r *JITAccessRequestReconciler) notify(ctx context.Context, cached *jit.JITAccessRequest) error {
	gateway, err := approval.GatewayForRequest(ctx, r.APIReader, cached)
	if err != nil {
		return err
	}
	provider, err := r.Resolve(ctx, r.APIReader, gateway)
	if err != nil {
		return err
	}
	if provider.Matches(cached.Status.Prompt) {
		return nil
	}
	// Unlike status writes and deletes, an external send has no resourceVersion
	// precondition. Refresh first; the validated spec is immutable for this UID.
	q := &jit.JITAccessRequest{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(cached), q); err != nil {
		return client.IgnoreNotFound(err)
	}
	if q.UID != cached.UID || q.DeletionTimestamp != nil || q.Status.Decision != "" ||
		provider.Matches(q.Status.Prompt) || !r.now().Before(q.Spec.ExpiresAt.Time) {
		return nil
	}
	receipt, err := provider.Send(ctx, q)
	if err != nil {
		return err
	}
	if receipt == nil || !provider.Matches(receipt) {
		return errors.New("provider returned an invalid prompt receipt")
	}
	// Retry only the Kubernetes write, never the external send. A concurrent
	// decision or another sender's receipt must win over our stale snapshot.
	previous := q.Status.Prompt
	current := q.DeepCopy()
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if current == nil {
			current = &jit.JITAccessRequest{}
			if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(q), current); err != nil {
				return err
			}
		}
		if current.UID != q.UID || current.DeletionTimestamp != nil || current.Status.Decision != "" ||
			!reflect.DeepEqual(current.Status.Prompt, previous) || !r.now().Before(current.Spec.ExpiresAt.Time) {
			return nil
		}
		current.Status.Prompt = receipt
		err := r.Status().Update(ctx, current)
		if err != nil {
			current = nil
		}
		return err
	})
	// A lost response can mean the write succeeded. Don't disable a prompt
	// unless we know it isn't the recorded one.
	if err != nil {
		current = &jit.JITAccessRequest{}
		if getErr := r.APIReader.Get(ctx, client.ObjectKeyFromObject(q), current); getErr != nil && !apierrors.IsNotFound(getErr) {
			return err
		}
	}
	if reflect.DeepEqual(current.Status.Prompt, receipt) {
		return nil
	}
	if disableErr := provider.Disable(ctx, receipt); disableErr != nil {
		log.FromContext(ctx).Error(disableErr, "Cannot disable unrecorded approval prompt")
	}
	return err
}

// Decide rechecks policy on the same uncached request snapshot the provider authenticated.
func (r *JITAccessRequestReconciler) Decide(ctx context.Context, q *jit.JITAccessRequest, d approval.Decision) (bool, error) {
	provider, user, _ := strings.Cut(d.ApproverID, ":")
	if q.Status.Decision != "" || q.DeletionTimestamp != nil || q.Status.Prompt == nil ||
		provider == "" || provider != q.Status.Prompt.Provider || user == "" {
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
		return false, r.finish(ctx, q, "Denied", "", 0)
	}
	err = r.finish(ctx, q, d.Action, d.ApproverID, d.Minutes)
	return err == nil && q.Status.Decision == d.Action, err
}

// Status().Update checks resourceVersion so competing decisions cannot overwrite each other.
func (r *JITAccessRequestReconciler) finish(ctx context.Context, q *jit.JITAccessRequest, decision, user string, minutes int32) error {
	now := metav1.NewTime(r.now().UTC().Truncate(time.Second))
	if !now.Before(&q.Spec.ExpiresAt) {
		decision, user, minutes = "Expired", "", 0
	}
	q.Status.Decision, q.Status.ApproverID, q.Status.DecidedAt = decision, user, &now
	if minutes > 0 {
		until := metav1.NewTime(now.Add(time.Duration(minutes) * time.Minute))
		q.Status.ValidUntil = &until
	}
	return r.Status().Update(ctx, q)
}

const policyIndex, gatewayIndex = "pendingPolicy", "pendingGateway"

func pendingDependency(field string) client.IndexerFunc {
	return func(obj client.Object) []string {
		q := obj.(*jit.JITAccessRequest)
		if q.Status.Decision != "" || q.DeletionTimestamp != nil {
			return nil
		}
		if field == policyIndex {
			return []string{q.Spec.PolicyRef.Name}
		}
		if ref := q.Spec.Approval.ApprovalGatewayRef; ref != nil {
			return []string{ref.Name}
		}
		return nil
	}
}

func (r *JITAccessRequestReconciler) dependents(ctx context.Context, obj client.Object) []ctrl.Request {
	field := policyIndex
	if _, ok := obj.(*jit.JITApprovalGateway); ok {
		field = gatewayIndex
	}
	var requests jit.JITAccessRequestList
	if err := r.List(ctx, &requests, client.InNamespace(obj.GetNamespace()), client.MatchingFields{field: obj.GetName()}); err != nil {
		log.FromContext(ctx).Error(err, "Cannot list pending requests for dependency")
		return nil
	}
	keys := make([]ctrl.Request, len(requests.Items))
	for i := range requests.Items {
		keys[i].NamespacedName = client.ObjectKeyFromObject(&requests.Items[i])
	}
	return keys
}

// SetupWithManager sets up the controller with the Manager.
func (r *JITAccessRequestReconciler) SetupWithManager(mgr ctrl.Manager, rotated <-chan event.GenericEvent) error {
	if r.Resolve == nil {
		return errors.New("missing approval provider resolver")
	}
	for _, field := range []string{policyIndex, gatewayIndex} {
		if err := mgr.GetFieldIndexer().IndexField(context.Background(), &jit.JITAccessRequest{}, field, pendingDependency(field)); err != nil {
			return err
		}
	}
	dependents := handler.EnqueueRequestsFromMapFunc(r.dependents)
	return ctrl.NewControllerManagedBy(mgr).
		For(&jit.JITAccessRequest{}).
		Watches(&jit.JITAccessPolicy{}, dependents).
		Watches(&jit.JITApprovalGateway{}, dependents).
		WatchesRawSource(source.Channel(rotated, &handler.EnqueueRequestForObject{})).
		Complete(r)
}
