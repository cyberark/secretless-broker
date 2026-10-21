package main

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/joho/godotenv/autoload"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	"github.com/cyberark/secretless-broker/internal/plugin/v1/testutils"
	"github.com/cyberark/secretless-broker/internal/providers"
)

// TestConjur_Provider tests the ability of the ConjurProvider to provide a Conjur accessToken
// as well as secret values.
func TestConjur_Provider(t *testing.T) {
	var err error
	var provider plugin_v1.Provider
	name := "conjur"

	options := plugin_v1.ProviderOptions{
		Name: name,
	}

	t.Run("Can create the Conjur provider", func(t *testing.T) {
		provider, err = providers.ProviderFactories[name](options)
		assert.NoError(t, err)
	})

	t.Run("Has the expected provider name", func(t *testing.T) {
		assert.Equal(t, "conjur", provider.GetName())
	})

	t.Run("Can provide an access token", func(t *testing.T) {
		id := "accessToken"
		values, err := provider.GetValues(id)

		assert.NoError(t, err)
		assert.NotNil(t, values[id])
		assert.NoError(t, values[id].Error)
		assert.NotNil(t, values[id].Value)

		token := make(map[string]string)
		err = json.Unmarshal(values[id].Value, &token)
		assert.NoError(t, err)
		assert.NotNil(t, token["protected"])
		assert.NotNil(t, token["payload"])
	})

	t.Run("Reports an unknown value",
		testutils.Reports(
			provider,
			"foobar",
			"404 Not Found. CONJ00076E Variable dev:variable:foobar is empty or not found..",
		),
	)

	t.Run("Provides", func(t *testing.T) {
		for _, testCase := range canProvideTestCases {
			t.Run(testCase.Description, testutils.CanProvide(provider, testCase.ID, testCase.ExpectedValue))
		}
	})
}

// TestConjur_Provider_TokenFile tests that the Conjur provider authenticates with a
// Conjur access token read from CONJUR_AUTHN_TOKEN_FILE.
func TestConjur_Provider_TokenFile(t *testing.T) {
	apiKeyProvider, err := providers.ProviderFactories["conjur"](plugin_v1.ProviderOptions{Name: "conjur"})
	require.NoError(t, err)
	values, err := apiKeyProvider.GetValues("accessToken")
	require.NoError(t, err)
	require.NoError(t, values["accessToken"].Error)

	tokenFile := filepath.Join(t.TempDir(), "access-token")
	require.NoError(t, os.WriteFile(tokenFile, values["accessToken"].Value, 0600))

	t.Setenv("CONJUR_AUTHN_LOGIN", "")
	t.Setenv("CONJUR_AUTHN_API_KEY", "")
	t.Setenv("CONJUR_AUTHN_TOKEN_FILE", tokenFile)

	provider, err := providers.ProviderFactories["conjur"](plugin_v1.ProviderOptions{Name: "conjur"})
	require.NoError(t, err)

	t.Run("Provides", testutils.CanProvide(provider, "db/password", "secret"))
}

// TestConjur_Provider_ConflictingAuthnURL tests that API key-based authentication
// takes priority over a Kubernetes authenticator URL, and that the conflict is
// logged.
func TestConjur_Provider_ConflictingAuthnURL(t *testing.T) {
	t.Setenv("CONJUR_AUTHN_URL", "https://conjur/authn-k8s/test")

	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	// No Kubernetes authenticator settings are present, so this would fail if
	// the authn-k8s URL were used.
	provider, err := providers.ProviderFactories["conjur"](plugin_v1.ProviderOptions{Name: "conjur"})
	require.NoError(t, err)

	assert.Contains(t, logs.String(), "WARN:")
	for _, name := range []string{"CONJUR_AUTHN_LOGIN", "CONJUR_AUTHN_API_KEY", "CONJUR_AUTHN_URL"} {
		assert.Contains(t, logs.String(), name)
	}

	t.Run("Provides", testutils.CanProvide(provider, "db/password", "secret"))
}

// TestConjur_Provider_EnvironmentFallback tests that the Conjur provider can be
// created without any authentication environment variables, and that the
// missing credentials are reported when a value is requested.
func TestConjur_Provider_EnvironmentFallback(t *testing.T) {
	t.Setenv("CONJURRC", filepath.Join(t.TempDir(), "conjurrc"))
	t.Setenv("CONJUR_AUTHN_LOGIN", "")
	t.Setenv("CONJUR_AUTHN_API_KEY", "")
	t.Setenv("CONJUR_AUTHN_TOKEN_FILE", "")
	t.Setenv("CONJUR_AUTHN_URL", "")

	provider, err := providers.ProviderFactories["conjur"](plugin_v1.ProviderOptions{Name: "conjur"})
	require.NoError(t, err)

	values, err := provider.GetValues("db/password")
	require.NoError(t, err)
	assert.Error(t, values["db/password"].Error)
	assert.Nil(t, values["db/password"].Value)
}

var canProvideTestCases = []testutils.CanProvideTestCase{
	{
		Description:   "Can provide a secret to a fully qualified variable",
		ID:            "dev:variable:db/password",
		ExpectedValue: "secret",
	},
	{
		Description:   "Can retrieve a secret value with spaces",
		ID:            "my var",
		ExpectedValue: "othersecret",
	},
	{
		Description:   "Can provide the default Conjur account name",
		ID:            "variable:db/password",
		ExpectedValue: "secret",
	},
	{
		Description:   "Can provide the default Conjur account name and resource type",
		ID:            "db/password",
		ExpectedValue: "secret",
	},
}
