//go:build integration

// IT-02, with a session from a real OIDC login: the Conjur provider in the
// environment mode (P4) uses the session stored by `conjur login`, which here
// is obtained through Conjur's authn-oidc authenticator and an OpenID Connect
// provider (the keycloak service), and not made from an API key.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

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
	// The lifetime of the Conjur access token of a login, and a short one for the
	// login whose session the test lets expire. The SDK treats a token as
	// expired once 85% of its lifetime has passed.
	tokenTTL      = "PT8M"
	shortTokenTTL = "PT5S"
)

func TestConjur_Provider_OIDCLogin(t *testing.T) {
	applianceURL := os.Getenv("CONJUR_APPLIANCE_URL")
	require.NotEmpty(t, applianceURL, "CONJUR_APPLIANCE_URL must be set; run ./start")
	adminAPIKey := os.Getenv("ADMIN_API_KEY")

	clearConjurEnvironment(t)
	addSecret(t, applianceURL, adminAPIKey)
	admin := adminClient(t, applianceURL, adminAPIKey)
	for name, value := range map[string]string{
		// The identity provider as the Conjur server reaches it, and the client
		// and redirect URI ./start defined in it.
		"provider-uri":  "http://keycloak:8080/auth/realms/master",
		"client-id":     "conjurClient",
		"client-secret": "1234",
		"claim-mapping": "preferred_username",
		"redirect-uri":  "http://localhost:8888/callback",
		"token-ttl":     tokenTTL,
	} {
		require.NoError(t, admin.AddSecret("conjur/authn-oidc/idp/"+name, value))
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	conjurrc := fmt.Sprintf(
		"appliance_url: %s\naccount: %s\nauthn_type: oidc\nservice_id: %s\n",
		applianceURL, account, serviceID,
	)
	require.NoError(t, os.WriteFile(filepath.Join(home, ".conjurrc"), []byte(conjurrc), 0600))
	// Keep the SDK on ~/.netrc rather than the OS keyring, if there is one.
	t.Setenv("CONJUR_CREDENTIAL_STORAGE", conjurapi.CredentialStorageFile)

	provider, err := providers.ProviderFactories["conjur"](plugin_v1.ProviderOptions{Name: "conjur"})
	require.NoError(t, err)

	t.Run("Reports that there is no session before conjur login", func(t *testing.T) {
		assertSessionError(t, provider)
	})

	netrcPath := filepath.Join(home, ".netrc")
	netrc, err := storage.NewNetrcStorageProvider(
		netrcPath,
		fmt.Sprintf("%s/authn-oidc/%s", applianceURL, serviceID),
	)
	require.NoError(t, err)

	// `conjur login` stores the Conjur access token it gets from the
	// authenticator.
	require.NoError(t, netrc.StoreAuthnToken(oidcLogin(t, applianceURL)))
	storedNetrc, err := os.ReadFile(netrcPath)
	require.NoError(t, err)

	t.Run("Provides with the session from an OIDC login, without a restart",
		testutils.CanProvide(provider, variableID, secret))

	t.Run("Leaves the stored session unchanged", func(t *testing.T) {
		netrcAfter, err := os.ReadFile(netrcPath)
		require.NoError(t, err)
		assert.Equal(t, string(storedNetrc), string(netrcAfter))
	})

	// The session expires while the provider, and the client it holds, are
	// running. The SDK then logs in again with the empty authorization code it
	// has stored, which the authenticator answers with 400 (CONJ00009E), and the
	// provider treats the failed refresh as a rejected session.
	t.Run("Reports an expired session, and recovers after a new OIDC login", func(t *testing.T) {
		require.NoError(t, admin.AddSecret("conjur/authn-oidc/idp/token-ttl", shortTokenTTL))
		shortLived := oidcLogin(t, applianceURL)
		require.NoError(t, admin.AddSecret("conjur/authn-oidc/idp/token-ttl", tokenTTL))
		require.NoError(t, netrc.StoreAuthnToken(shortLived))
		storedShortLived, err := os.ReadFile(netrcPath)
		require.NoError(t, err)

		// Still valid: a fresh session is not refreshed.
		testutils.CanProvide(provider, variableID, secret)(t)

		time.Sleep(time.Until(tokenExpiry(t, shortLived).Add(2 * time.Second)))
		assertSessionError(t, provider)
		netrcAfter, err := os.ReadFile(netrcPath)
		require.NoError(t, err)
		assert.Equal(t, string(storedShortLived), string(netrcAfter), "the provider never writes the session")

		// The operator runs `conjur login` again.
		require.NoError(t, netrc.StoreAuthnToken(oidcLogin(t, applianceURL)))

		testutils.CanProvide(provider, variableID, secret)(t)
	})
}

func assertSessionError(t *testing.T, provider plugin_v1.Provider) {
	t.Helper()

	values, err := provider.GetValues(variableID)
	require.NoError(t, err)
	assertCredentialFetchError(t, values[variableID].Error, providererrors.ErrAuthFailed, "run `conjur login`")
}

// oidcLogin does what `conjur login` does for OIDC: it asks Conjur for the
// authorization URL of the identity provider, signs in as alice at Keycloak to
// get an authorization code, and has Conjur exchange the code for a Conjur
// access token.
func oidcLogin(t *testing.T, applianceURL string) []byte {
	t.Helper()

	client, err := conjurapi.NewClient(conjurapi.Config{
		ApplianceURL:      applianceURL,
		SSLCertPath:       os.Getenv("CONJUR_CERT_FILE"),
		Account:           account,
		AuthnType:         "oidc",
		ServiceID:         serviceID,
		CredentialStorage: conjurapi.CredentialStorageNone,
	})
	require.NoError(t, err)
	oidcProviders, err := client.ListOidcProviders()
	require.NoError(t, err)
	require.Len(t, oidcProviders, 1)
	oidcProvider := oidcProviders[0]

	authorizeURL, err := url.Parse(oidcProvider.RedirectURI)
	require.NoError(t, err)
	// This version of Keycloak doesn't support PKCE.
	query := authorizeURL.Query()
	query.Del("code_challenge")
	query.Del("code_challenge_method")
	authorizeURL.RawQuery = query.Encode()

	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	noRedirect := &http.Client{
		Jar:           jar,
		Transport:     keycloakTransport(t),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       30 * time.Second,
	}

	// Keycloak answers with its login page, whose form posts the credentials.
	resp, err := noRedirect.Get(authorizeURL.String())
	require.NoError(t, err)
	page, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "Keycloak shows its login page")
	action := loginFormAction.FindSubmatch(page)
	require.NotNil(t, action, "the login page has a form")

	resp, err = noRedirect.PostForm(html.UnescapeString(string(action[1])), url.Values{
		"username": {"alice"},
		"password": {"alice"},
	})
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusFound, resp.StatusCode, "Keycloak redirects with a code")
	callback, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(t, err)
	code := callback.Query().Get("code")
	require.NotEmpty(t, code)

	token, err := client.OidcAuthenticate(code, oidcProvider.Nonce, oidcProvider.CodeVerifier)
	require.NoError(t, err)
	return token
}

