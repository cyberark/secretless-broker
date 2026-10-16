package errors

import (
	"errors"
	"fmt"
	"testing"
)

// TestCredentialFetchCodeConstants verifies that every declared constant has
// the exact string value specified by the design (DD §Data Contracts). Any
// typo here would silently break exhaustive switch coverage and log parsing.
func TestCredentialFetchCodeConstants(t *testing.T) {
	cases := []struct {
		constant CredentialFetchCode
		want     string
	}{
		{ErrRetrieveFailed, "retrieve_failed"},
		{ErrCredentialMissing, "credential_missing"},
		{ErrAuthFailed, "auth_failed"},
		{ErrConfigInvalid, "config_invalid"},
	}

	for _, tc := range cases {
		t.Run(string(tc.constant), func(t *testing.T) {
			if got := string(tc.constant); got != tc.want {
				t.Errorf("CredentialFetchCode constant: got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCredentialFetchError_Error verifies the Error() format string defined in
// the design: "[provider/service] code: message".
func TestCredentialFetchError_Error(t *testing.T) {
	cases := []struct {
		name string
		err  *CredentialFetchError
		want string
	}{
		{
			name: "all fields populated",
			err: &CredentialFetchError{
				Code:        ErrRetrieveFailed,
				Provider:    "conjur",
				ServiceName: "my-service",
				Message:     "variable not found; check Conjur policy",
			},
			want: "[conjur/my-service] retrieve_failed: variable not found; check Conjur policy",
		},
		{
			name: "empty ServiceName (pre-injection state)",
			err: &CredentialFetchError{
				Code:     ErrAuthFailed,
				Provider: "conjur",
				Message:  "run conjur login",
			},
			want: "[conjur/] auth_failed: run conjur login",
		},
		{
			name: "keychain provider",
			err: &CredentialFetchError{
				Code:        ErrCredentialMissing,
				Provider:    "keychain",
				ServiceName: "jenkins",
				Message:     "no keychain item named jenkins-api-key",
			},
			want: "[keychain/jenkins] credential_missing: no keychain item named jenkins-api-key",
		},
		{
			name: "config invalid",
			err: &CredentialFetchError{
				Code:        ErrConfigInvalid,
				Provider:    "conjur",
				ServiceName: "svc",
				Message:     ".conjurrc not found; create one pointing at your Conjur server",
			},
			want: "[conjur/svc] config_invalid: .conjurrc not found; create one pointing at your Conjur server",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.Error(); got != tc.want {
				t.Errorf("Error(): got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCredentialFetchError_ImplementsError verifies that *CredentialFetchError
// satisfies the stdlib error interface at compile time and that the value
// returned from Error() is non-empty for a fully-populated struct.
func TestCredentialFetchError_ImplementsError(t *testing.T) {
	var _ error = (*CredentialFetchError)(nil)

	e := &CredentialFetchError{
		Code:        ErrRetrieveFailed,
		Provider:    "conjur",
		ServiceName: "db",
		Message:     "access denied",
	}
	if e.Error() == "" {
		t.Error("Error() returned empty string for populated CredentialFetchError")
	}
}

// TestCredentialFetchError_OpaqueToErrorsAs verifies that Unwrap() is absent
// (opaque error boundary, ADR-2 / OI-3): errors.As must return false when
// asked for any concrete inner type.
func TestCredentialFetchError_OpaqueToErrorsAs(t *testing.T) {
	e := &CredentialFetchError{
		Code:     ErrAuthFailed,
		Provider: "conjur",
		Message:  "session expired",
	}

	// Wrap in a stdlib fmt error so errors.As has a non-trivial chain to walk.
	wrapped := fmt.Errorf("outer: %w", e)

	// errors.As SHOULD find the *CredentialFetchError itself — that is correct
	// and required (callers use this to inject ServiceName).
	var cfe *CredentialFetchError
	if !errors.As(wrapped, &cfe) {
		t.Error("errors.As failed to find *CredentialFetchError in the chain — callers need this")
	}

	// errors.As must NOT find any inner error beyond *CredentialFetchError
	// because Unwrap() is absent on CredentialFetchError.
	if _, ok := any(e).(interface{ Unwrap() error }); ok {
		t.Error("CredentialFetchError must not implement Unwrap() — opaque error boundary (ADR-2, OI-3)")
	}
}

// TestCredentialFetchError_NoUnwrap verifies that *CredentialFetchError does
// not implement the Unwrap() error interface at all (no Unwrap method →
// opaque boundary is preserved).
func TestCredentialFetchError_NoUnwrap(t *testing.T) {
	e := &CredentialFetchError{
		Code:     ErrRetrieveFailed,
		Provider: "keychain",
		Message:  "item not found",
	}
	// Check for the presence of the method itself, not its return value.
	// A nil-returning Unwrap() would still break the opaque boundary contract.
	if _, ok := any(e).(interface{ Unwrap() error }); ok {
		t.Error("CredentialFetchError must not implement Unwrap() — opaque error boundary (ADR-2, OI-3)")
	}
}
