package v1alpha1

type NameRef struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// ServiceAccount identifies an account by exact namespace and name.
type ServiceAccount struct {
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// +kubebuilder:validation:XValidation:rule="self.mode != 'Manual' || has(self.approvalGatewayRef)",message="Manual approval requires a gateway"
type Approval struct {
	// +kubebuilder:validation:Enum=Auto;Manual
	Mode string `json:"mode"`
	// ApprovalGatewayRef resolves in the proxy namespace.
	ApprovalGatewayRef *NameRef `json:"approvalGatewayRef,omitempty"`
	// AllowedMinutes lists the timed approval options in minutes. Omit to allow only one-time approval.
	// +kubebuilder:validation:MaxItems=5
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=2880
	AllowedMinutes []int32 `json:"allowedMinutes,omitempty"`
}
