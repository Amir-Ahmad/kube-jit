package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

type PolicySpec struct {
	// +kubebuilder:validation:MinItems=1
	Subjects []ServiceAccount `json:"subjects"`
	// ExecutionServiceAccount references an existing account whose RBAC determines the policy's scope.
	ExecutionServiceAccount ServiceAccount `json:"executionServiceAccount"`
	Approval                Approval       `json:"approval"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
type JITAccessPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PolicySpec `json:"spec"`
}

// +kubebuilder:object:root=true
type JITAccessPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []JITAccessPolicy `json:"items"`
}
