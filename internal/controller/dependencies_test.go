package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

func TestPendingDependencyWatches(t *testing.T) {
	r := fixture(t)
	q := request(t, r)
	done := q.DeepCopy()
	done.Name = "done"
	done.Status.Decision = "Denied"
	deleting := q.DeepCopy()
	deleting.Name = "deleting"
	deleting.Finalizers = []string{"test.example/finalizer"}
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	other := q.DeepCopy()
	other.Namespace = "other"
	unrelated := q.DeepCopy()
	unrelated.Name = "unrelated"
	unrelated.Spec.PolicyRef.Name = "different"
	unrelated.Spec.Approval.ApprovalGatewayRef = nil
	r.Client = fake.NewClientBuilder().WithScheme(r.Scheme()).WithObjects(q, done, deleting, other, unrelated).
		WithIndex(q, policyIndex, pendingDependency(policyIndex)).WithIndex(q, gatewayIndex, pendingDependency(gatewayIndex)).Build()
	gateway := &jit.JITApprovalGateway{ObjectMeta: metav1.ObjectMeta{Name: "team", Namespace: q.Namespace}}
	policy := &jit.JITAccessPolicy{ObjectMeta: metav1.ObjectMeta{Name: "edit"}}
	require.Equal(t, []ctrl.Request{req}, r.dependents(t.Context(), gateway))
	require.ElementsMatch(t, []ctrl.Request{req, {NamespacedName: client.ObjectKeyFromObject(other)}}, r.dependents(t.Context(), policy))
}
