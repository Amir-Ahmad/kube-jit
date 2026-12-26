package v1alpha1

import (
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
)

func TestMatchesCaller(t *testing.T) {
	s := RequestSpec{Caller: ServiceAccount{Namespace: "ns", Name: "caller"}, CallerUID: "original"}
	review := authenticationv1.TokenReviewStatus{Authenticated: true, User: authenticationv1.UserInfo{Username: "system:serviceaccount:ns:caller", UID: "original"}}
	if !s.MatchesCaller(review) {
		t.Fatal("authenticated caller rejected")
	}
	for _, change := range []func(*authenticationv1.TokenReviewStatus){
		func(r *authenticationv1.TokenReviewStatus) { r.User.UID = "recreated" },
		func(r *authenticationv1.TokenReviewStatus) { r.User.Username = "system:serviceaccount:other:caller" },
		func(r *authenticationv1.TokenReviewStatus) { r.Authenticated = false },
		func(r *authenticationv1.TokenReviewStatus) { r.Error = "failed" },
	} {
		other := review
		change(&other)
		if s.MatchesCaller(other) {
			t.Errorf("accepted mismatched identity: %+v", other)
		}
	}
	s.CallerUID, review.User.UID = "", ""
	if s.MatchesCaller(review) {
		t.Fatal("accepted missing identity")
	}
}
