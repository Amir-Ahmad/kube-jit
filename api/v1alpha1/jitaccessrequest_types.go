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

// EditDiff is an advisory comparison for PUT or the requested operations for PATCH.
type EditDiff struct {
	// +kubebuilder:validation:Enum=Hidden;Unavailable;Apply
	Notice    string        `json:"notice,omitempty"`
	Changes   []FieldChange `json:"changes,omitempty"`
	Truncated bool          `json:"truncated,omitempty"`
}

// FieldChange uses JSON Pointer paths and JSON-encoded values. An omitted
// value is unknown or absent, distinct from the JSON literal null.
type FieldChange struct {
	Op     string `json:"op"`
	Path   string `json:"path"`
	From   string `json:"from,omitempty"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
}

// RequestSpec records the operation and optional non-Secret field changes.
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
	RequestSHA256 string    `json:"requestSHA256"`
	EditPreview   *EditDiff `json:"editPreview,omitempty"`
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

// PromptReceipt binds callbacks to one delivered prompt. IDs are opaque to the
// controller and must not contain credentials.
type PromptReceipt struct {
	// +kubebuilder:validation:MinLength=1
	Provider      string `json:"provider"`
	AccountID     string `json:"accountID,omitempty"`
	DestinationID string `json:"destinationID,omitempty"`
	// +kubebuilder:validation:MinLength=1
	MessageID string `json:"messageID"`
}

// +kubebuilder:validation:XValidation:rule="has(self.validUntil) == (has(self.decision) && self.decision == 'ApprovedTimed')",message="Only timed approvals require validUntil"
type RequestStatus struct {
	Prompt *PromptReceipt `json:"prompt,omitempty"`
	// An empty decision is pending. Only ApprovedTimed grants access beyond this request.
	// +kubebuilder:validation:Enum=ApprovedOnce;ApprovedTimed;Denied;Expired
	Decision string `json:"decision,omitempty"`
	// ApproverID is a provider-qualified identity, for example telegram:44.
	ApproverID string       `json:"approverID,omitempty"`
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
