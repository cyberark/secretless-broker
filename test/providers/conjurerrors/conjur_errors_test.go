//go:build integration

// IT-03 to IT-06: against a live Conjur server, the Conjur provider reports
// Conjur failures as a *CredentialFetchError whose message tells the operator
// what to fix, without SDK internals, and recovers from an expired access
// token without an error.
package main

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/joho/godotenv/autoload"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cyberark/conjur-api-go/conjurapi"
	"github.com/cyberark/conjur-api-go/conjurapi/authn"
	"github.com/cyberark/conjur-api-go/conjurapi/response"

	"github.com/cyberark/secretless-broker/internal/plugin"
	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	"github.com/cyberark/secretless-broker/internal/plugin/v1/testutils"
	"github.com/cyberark/secretless-broker/internal/providers"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
	config_v2 "github.com/cyberark/secretless-broker/pkg/secretless/config/v2"
)

const (
	account         = "dev"
	hostLogin       = "host/secretless"
	grantedVariable = "granted/db-password"
	deniedVariable  = "denied/db-password"
	missingVariable = "missing/db-password"
	secret          = "s3cr3t"
	// hostTokenTTL must match CONJUR_HOST_AUTHORIZATION_TOKEN_TTL in
	// docker-compose.yml.
	hostTokenTTL = 5 * time.Second
)

// TestIT03_ConjurUnreachable tests that a Conjur server the broker has no
// network path to is reported as unreachable, and that services using other
// providers keep working.
func TestIT03_ConjurUnreachable(t *testing.T) {
	applianceURL := conjurApplianceURL(t)
	blockedURL := os.Getenv("BLOCKED_CONJUR_APPLIANCE_URL")
	require.NotEmpty(t, blockedURL, "BLOCKED_CONJUR_APPLIANCE_URL must be set; run ./start")
	addSecrets(t, applianceURL)

	sdkErr := sdkRetrieveError(t, blockedURL, grantedVariable)
	var urlErr *url.Error
	require.ErrorAs(t, sdkErr, &urlErr, "the blocked endpoint must fail before Conjur responds")

	useHostIdentity(t, blockedURL)

	t.Run("Reports that Conjur is unreachable", func(t *testing.T) {
		values, err := newConjurProvider(t).GetValues(grantedVariable)

		require.NoError(t, err)
		assert.Nil(t, values[grantedVariable].Value)
		assertFetchError(t, values[grantedVariable].Error, providererrors.ErrRetrieveFailed, "VPN", sdkErr)
		assert.Contains(t, values[grantedVariable].Error.(*providererrors.CredentialFetchError).Message,
			"CONJUR_APPLIANCE_URL")
	})

	resolver := plugin.NewResolver(providers.ProviderFactories, nil, func(format string, args ...interface{}) {
		t.Errorf("unexpected fatal error: "+format, args...)
	})

	t.Run("Reports that Conjur is unreachable through the resolver", func(t *testing.T) {
		_, err := resolver.Resolve([]*config_v2.Credential{
			{Name: "password", From: "conjur", Get: grantedVariable},
		})

		var fetchErr *providererrors.CredentialFetchError
		require.True(t, errors.As(err, &fetchErr), "expected a *CredentialFetchError, got %v", err)
		assertFetchError(t, fetchErr, providererrors.ErrRetrieveFailed, "VPN", sdkErr)
		assert.Contains(t, fetchErr.Message, "CONJUR_APPLIANCE_URL")
	})

	t.Run("Other services are unaffected", func(t *testing.T) {
		values, err := resolver.Resolve([]*config_v2.Credential{
			{Name: "password", From: "literal", Get: secret},
		})

		require.NoError(t, err)
		assert.Equal(t, secret, string(values["password"]))
	})

	t.Run("Provides from the endpoint that isn't blocked", func(t *testing.T) {
		useHostIdentity(t, applianceURL)
		testutils.CanProvide(newConjurProvider(t), grantedVariable, secret)(t)
	})
}

