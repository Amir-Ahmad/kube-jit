// Package approval defines the contract between approval providers and the request controller.
package approval

import (
	"context"
	"errors"

	"sigs.k8s.io/controller-runtime/pkg/client"

	jit "github.com/Amir-Ahmad/kube-jit/api/v1alpha1"
)

// Provider delivers prompts for a single configured gateway. Inbound events
// are registered separately so providers can use polling, webhooks, etc.
type Provider interface {
	// Matches checks the provider and current delivery destination, not just the message ID.
	Matches(*jit.PromptReceipt) bool
	Send(context.Context, *jit.JITAccessRequest) (*jit.PromptReceipt, error)
	// Disable invalidates a duplicate prompt that lost the status write race.
	Disable(context.Context, *jit.PromptReceipt) error
}

// Resolver configures the provider selected by a live gateway, using an uncached reader for credentials.
type Resolver func(context.Context, client.Reader, *jit.JITApprovalGateway) (Provider, error)

// Decision is an authenticated selection, not yet authorized by policy.
type Decision struct {
	Action     string
	ApproverID string // provider:local-identity
	Minutes    int32
}

// DecisionHandler must receive the same uncached request snapshot the provider
// authenticated against the live gateway, credentials and exact prompt receipt.
// It reports whether the decision was accepted. Errors are retryable.
type DecisionHandler func(context.Context, *jit.JITAccessRequest, Decision) (bool, error)

// GatewayForRequest loads the referenced gateway in the request's namespace.
func GatewayForRequest(ctx context.Context, reader client.Reader, q *jit.JITAccessRequest) (*jit.JITApprovalGateway, error) {
	ref := q.Spec.Approval.ApprovalGatewayRef
	if ref == nil {
		return nil, errors.New("missing approval gateway reference")
	}
	var gateway jit.JITApprovalGateway
	if err := reader.Get(ctx, client.ObjectKey{Namespace: q.Namespace, Name: ref.Name}, &gateway); err != nil {
		return nil, err
	}
	if gateway.DeletionTimestamp != nil {
		return nil, errors.New("approval gateway is terminating")
	}
	return &gateway, nil
}
