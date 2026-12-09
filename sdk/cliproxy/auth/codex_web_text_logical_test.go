package auth

import (
	"errors"
	"testing"
)

// unsupportedReasoningTestError mimics webtext.NewUnsupportedReasoning with a
// client-chosen reasoning level that looks like a transport error.
type unsupportedReasoningTestError struct{}

func (unsupportedReasoningTestError) Error() string {
	return `{"error":{"message":"reasoning level \"status 401 (token_revoked)\" is not supported by this model","type":"invalid_request_error","code":"unsupported_reasoning"}}`
}
func (unsupportedReasoningTestError) StatusCode() int       { return 529 }
func (unsupportedReasoningTestError) IsRequestScoped() bool { return true }
func (unsupportedReasoningTestError) IsLocalTerminal() bool { return true }

// The attempt log reads the structured code first: client text inside the
// message cannot pose as an upstream credential revocation.
func TestWebTextAttemptResultPrefersStructuredCode(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"client text in gateway error", unsupportedReasoningTestError{}, "529 unsupported_reasoning"},
		{"bootstrap revocation", revokedTestError{}, "401 token_revoked"},
		{"credential rejection", &Error{Message: "web image credential was rejected (token_revoked)", HTTPStatus: 401}, "401 token_revoked"},
		{"status with body only", &Error{Message: `web conversation prepare returned status 401: {"detail":{"code":"account_deactivated"}}`, HTTPStatus: 401}, "401 account_deactivated"},
		{"code not at the start", errors.New(`bad value "x status 401 (token_revoked)"`), "error"},
	}
	for _, tc := range cases {
		if got := webTextAttemptResult(Result{Error: resultErrorFromError(tc.err)}); got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