// TestIT04_VariableNotFound tests that a variable that doesn't exist in Conjur
// is reported as missing, telling the operator to check the variable path.
func TestIT04_VariableNotFound(t *testing.T) {
	applianceURL := conjurApplianceURL(t)
	sdkErr := sdkRetrieveError(t, applianceURL, missingVariable)
	requireConjurStatus(t, sdkErr, http.StatusNotFound)

	useHostIdentity(t, applianceURL)
	values, err := newConjurProvider(t).GetValues(missingVariable)

	require.NoError(t, err)
	assert.Nil(t, values[missingVariable].Value)
	assertFetchError(t, values[missingVariable].Error, providererrors.ErrCredentialMissing, "variable path is correct", sdkErr)
}

// TestIT05_AccessDenied tests that a variable the host has no execute grant
// for is reported as a retrieval failure, pointing the operator at Conjur
// policy, while a variable it may fetch in the same request is provided.
func TestIT05_AccessDenied(t *testing.T) {
	applianceURL := conjurApplianceURL(t)
	addSecrets(t, applianceURL)
	sdkErr := sdkRetrieveError(t, applianceURL, deniedVariable)
	requireConjurStatus(t, sdkErr, http.StatusForbidden)

	useHostIdentity(t, applianceURL)
	values, err := newConjurProvider(t).GetValues(grantedVariable, deniedVariable)

	require.NoError(t, err)
	assert.NoError(t, values[grantedVariable].Error)
	assert.Equal(t, secret, string(values[grantedVariable].Value))
	assert.Nil(t, values[deniedVariable].Value)
	assertFetchError(t, values[deniedVariable].Error, providererrors.ErrRetrieveFailed, "execute privilege", sdkErr)
}

// TestIT06_TokenExpiry tests that the provider keeps providing once the TTL of
// its access token has elapsed, as the SDK logs in again with the API key.
func TestIT06_TokenExpiry(t *testing.T) {
	applianceURL := conjurApplianceURL(t)
	addSecrets(t, applianceURL)
	useHostIdentity(t, applianceURL)
	provider := newConjurProvider(t)

	t.Run("Provides with a fresh access token", testutils.CanProvide(provider, grantedVariable, secret))

	// Issued after the provider's token, so once Conjur rejects it the
	// provider's token has expired too.
	laterToken := authenticate(t, applianceURL, hostLogin, hostAPIKey(t))
	time.Sleep(hostTokenTTL + time.Second)

	t.Run("Conjur rejects an access token past its TTL", func(t *testing.T) {
		client, err := conjurapi.NewClientFromToken(sdkConfig(applianceURL), string(laterToken))
		require.NoError(t, err)
		_, err = client.RetrieveSecret(grantedVariable)
		requireConjurStatus(t, err, http.StatusUnauthorized)
	})

	t.Run("Provides after the access token expires", testutils.CanProvide(provider, grantedVariable, secret))
}

// assertFetchError asserts that err is a *CredentialFetchError from the Conjur
// provider with the given code, whose message contains keyword and nothing of
// sdkErr, the error the SDK returns for the same request.
func assertFetchError(
	t *testing.T,
	err error,
	code providererrors.CredentialFetchCode,
	keyword string,
	sdkErr error,
) {
	t.Helper()

	fetchErr, ok := err.(*providererrors.CredentialFetchError)
	require.True(t, ok, "expected a *CredentialFetchError, got %T: %v", err, err)
	assert.Equal(t, code, fetchErr.Code)
	assert.Equal(t, "conjur", fetchErr.Provider)
	assert.Contains(t, fetchErr.Message, keyword)

	_, unwraps := err.(interface{ Unwrap() error })
	_, unwrapsMany := err.(interface{ Unwrap() []error })
	assert.False(t, unwraps || unwrapsMany, "the error must not be unwrappable")
	var conjurErr *response.ConjurError
	assert.False(t, errors.As(err, &conjurErr), "a *response.ConjurError crossed the provider boundary")
	var urlErr *url.Error
	assert.False(t, errors.As(err, &urlErr), "a *url.Error crossed the provider boundary")

	assert.NotContains(t, fetchErr.Message, sdkErr.Error())
	for _, internal := range []string{
		"CONJ0", "Not Found", "Forbidden", `Post "`, "dial tcp", "lookup ", "no such host", "conjurapi", ".go:",
	} {
		assert.NotContains(t, fetchErr.Message, internal)
	}
}

