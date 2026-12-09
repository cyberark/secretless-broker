package conjur

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/cyberark/conjur-api-go/conjurapi/response"

	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
)

const providerName = "conjur"

func newCredentialFetchError(code providererrors.CredentialFetchCode, format string, args ...any) error {
	return &providererrors.CredentialFetchError{
		Code:     code,
		Provider: providerName,
		Message:  fmt.Sprintf(format, args...),
	}
}

// The messages of the errors below reach the clients of the proxy services,
// so they never include the variable ID, the Conjur login or the appliance
// URL. The caller logs those server-side instead.

// newRetrieveError maps a failed retrieval of a variable to a
// *CredentialFetchError. err is only classified, never wrapped or quoted, so
// no SDK types or strings cross the provider boundary; the caller logs it.
func newRetrieveError(mode authnMode, err error) error {
	purpose := "while retrieving the variable"
	var conjurErr *response.ConjurError
	var certErr *tls.CertificateVerificationError
	var urlErr *url.Error
	switch {
	case errors.As(err, &conjurErr):
		switch {
		case conjurErr.Code == http.StatusUnauthorized:
			return newCredentialFetchError(
				providererrors.ErrAuthFailed,
				"Failed to authenticate with Conjur: %s",
				rejectedCredentialsHint(mode),
			)
		case conjurErr.Code == http.StatusForbidden:
			return newCredentialFetchError(
				providererrors.ErrRetrieveFailed,
				"Conjur variable exists, but access was denied. Check that your Conjur identity "+
					"has been granted execute privilege on the variable.",
			)
		case isVariableNotFound(conjurErr):
			return newCredentialFetchError(
				providererrors.ErrCredentialMissing,
				"The Conjur variable was not found, does not exist or has an empty value. "+
					"Check that the variable path is correct and points to an Conjur variable "+
					"that your role has execute permission over.",
			)
		case isServerUnavailable(conjurErr.Code):
			return newCredentialFetchError(
				providererrors.ErrRetrieveFailed,
				"Conjur failed to return the variable; check that the Conjur server is healthy, "+
					"then retry the request",
			)
		default:
			return newUnexpectedResponseError(purpose)
		}
	case errors.As(err, &certErr):
		return newCertificateError(purpose)
	case errors.As(err, &urlErr):
		return newUnreachableError(purpose)
	default:
		return newUnexpectedResponseError(purpose)
	}
}

// newRefreshError maps a failed refresh of the access token, which precedes every
// retrieval of a variable, to a *CredentialFetchError. Whatever its status, a
// rejection by Conjur is about the credentials, unlike a rejected retrieval:
// Conjur answers the refresh of an expired stored OIDC session with 401 or,
// because the SDK then replays an empty authorization code, 400. Like
// newRetrieveError, it never includes err.
func newRefreshError(mode authnMode, err error) error {
	purpose := "while authenticating"
	var conjurErr *response.ConjurError
	var certErr *tls.CertificateVerificationError
	var urlErr *url.Error
	switch {
	case errors.As(err, &conjurErr):
		switch {
		case isRefreshRejected(err):
			return newCredentialFetchError(
				providererrors.ErrAuthFailed,
				"Failed to authenticate with Conjur: %s",
				rejectedCredentialsHint(mode),
			)
		case isServerUnavailable(conjurErr.Code):
			return newCredentialFetchError(
				providererrors.ErrRetrieveFailed,
				"Conjur failed to issue an access token; check that the Conjur "+
					"server is healthy, then retry the request",
			)
		default:
			return newUnexpectedResponseError(purpose)
		}
	case errors.As(err, &certErr):
		return newCertificateError(purpose)
	case errors.As(err, &urlErr):
		return newUnreachableError(purpose)
	case mode == authnModeTokenFile:
		// Outside an HTTP or network failure, the client fails to read or
		// parse the access token, which in this mode comes from the file.
		return newCredentialFetchError(
			providererrors.ErrRetrieveFailed,
			"the Conjur access token could not be read; "+
				"check that CONJUR_AUTHN_TOKEN_FILE names a file holding a current Conjur access token",
		)
	default:
		return newUnexpectedResponseError(purpose)
	}
}

// isVariableNotFound reports whether conjurErr is Conjur reporting a missing
// variable. Conjur sends a not_found error body with it; a 404 without one
// comes from a wrong appliance URL path or a proxy in front of Conjur.
func isVariableNotFound(conjurErr *response.ConjurError) bool {
	return conjurErr.Code == http.StatusNotFound &&
		conjurErr.Details != nil && conjurErr.Details.Code == "not_found"
}

