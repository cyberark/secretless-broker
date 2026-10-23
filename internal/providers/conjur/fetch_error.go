package conjur

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"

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

// newRetrieveError maps a failed retrieval of variableID to a
// *CredentialFetchError. err is only classified, never wrapped or quoted, so
// no SDK types or strings cross the provider boundary; the caller logs it.
func newRetrieveError(variableID, applianceURL string, mode authnMode, err error) error {
	purpose := fmt.Sprintf("while retrieving variable '%s'", variableID)
	var conjurErr *response.ConjurError
	var certErr *tls.CertificateVerificationError
	var urlErr *url.Error
	switch {
	case errors.As(err, &conjurErr):
		switch {
		case conjurErr.Code == http.StatusUnauthorized:
			return newCredentialFetchError(
				providererrors.ErrAuthFailed,
				"Conjur rejected the credentials of the Secretless identity while retrieving variable '%s'; %s",
				variableID, rejectedCredentialsHint(mode),
			)
		case conjurErr.Code == http.StatusForbidden:
			return newCredentialFetchError(
				providererrors.ErrRetrieveFailed,
				"Conjur denied access to variable '%s'; grant the Conjur identity used by "+
					"Secretless the execute privilege on it in Conjur policy",
				variableID,
			)
		case isVariableNotFound(conjurErr):
			return newCredentialFetchError(
				providererrors.ErrCredentialMissing,
				"Conjur variable '%s' was not found or has no value; check the credential's "+
					"'get' value in secretless.yml and that the variable has a value in Conjur",
				variableID,
			)
		case isServerUnavailable(conjurErr.Code):
			return newCredentialFetchError(
				providererrors.ErrRetrieveFailed,
				"Conjur failed to return variable '%s'; check that the Conjur server is healthy, "+
					"then retry the request",
				variableID,
			)
		default:
			return newUnexpectedResponseError(purpose)
		}
	case errors.As(err, &certErr):
		return newCertificateError(applianceURL, purpose)
	case errors.As(err, &urlErr):
		return newUnreachableError(applianceURL, purpose)
	case mode == authnModeTokenFile:
		// Outside an HTTP or network failure, the client fails to read or
		// parse the access token, which in this mode comes from the file.
		return newCredentialFetchError(
			providererrors.ErrRetrieveFailed,
			"the Conjur access token for retrieving variable '%s' could not be read; "+
				"check that CONJUR_AUTHN_TOKEN_FILE names a file holding a current Conjur access token",
			variableID,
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

// newAuthenticateError maps a failed API key login of login to a
// *CredentialFetchError. Like newRetrieveError, it never includes err.
func newAuthenticateError(login, applianceURL string, err error) error {
	purpose := fmt.Sprintf("while requesting an access token for login '%s'", login)
	var conjurErr *response.ConjurError
	var certErr *tls.CertificateVerificationError
	var urlErr *url.Error
	switch {
	case errors.As(err, &conjurErr):
		switch {
		case conjurErr.Code == http.StatusUnauthorized:
			return newCredentialFetchError(
				providererrors.ErrAuthFailed,
				"Conjur rejected the API key for login '%s'; check CONJUR_AUTHN_LOGIN and CONJUR_AUTHN_API_KEY",
				login,
			)
		case isServerUnavailable(conjurErr.Code):
			return newCredentialFetchError(
				providererrors.ErrRetrieveFailed,
				"Conjur failed to issue an access token for login '%s'; check that the Conjur "+
					"server is healthy, then retry the request",
				login,
			)
		default:
			return newUnexpectedResponseError(purpose)
		}
	case errors.As(err, &certErr):
		return newCertificateError(applianceURL, purpose)
	case errors.As(err, &urlErr):
		return newUnreachableError(applianceURL, purpose)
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
func newUnreachableError(applianceURL, purpose string) error {
	return newCredentialFetchError(
		providererrors.ErrRetrieveFailed,
		"could not connect to Conjur at '%s' %s; check CONJUR_APPLIANCE_URL (or appliance_url "+
			"in .conjurrc) and network or VPN connectivity",
		applianceURL, purpose,
	)
}

// newCertificateError is returned when the TLS certificate of the Conjur
// server cannot be verified against the configured SSL certificate.
func newCertificateError(applianceURL, purpose string) error {
	return newCredentialFetchError(
		providererrors.ErrRetrieveFailed,
		"could not verify the TLS certificate of Conjur at '%s' %s; check that CONJUR_SSL_CERTIFICATE "+
			"or CONJUR_CERT_FILE (or cert_file in .conjurrc) holds the certificate of that Conjur server",
		applianceURL, purpose,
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

// newConfigError is returned when the Conjur configuration cannot be loaded.
// The SDK error is logged by the caller rather than put in the message, so no
// SDK strings cross the provider boundary.
func newConfigError() error {
	return newCredentialFetchError(
		providererrors.ErrConfigInvalid,
		"Conjur configuration could not be loaded; check that ~/.conjurrc "+
			"(or the file named by CONJURRC) is readable and valid YAML",
	)
}