// keycloakTransport makes requests to Keycloak by the name Conjur knows it by,
// keycloak:8080, whether or not the test runs in the Docker network: Keycloak
// puts the host of a request in the ID tokens it issues, and Conjur expects
// that to be its own provider URI. OIDC_IDP_URL says where Keycloak can be
// reached from here.
func keycloakTransport(t *testing.T) *http.Transport {
	t.Helper()

	const name = "keycloak:8080"
	address := name
	if idp := os.Getenv("OIDC_IDP_URL"); idp != "" {
		idpURL, err := url.Parse(idp)
		require.NoError(t, err)
		address = idpURL.Host
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == name {
				addr = address
			}
			return dialer.DialContext(ctx, network, addr)
		},
	}
}

// loginFormAction finds where the form of Keycloak's login page posts to.
var loginFormAction = regexp.MustCompile(`<form[^>]*\saction="([^"]+)"`)

func adminClient(t *testing.T, applianceURL, apiKey string) *conjurapi.Client {
	t.Helper()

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
	return client
}

func assertCredentialFetchError(
	t *testing.T,
	err error,
	code providererrors.CredentialFetchCode,
	messageSubstring string,
) {
	t.Helper()

	var fetchErr *providererrors.CredentialFetchError
	require.True(t, errors.As(err, &fetchErr), "expected a *CredentialFetchError, got %v", err)
	assert.Equal(t, code, fetchErr.Code)
	assert.Contains(t, fetchErr.Message, messageSubstring)
}

// tokenExpiry returns when the Conjur access token expires, by its exp claim.
func tokenExpiry(t *testing.T, token []byte) time.Time {
	t.Helper()

	var fields map[string]string
	require.NoError(t, json.Unmarshal(token, &fields))
	payload, err := base64.StdEncoding.DecodeString(fields["payload"])
	require.NoError(t, err)
	var claims struct {
		Exp int64 `json:"exp"`
	}
	require.NoError(t, json.Unmarshal(payload, &claims))
	require.NotZero(t, claims.Exp, "the access token has no expiry")
	return time.Unix(claims.Exp, 0)
}
