//go:build integration

// IT-02: the Conjur provider in the environment mode (P4) uses an active OIDC
// session stored by `conjur login`, against a live Conjur server.
//
// The CLI's OIDC login needs a browser and an identity provider, so the test
// stores the session the way the CLI does once it has the Conjur access token:
// in ~/.netrc, under the OIDC authenticator's machine name. Conjur doesn't
// record how a token was obtained, so the provider sees the same session.
package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/joho/godotenv/autoload"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cyberark/conjur-api-go/conjurapi"
	"github.com/cyberark/conjur-api-go/conjurapi/authn"
	"github.com/cyberark/conjur-api-go/conjurapi/storage"

	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	"github.com/cyberark/secretless-broker/internal/plugin/v1/testutils"
	"github.com/cyberark/secretless-broker/internal/providers"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
)

const (
	account    = "dev"
	serviceID  = "idp"
	variableID = "db/password"
	secret     = "s3cr3t"
)

func TestConjur_Provider_StoredOIDCSession(t *testing.T) {
	applianceURL := os.Getenv("CONJUR_APPLIANCE_URL")
	require.NotEmpty(t, applianceURL, "CONJUR_APPLIANCE_URL must be set; run ./start")
	adminAPIKey := os.Getenv("ADMIN_API_KEY")
	aliceAPIKey := os.Getenv("ALICE_API_KEY")

	clearConjurEnvironment(t)
	addSecret(t, applianceURL, adminAPIKey)
	aliceToken := authenticate(t, applianceURL, "alice", aliceAPIKey)

	home := t.TempDir()
	t.Setenv("HOME", home)
	conjurrc := fmt.Sprintf(
		"appliance_url: %s\naccount: %s\nauthn_type: oidc\nservice_id: %s\n",
		applianceURL, account, serviceID,
	)
	require.NoError(t, os.WriteFile(filepath.Join(home, ".conjurrc"), []byte(conjurrc), 0600))
	// Keep the SDK on ~/.netrc rather than the OS keyring, if there is one.
	t.Setenv("CONJUR_CREDENTIAL_STORAGE", conjurapi.CredentialStorageFile)

	// No P1/P2 settings: with them the provider would use the API key mode and
	// never read the stored session.
	for _, name := range []string{"CONJUR_AUTHN_LOGIN", "CONJUR_AUTHN_API_KEY", "CONJUR_AUTHN_TOKEN_FILE", "CONJUR_AUTHN_URL"} {
		_, set := os.LookupEnv(name)
		require.False(t, set, "%s must not be set when the stored session is used", name)
	}

	provider, err := providers.ProviderFactories["conjur"](plugin_v1.ProviderOptions{Name: "conjur"})
	require.NoError(t, err)

	t.Run("Reports that there is no session before conjur login", func(t *testing.T) {
		values, err := provider.GetValues(variableID)
		require.NoError(t, err)

		var fetchErr *providererrors.CredentialFetchError
		require.True(t, errors.As(values[variableID].Error, &fetchErr),
			"expected a *CredentialFetchError, got %v", values[variableID].Error)
		assert.Equal(t, providererrors.ErrAuthFailed, fetchErr.Code)
		assert.Contains(t, fetchErr.Message, "run `conjur login`")
	})

	netrcPath := filepath.Join(home, ".netrc")
	netrc, err := storage.NewNetrcStorageProvider(
		netrcPath,
		fmt.Sprintf("%s/authn-oidc/%s", applianceURL, serviceID),
	)
	require.NoError(t, err)
	require.NoError(t, netrc.StoreAuthnToken(aliceToken))
	storedNetrc, err := os.ReadFile(netrcPath)
	require.NoError(t, err)

	t.Run("Provides with the session stored by conjur login, without a restart",
		testutils.CanProvide(provider, variableID, secret))

	t.Run("Leaves the stored session unchanged", func(t *testing.T) {
		netrcAfter, err := os.ReadFile(netrcPath)
		require.NoError(t, err)
		assert.Equal(t, string(storedNetrc), string(netrcAfter))
	})

	// The session expires while the provider, and the client it holds, are
	// running. The SDK then logs in again, which Conjur's OIDC authenticator
	// answers with 400. That can't be told from a bad request by its status, so
	// the provider treats a failed refresh of the token as a rejected session.
	// TestConjur_Provider_OIDCLogin does the same with a session from a real
	// OIDC login.
	t.Run("Reports an expired session, and recovers after conjur login", func(t *testing.T) {
		require.NoError(t, netrc.StoreAuthnToken(expireToken(t, aliceToken)))

		values, err := provider.GetValues(variableID)
		require.NoError(t, err)

		var fetchErr *providererrors.CredentialFetchError
		require.True(t, errors.As(values[variableID].Error, &fetchErr),
			"expected a *CredentialFetchError, got %v", values[variableID].Error)
		assert.Equal(t, providererrors.ErrAuthFailed, fetchErr.Code)
		assert.Contains(t, fetchErr.Message, "run `conjur login`")

		// The operator runs `conjur login`, which stores a fresh session.
		require.NoError(t, netrc.StoreAuthnToken(aliceToken))

		testutils.CanProvide(provider, variableID, secret)(t)
	})
}

