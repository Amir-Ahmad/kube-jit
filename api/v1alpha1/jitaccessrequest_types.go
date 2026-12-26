package v1alpha1

import (
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// PolicyRef pins a decision to one revision of one policy.
type PolicyRef struct {
	// +kubebuilder:validation:MinLength=1
	Name       string    `json:"name"`
	UID        types.UID `json:"uid"`
	Generation int64     `json:"generation"`
}

// RequestSpec records the operation without storing credentials or request bodies.
type RequestSpec struct {
	Caller ServiceAccount `json:"caller"`
	// CallerUID is the authenticated ServiceAccount UID from TokenReview.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	CallerUID               types.UID      `json:"callerUID"`
	PolicyRef               PolicyRef      `json:"policyRef"`
	ExecutionServiceAccount ServiceAccount `json:"executionServiceAccount"`
	Approval                Approval       `json:"approval"`
	Method                  string         `json:"method"`
	Verb                    string         `json:"verb"`
	Path                    string         `json:"path"`
	// RequestSHA256 covers method, request URI, forwarded operation headers and exact body bytes.
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	RequestSHA256 string `json:"requestSHA256"`
	// ExpiresAt is the deadline for a decision, not the end of a timed grant.
	ExpiresAt metav1.Time `json:"expiresAt"`
}

// MatchesCaller checks the identity binding of a one-time or timed approval.
// Consumers must pass the current TokenReview result, not the request creator's identity.
func (s *RequestSpec) MatchesCaller(review authenticationv1.TokenReviewStatus) bool {
	return review.Authenticated && review.Error == "" && s.CallerUID != "" &&
		string(s.CallerUID) == review.User.UID &&
		review.User.Username == "system:serviceaccount:"+s.Caller.Namespace+":"+s.Caller.Name
}

// TelegramMessage binds callbacks to the prompt sent for this request.
type TelegramMessage struct {
	BotID     int64 `json:"botID"`
	ChatID    int64 `json:"chatID"`
	MessageID int64 `json:"messageID"`
}

// +kubebuilder:validation:XValidation:rule="has(self.validUntil) == (has(self.decision) && self.decision == 'ApprovedTimed')",message="Only timed approvals require validUntil"
type RequestStatus struct {
	TelegramMessage *TelegramMessage `json:"telegramMessage,omitempty"`
	// An empty decision is pending. Only ApprovedTimed grants access beyond this request.
	// +kubebuilder:validation:Enum=ApprovedOnce;ApprovedTimed;Denied;Expired
	Decision   string       `json:"decision,omitempty"`
	ApproverID int64        `json:"approverID,omitempty"`
	DecidedAt  *metav1.Time `json:"decidedAt,omitempty"`
	// ValidUntil is the exclusive end of a timed grant.
	ValidUntil *metav1.Time `json:"validUntil,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Caller",type=string,JSONPath=".spec.caller.name"
// +kubebuilder:printcolumn:name="Decision",type=string,JSONPath=".status.decision"
type JITAccessRequest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Request is immutable"
	Spec   RequestSpec   `json:"spec"`
	Status RequestStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type JITAccessRequestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []JITAccessRequest `json:"items"`
}
