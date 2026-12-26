// +kubebuilder:object:generate=true
// +groupName=kube-jit.amir-ahmad.github.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var GroupVersion = schema.GroupVersion{Group: "kube-jit.amir-ahmad.github.io", Version: "v1alpha1"}

func AddToScheme(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion,
		&JITAccessPolicy{}, &JITAccessPolicyList{},
		&JITApprovalGateway{}, &JITApprovalGatewayList{},
		&JITAccessRequest{}, &JITAccessRequestList{},
	)
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