// clearConjurEnvironment leaves the provider configured the way `conjur init`
// does for OIDC, and nothing else: no other Conjur settings in the environment.
func clearConjurEnvironment(t *testing.T) {
	t.Helper()

	for _, name := range []string{
		"CONJURRC",
		"CONJUR_APPLIANCE_URL",
		"CONJUR_ACCOUNT",
		"CONJUR_AUTHN_LOGIN",
		"CONJUR_AUTHN_API_KEY",
		"CONJUR_AUTHN_TOKEN_FILE",
		"CONJUR_AUTHN_TOKEN",
		"CONJUR_AUTHN_URL",
		"CONJUR_AUTHN_TYPE",
		"CONJUR_SERVICE_ID",
		"CONJUR_AUTHN_JWT_SERVICE_ID",
		"CONJUR_AUTHN_CERT_SERVICE_ID",
		"JWT_TOKEN_PATH",
		"CONJUR_CREDENTIAL_STORAGE_MODE",
		"CONJUR_ENVIRONMENT",
		"CONJUR_KEYCHAIN_NAMESPACE",
		"CONJUR_NETRC_PATH",
	} {
		// The SDK rejects some variables, e.g. CONJUR_KEYCHAIN_NAMESPACE, when
		// set but empty, so they are unset. t.Setenv restores them afterwards.
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}
}

// expireToken returns a copy of the Conjur access token that says it was issued
// an hour ago, so that the SDK considers it expired and logs in again.
func expireToken(t *testing.T, token []byte) []byte {
	t.Helper()

	var fields map[string]string
	require.NoError(t, json.Unmarshal(token, &fields))
	payload, err := base64.StdEncoding.DecodeString(fields["payload"])
	require.NoError(t, err)
	var claims map[string]any
	require.NoError(t, json.Unmarshal(payload, &claims))
	claims["iat"] = time.Now().Add(-time.Hour).Unix()
	delete(claims, "exp")
	payload, err = json.Marshal(claims)
	require.NoError(t, err)
	fields["payload"] = base64.StdEncoding.EncodeToString(payload)
	expired, err := json.Marshal(fields)
	require.NoError(t, err)
	return expired
}

func authenticate(t *testing.T, applianceURL, login, apiKey string) []byte {
	t.Helper()

	require.NotEmpty(t, apiKey, "the API key of %s must be set; run ./start", login)
	client, err := conjurapi.NewClientFromKey(
		conjurapi.Config{
			ApplianceURL:      applianceURL,
			SSLCertPath:       os.Getenv("CONJUR_CERT_FILE"),
			Account:           account,
			CredentialStorage: conjurapi.CredentialStorageNone,
		},
		authn.LoginPair{Login: login, APIKey: apiKey},
	)
	require.NoError(t, err)
	token, err := client.Authenticate(authn.LoginPair{Login: login, APIKey: apiKey})
	require.NoError(t, err)
	return token
}

func addSecret(t *testing.T, applianceURL, apiKey string) {
	t.Helper()

	require.NotEmpty(t, apiKey, "ADMIN_API_KEY must be set; run ./start")
	client, err := conjurapi.NewClientFromKey(
		conjurapi.Config{
			ApplianceURL:      applianceURL,
			SSLCertPath:       os.Getenv("CONJUR_CERT_FILE"),
			Account:           account,
			CredentialStorage: conjurapi.CredentialStorageNone,
		},
		authn.LoginPair{Login: "admin", APIKey: apiKey},
	)
	require.NoError(t, err)
	require.NoError(t, client.AddSecret(variableID, secret))
}
