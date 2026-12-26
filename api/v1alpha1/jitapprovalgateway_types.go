package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type Telegram struct {
	// BotTokenSecretRef selects the bot token from a Secret in the gateway namespace.
	// +kubebuilder:validation:XValidation:rule="has(self.name) && self.name != '' && self.key != ''",message="Secret name and key are required"
	// +kubebuilder:validation:XValidation:rule="!has(self.optional) || !self.optional",message="The bot token cannot be optional"
	BotTokenSecretRef corev1.SecretKeySelector `json:"botTokenSecretRef"`
	ChatID            int64                    `json:"chatID"`
	// +kubebuilder:validation:MinItems=1
	ApproverIDs []int64 `json:"approverIDs"`
}

// GatewaySpec selects exactly one provider by its configuration key.
// +kubebuilder:validation:MinProperties=1
// +kubebuilder:validation:MaxProperties=1
type GatewaySpec struct {
	Telegram *Telegram `json:"telegram,omitempty"`
}

// +kubebuilder:object:root=true
type JITApprovalGateway struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              GatewaySpec `json:"spec"`
}

// +kubebuilder:object:root=true
type JITApprovalGatewayList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []JITApprovalGateway `json:"items"`
}
