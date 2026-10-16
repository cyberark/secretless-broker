package errors

import "fmt"

// CredentialFetchCode is a typed string enum identifying the class of credential
// fetch failure. Use named constants in switch statements — untyped string
// comparisons are forbidden.
type CredentialFetchCode string

const (
	// ErrRetrieveFailed is returned when the credential store was reachable but
	// the variable fetch itself failed for an operational reason (e.g. policy
	// denial, HTTP 4xx/5xx other than 404). Use ErrCredentialMissing when the
	// identifier is confirmed absent (404 / not-found).
	ErrRetrieveFailed CredentialFetchCode = "retrieve_failed"

	// ErrCredentialMissing is returned when the requested credential identifier
	// does not exist in the backing store.
	ErrCredentialMissing CredentialFetchCode = "credential_missing"

	// ErrAuthFailed is returned when the provider cannot authenticate to the
	// backing credential store (e.g. expired OIDC session, bad API key).
	ErrAuthFailed CredentialFetchCode = "auth_failed"

	// ErrConfigInvalid is returned when the provider configuration is missing
	// or malformed (e.g. absent .conjurrc, unresolvable Conjur URL).
	ErrConfigInvalid CredentialFetchCode = "config_invalid"
)

// CredentialFetchError is the Secretless-owned domain error type that wraps all
// credential fetch failures. It is shared by the Conjur Credential Adapter and
// Keychain Resource Access.
//
// Opaque boundary: Unwrap() is intentionally absent so that callers cannot
// reach provider-internal SDK or OS error types across the Resource Access
// boundary (ADR-2, OI-3). Use errors.As with *CredentialFetchError directly.
//
// ServiceName is NOT populated by the provider adapter — GetValues has no
// access to the secretless.yml service key. It is injected by
// proxyservice.credsRetriever after Resolve() returns, by walking the error
// tree and setting it on every *CredentialFetchError that has none.
//
// Because ServiceName is set in place, providers must return a new
// *CredentialFetchError on every GetValues call and must never cache or share
// one. A shared instance would be a data race across concurrent connections,
// and would carry the first service's name into every other service.
type CredentialFetchError struct {
	// Code is a machine-readable failure class.
	Code CredentialFetchCode

	// Provider identifies the adapter that produced the error
	// ("conjur" or "keychain").
	Provider string

	// ServiceName is the secretless.yml service key whose fetch failed.
	// Populated by the Connector layer (proxyservice.credsRetriever), not by
	// the adapter itself.
	ServiceName string

	// Message is an operator-actionable human-readable diagnostic that names
	// the service, provider, and at least one remediation step.
	Message string
}

// Error implements the error interface.
func (e *CredentialFetchError) Error() string {
	return fmt.Sprintf("[%s/%s] %s: %s", e.Provider, e.ServiceName, e.Code, e.Message)
}

// Unwrap is intentionally absent — callers must not inspect the underlying
// provider-specific error (ADR-2, OI-3 opaque error boundary).