func requireConjurStatus(t *testing.T, err error, status int) {
	t.Helper()

	var conjurErr *response.ConjurError
	require.ErrorAs(t, err, &conjurErr)
	require.Equal(t, status, conjurErr.Code)
}

// useHostIdentity configures the provider for API key authentication as the
// host, against applianceURL, and isolates it from any ~/.conjurrc.
func useHostIdentity(t *testing.T, applianceURL string) {
	t.Helper()

	t.Setenv("CONJURRC", filepath.Join(t.TempDir(), "conjurrc"))
	t.Setenv("CONJUR_APPLIANCE_URL", applianceURL)
	t.Setenv("CONJUR_ACCOUNT", account)
	t.Setenv("CONJUR_AUTHN_LOGIN", hostLogin)
	t.Setenv("CONJUR_AUTHN_API_KEY", hostAPIKey(t))
	t.Setenv("CONJUR_AUTHN_TOKEN_FILE", "")
	t.Setenv("CONJUR_AUTHN_URL", "")
}

func newConjurProvider(t *testing.T) plugin_v1.Provider {
	t.Helper()

	provider, err := providers.ProviderFactories["conjur"](plugin_v1.ProviderOptions{Name: "conjur"})
	require.NoError(t, err)
	return provider
}

// sdkRetrieveError returns the error the SDK returns when the host retrieves
// variableID from applianceURL.
func sdkRetrieveError(t *testing.T, applianceURL, variableID string) error {
	t.Helper()

	client, err := conjurapi.NewClientFromKey(
		sdkConfig(applianceURL),
		authn.LoginPair{Login: hostLogin, APIKey: hostAPIKey(t)},
	)
	require.NoError(t, err)
	_, err = client.RetrieveSecret(variableID)
	require.Error(t, err)
	return err
}

func authenticate(t *testing.T, applianceURL, login, apiKey string) []byte {
	t.Helper()

	loginPair := authn.LoginPair{Login: login, APIKey: apiKey}
	client, err := conjurapi.NewClientFromKey(sdkConfig(applianceURL), loginPair)
	require.NoError(t, err)
	token, err := client.Authenticate(loginPair)
	require.NoError(t, err)
	return token
}

// adminClient is a Conjur client logged in as admin.
func adminClient(t *testing.T, applianceURL string) *conjurapi.Client {
	t.Helper()

	adminAPIKey := os.Getenv("ADMIN_API_KEY")
	require.NotEmpty(t, adminAPIKey, "ADMIN_API_KEY must be set; run ./start")
	client, err := conjurapi.NewClientFromKey(
		sdkConfig(applianceURL),
		authn.LoginPair{Login: "admin", APIKey: adminAPIKey},
	)
	require.NoError(t, err)
	return client
}

// addSecrets gives both variables a value, so that the host is denied the
// value of deniedVariable by policy rather than because it has none.
func addSecrets(t *testing.T, applianceURL string) {
	t.Helper()

	client := adminClient(t, applianceURL)
	for _, variableID := range []string{grantedVariable, deniedVariable} {
		require.NoError(t, client.AddSecret(variableID, secret))
	}
}

func sdkConfig(applianceURL string) conjurapi.Config {
	return conjurapi.Config{
		ApplianceURL:      applianceURL,
		SSLCertPath:       os.Getenv("CONJUR_CERT_FILE"),
		Account:           account,
		CredentialStorage: conjurapi.CredentialStorageNone,
	}
}

func conjurApplianceURL(t *testing.T) string {
	t.Helper()

	applianceURL := os.Getenv("CONJUR_APPLIANCE_URL")
	require.NotEmpty(t, applianceURL, "CONJUR_APPLIANCE_URL must be set; run ./start")
	return applianceURL
}

func hostAPIKey(t *testing.T) string {
	t.Helper()

	apiKey := os.Getenv("HOST_API_KEY")
	require.NotEmpty(t, apiKey, "HOST_API_KEY must be set; run ./start")
	return apiKey
}