// isServerUnavailable reports whether status means Conjur could not serve the
// request at the moment, so the same request may succeed when retried.
func isServerUnavailable(status int) bool {
	return status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// rejectedCredentialsHint tells the operator how to fix the credentials Conjur
// rejected in mode.
func rejectedCredentialsHint(mode authnMode) string {
	switch mode {
	case authnModeAPIKey:
		return "check CONJUR_AUTHN_LOGIN and CONJUR_AUTHN_API_KEY"
	case authnModeTokenFile:
		return "check that CONJUR_AUTHN_TOKEN_FILE names a file holding a current Conjur access token"
	case authnModeK8s:
		return "check CONJUR_AUTHN_LOGIN and the Conjur authenticator configured by CONJUR_AUTHN_URL"
	default:
		return "run `conjur login` to authenticate, then retry the request"
	}
}

// newAuthenticateError maps a failed API key login to a *CredentialFetchError.
// Like newRetrieveError, it never includes err.
func newAuthenticateError(err error) error {
	purpose := "while requesting an access token"
	var conjurErr *response.ConjurError
	var certErr *tls.CertificateVerificationError
	var urlErr *url.Error
	switch {
	case errors.As(err, &conjurErr):
		switch {
		case conjurErr.Code == http.StatusUnauthorized:
			return newCredentialFetchError(
				providererrors.ErrAuthFailed,
				"Conjur rejected the API key of the configured login; check CONJUR_AUTHN_LOGIN and CONJUR_AUTHN_API_KEY",
			)
		case isServerUnavailable(conjurErr.Code):
			return newCredentialFetchError(
				providererrors.ErrRetrieveFailed,
				"Conjur failed to issue an access token; check that the Conjur "+
					"server is healthy, then retry the request",
			)
		default:
			return newUnexpectedResponseError(purpose)
		}
	case errors.As(err, &certErr):
		return newCertificateError(purpose)
	case errors.As(err, &urlErr):
		return newUnreachableError(purpose)
	default:
		// Conjur did not reject the API key, so this is not ErrAuthFailed.
		return newUnexpectedResponseError(purpose)
	}
}

// newUnexpectedResponseError is returned when a request fails with neither a
// known HTTP error status nor a network error, e.g. when the response is not a
// valid access token. purpose says what the request was for.
func newUnexpectedResponseError(purpose string) error {
	return newCredentialFetchError(
		providererrors.ErrRetrieveFailed,
		"Conjur returned an unexpected response %s; check that CONJUR_APPLIANCE_URL "+
			"(or appliance_url in .conjurrc) points at the Conjur server",
		purpose,
	)
}

// newUnreachableError is returned when a request fails before Conjur responds,
// e.g. on a connection, TLS handshake or timeout error. purpose says what the
// request was for.
func newUnreachableError(purpose string) error {
	return newCredentialFetchError(
		providererrors.ErrRetrieveFailed,
		"could not connect to Conjur %s; check CONJUR_APPLIANCE_URL (or appliance_url "+
			"in .conjurrc) and network or VPN connectivity",
		purpose,
	)
}

// newCertificateError is returned when the TLS certificate of the Conjur
// server cannot be verified against the configured SSL certificate.
func newCertificateError(purpose string) error {
	return newCredentialFetchError(
		providererrors.ErrRetrieveFailed,
		"could not verify the TLS certificate of Conjur %s; check that CONJUR_SSL_CERTIFICATE "+
			"or CONJUR_CERT_FILE (or cert_file in .conjurrc) holds the certificate of that Conjur server",
		purpose,
	)
}

// newAccessTokenUnsupportedError is returned for the accessToken credential
// in any mode other than API key authentication.
func newAccessTokenUnsupportedError() error {
	return newCredentialFetchError(
		providererrors.ErrAuthFailed,
		"an accessToken credential requires Conjur API key authentication; "+
			"set CONJUR_AUTHN_LOGIN and CONJUR_AUTHN_API_KEY",
	)
}

// newClientConfigError is returned when the client cannot be constructed.
// Construction does no network I/O, so it fails on the configuration: e.g. a
// missing appliance URL or account, or an unusable SSL certificate.
func newClientConfigError() error {
	return newCredentialFetchError(
		providererrors.ErrConfigInvalid,
		"Conjur client could not be created; check CONJUR_APPLIANCE_URL and CONJUR_ACCOUNT "+
			"(or appliance_url and account in .conjurrc) and the Conjur SSL certificate settings "+
			"(CONJUR_SSL_CERTIFICATE or CONJUR_CERT_FILE, or cert_file in .conjurrc)",
	)
}

// newConfigUnreadableError is returned when the .conjurrc exists but the
// provider is not permitted to read it. The SDK error is logged by the caller
// rather than put in the message, so no SDK strings cross the provider
// boundary. The path is operator-side configuration, not client-influenced.
func newConfigUnreadableError(path string) error {
	return newCredentialFetchError(
		providererrors.ErrConfigInvalid,
		"Conjur configuration file %s is not readable; check its permissions, "+
			"or point CONJURRC at a file Secretless can read",
		displayPath(path),
	)
}

// newConfigYAMLError is returned when the .conjurrc cannot be parsed. The
// parser's message, with its line and column, is logged by the caller only.
func newConfigYAMLError(path string) error {
	return newCredentialFetchError(
		providererrors.ErrConfigInvalid,
		"Conjur configuration file %s is not valid YAML; fix it, "+
			"or point CONJURRC at a valid file",
		displayPath(path),
	)
}

// newConfigProblemsError is returned when the loaded configuration has missing
// or unusable settings. Each problem names the .conjurrc key and the
// environment variable that would fix it; none repeats a configured value. A
// missing .conjurrc is named first, because it is why the settings are missing.
func newConfigProblemsError(path string, fileExists bool, problems []string) error {
	prefix := ""
	if !fileExists {
		prefix = "no .conjurrc found at " + displayPath(path) + "; "
	}
	return newCredentialFetchError(
		providererrors.ErrConfigInvalid,
		"Conjur configuration is invalid: %s%s",
		prefix,
		strings.Join(problems, "; "),
	)
}

// newAuthnURLError is returned in the Kubernetes authenticator mode when
// CONJUR_AUTHN_URL is not https://. The URL is not repeated in the message.
func newAuthnURLError() error {
	return newCredentialFetchError(
		providererrors.ErrConfigInvalid,
		"CONJUR_AUTHN_URL must use https:// so that the authenticator's credentials "+
			"are not sent in clear text",
	)
}

// newSessionError is returned in the environment (P4) mode, when it reads a
// session stored by `conjur login`, if the client cannot be constructed or
// Conjur rejects its session. Typically no session
// was stored by `conjur login`, or it has expired. The provider picks up a
// fresh session on the next request without a restart.
func newSessionError() error {
	return &providererrors.CredentialFetchError{
		Code:     providererrors.ErrAuthFailed,
		Provider: providerName,
		Message: "no valid Conjur session was found, or it has expired; run `conjur login` " +
			"to authenticate, then retry the request (if you don't use a login session, check " +
			"the CONJUR_* settings); see the Secretless log for the cause",
	}
}

// isSessionRejected reports whether err, from retrieving a secret with a freshly
// refreshed access token, is Conjur rejecting that token (e.g. it was revoked
// since): it answers 401. Other statuses, including 400, concern the request or
// the secret.
func isSessionRejected(err error) bool {
	var conjurErr *response.ConjurError
	if !errors.As(err, &conjurErr) {
		return false
	}
	return conjurErr.Code == http.StatusUnauthorized
}

// isRefreshRejected reports whether err, from refreshing the access token, is
// Conjur rejecting the credentials: 401, or 400, which is how it answers a
// refresh with an expired stored OIDC session. Other failures say nothing about
// the credentials: Conjur being unreachable or answering 5xx, or a failure inside
// the SDK.
func isRefreshRejected(err error) bool {
	var conjurErr *response.ConjurError
	if !errors.As(err, &conjurErr) {
		return false
	}
	return conjurErr.Code == http.StatusUnauthorized || conjurErr.Code == http.StatusBadRequest
}

// newK8sAuthenticateError is returned when the Kubernetes authenticator cannot
// obtain an access token from Conjur, when the token cannot be loaded from the
// K8s token file, or when the provider was closed (shutdown or config reload)
// during initialisation; in the last case the operator hint does not apply and
// the logged WARN identifies the cause. The cause is logged by the caller, so
// no SDK strings cross the provider boundary.
func newK8sAuthenticateError() error {
	return newCredentialFetchError(
		providererrors.ErrAuthFailed,
		"the Conjur Kubernetes authenticator could not obtain an access token; check "+
			"CONJUR_AUTHN_LOGIN and the Conjur authenticator configured by CONJUR_AUTHN_URL",
	)
}
