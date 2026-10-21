package conjur

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cyberark/conjur-api-go/conjurapi"
	"github.com/cyberark/conjur-api-go/conjurapi/authn"
	"github.com/cyberark/conjur-authn-k8s-client/pkg/access_token"
	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	"github.com/cyberark/secretless-broker/internal/plugin/v1/testutils"
	sbversion "github.com/cyberark/secretless-broker/pkg/secretless"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testApplianceURL = "https://conjur.example.com"

type mockConjurClient struct{}

func (m *mockConjurClient) RetrieveSecret(string) ([]byte, error) {
	return []byte("s3cr3t"), nil
}

func (m *mockConjurClient) Authenticate(authn.LoginPair) ([]byte, error) {
	return []byte("token"), nil
}

type mockClientFactory struct {
	calls         atomic.Int32
	failFirstCall bool
	gotConfig     conjurapi.Config
	gotTelemetry  []conjurapi.Telemetry
}

func (f *mockClientFactory) newClient(config conjurapi.Config, telemetry ...conjurapi.Telemetry) (ConjurClient, error) {
	if f.calls.Add(1) == 1 && f.failFirstCall {
		return nil, errors.New("conjur unreachable")
	}
	f.gotConfig = config
	f.gotTelemetry = telemetry
	return &mockConjurClient{}, nil
}

type mockStorageModeSetter struct {
	calls atomic.Int32
}

func (s *mockStorageModeSetter) set(conjurapi.CredentialStorageMode) {
	s.calls.Add(1)
}

// setTestEnv isolates the test from the developer's Conjur configuration and
// authentication environment, then applies env on top.
func setTestEnv(t *testing.T, applianceURL string, env map[string]string) {
	t.Helper()

	t.Setenv("CONJURRC", filepath.Join(t.TempDir(), "conjurrc"))
	t.Setenv("CONJUR_APPLIANCE_URL", applianceURL)
	t.Setenv("CONJUR_ACCOUNT", "dev")
	for _, name := range []string{
		"CONJUR_AUTHN_LOGIN",
		"CONJUR_AUTHN_API_KEY",
		"CONJUR_AUTHN_TOKEN_FILE",
		"CONJUR_AUTHN_TOKEN",
		"CONJUR_AUTHN_URL",
	} {
		t.Setenv(name, "")
	}
	for name, value := range env {
		t.Setenv(name, value)
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()

	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func newAPIKeyProvider(t *testing.T, factory *mockClientFactory) *Provider {
	t.Helper()

	setTestEnv(t, testApplianceURL, map[string]string{
		"CONJUR_AUTHN_LOGIN":   "admin",
		"CONJUR_AUTHN_API_KEY": "api-key",
	})
	provider, err := newProvider(
		plugin_v1.ProviderOptions{Name: "conjur"},
		factory.newClient,
		(&mockStorageModeSetter{}).set,
	)
	require.NoError(t, err)
	return provider
}

func TestProviderFactory(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()

	jwtTokenPath := filepath.Join(t.TempDir(), "jwt")
	require.NoError(t, os.WriteFile(jwtTokenPath, []byte("jwt"), 0600))

	k8sEnv := func(authnURL string) map[string]string {
		return map[string]string{
			"CONJUR_AUTHN_URL":       authnURL,
			"CONJUR_AUTHN_LOGIN":     "host/conjur/authn-k8s/test/apps/secretless",
			"MY_POD_NAME":            "secretless",
			"MY_POD_NAMESPACE":       "default",
			"CONJUR_SSL_CERTIFICATE": "dummy-cert",
			"JWT_TOKEN_PATH":         jwtTokenPath,
		}
	}

	testCases := []struct {
		description  string
		env          map[string]string
		expectedMode authnMode
		// expectedWarn lists the substrings of the single expected WARN line;
		// nil means no WARN.
		expectedWarn []string
	}{
		{
			description: "CT-01 API key selects P1",
			env: map[string]string{
				"CONJUR_AUTHN_LOGIN":   "admin",
				"CONJUR_AUTHN_API_KEY": "api-key",
			},
			expectedMode: authnModeAPIKey,
		},
		{
			description:  "CT-02 token file selects P2",
			env:          map[string]string{"CONJUR_AUTHN_TOKEN_FILE": "/run/conjur/token"},
			expectedMode: authnModeTokenFile,
		},
		{
			description:  "CT-03 authn-k8s URL selects P3",
			env:          k8sEnv(server.URL + "/authn-k8s/test"),
			expectedMode: authnModeK8s,
		},
		{
			description:  "CT-04 no authentication env vars selects P4",
			expectedMode: authnModeEnvironment,
		},
		{
			description: "CT-05 API key and authn-k8s URL selects P1 and warns",
			env: map[string]string{
				"CONJUR_AUTHN_LOGIN":   "admin",
				"CONJUR_AUTHN_API_KEY": "api-key",
				"CONJUR_AUTHN_URL":     server.URL + "/authn-k8s/test",
			},
			expectedMode: authnModeAPIKey,
			expectedWarn: []string{"CONJUR_AUTHN_LOGIN", "CONJUR_AUTHN_API_KEY", "CONJUR_AUTHN_URL", "'api-key'"},
		},
		{
			description:  "authn-jwt URL selects P3",
			env:          k8sEnv(server.URL + "/authn-jwt/test"),
			expectedMode: authnModeK8s,
		},
		{
			description:  "login without API key selects P4",
			env:          map[string]string{"CONJUR_AUTHN_LOGIN": "admin"},
			expectedMode: authnModeEnvironment,
		},
		{
			description: "token file and authn-k8s URL selects P2 without warning",
			env: map[string]string{
				"CONJUR_AUTHN_TOKEN_FILE": "/run/conjur/token",
				"CONJUR_AUTHN_URL":        server.URL + "/authn-k8s/test",
			},
			expectedMode: authnModeTokenFile,
		},
		{
			description:  "unsupported authn URL selects P4 and warns",
			env:          map[string]string{"CONJUR_AUTHN_URL": "https://conjur/authn-k8/test"},
			expectedMode: authnModeEnvironment,
			expectedWarn: []string{"CONJUR_AUTHN_URL 'https://conjur/authn-k8/test'", "authn-k8s or authn-jwt", "'environment'"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			setTestEnv(t, server.URL, tc.env)
			logs := captureLog(t)
			factory := &mockClientFactory{}
			setter := &mockStorageModeSetter{}

			provider, err := newProvider(
				plugin_v1.ProviderOptions{Name: "conjur"},
				factory.newClient,
				setter.set,
			)

			require.NoError(t, err)
			assert.Equal(t, tc.expectedMode, provider.mode)
			assert.Zero(t, factory.calls.Load(), "ClientFactory must not be called at factory time")
			assert.Zero(t, setter.calls.Load(), "StorageModeSetter must not be called at factory time")
			assert.Zero(t, requests.Load(), "ProviderFactory must not make network calls")
			assert.Nil(t, provider.Conjur)
			assert.Nil(t, provider.Authenticator)
			assert.Equal(t, tc.expectedMode == authnModeK8s, provider.AuthenticatorConfig != nil)

			if tc.expectedWarn == nil {
				assert.NotContains(t, logs.String(), "WARN")
				return
			}
			assert.Equal(t, 1, strings.Count(logs.String(), "WARN:"))
			for _, substring := range tc.expectedWarn {
				assert.Contains(t, logs.String(), substring)
			}
		})
	}
}

func TestProviderFactory_Defaults(t *testing.T) {
	setTestEnv(t, testApplianceURL, nil)

	provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "test"})

	require.NoError(t, err)
	assert.Equal(t, "test", provider.GetName())
	conjurProvider := provider.(*Provider)
	assert.NotNil(t, conjurProvider.clientFactory)
	assert.NotNil(t, conjurProvider.storageModeSetter)
}

func TestProvider_LazyClientInit(t *testing.T) {
	factory := &mockClientFactory{}
	provider := newAPIKeyProvider(t, factory)

	for range 2 {
		values, err := provider.GetValues("db/password")
		require.NoError(t, err)
		assert.NoError(t, values["db/password"].Error)
		assert.Equal(t, []byte("s3cr3t"), values["db/password"].Value)
	}

	assert.Equal(t, int32(1), factory.calls.Load())
	assert.Equal(t, "dev", factory.gotConfig.Account)
	assert.Equal(t, testApplianceURL, factory.gotConfig.ApplianceURL)
	assert.Equal(t, []conjurapi.Telemetry{telemetryData}, factory.gotTelemetry)
}

func TestProvider_LazyClientInit_RetriesAfterFailure(t *testing.T) {
	factory := &mockClientFactory{failFirstCall: true}
	provider := newAPIKeyProvider(t, factory)

	values, err := provider.GetValues("db/password")
	require.NoError(t, err)
	assert.ErrorContains(t, values["db/password"].Error, "conjur unreachable")
	assert.Nil(t, provider.Conjur)
	assert.ErrorContains(t, provider.initErr, "conjur unreachable")
	assert.False(t, provider.initFailedAt.IsZero())

	values, err = provider.GetValues("db/password")
	require.NoError(t, err)
	assert.NoError(t, values["db/password"].Error)
	assert.Equal(t, []byte("s3cr3t"), values["db/password"].Value)

	assert.Equal(t, int32(2), factory.calls.Load())
}

func TestProvider_LazyClientInit_ReturnsFailureFromWhileWaiting(t *testing.T) {
	factory := &mockClientFactory{}
	provider := newAPIKeyProvider(t, factory)
	failure := errors.New("conjur unreachable")
	// A failure recorded after the call starts, as if construction failed
	// while the call waited for initMu.
	provider.initErr, provider.initFailedAt = failure, time.Now().Add(time.Hour)

	_, err := provider.GetValue("db/password")

	assert.ErrorIs(t, err, failure)
	assert.Zero(t, factory.calls.Load(), "a call that waited out a failed attempt must not start another")
}

func TestProvider_LazyClientInit_Concurrent(t *testing.T) {
	factory := &mockClientFactory{}
	provider := newAPIKeyProvider(t, factory)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			value, err := provider.GetValue("db/password")
			assert.NoError(t, err)
			assert.Equal(t, []byte("s3cr3t"), value)
		}()
	}
	close(start)
	wg.Wait()

	assert.Equal(t, int32(1), factory.calls.Load())
}

func TestProvider_GetValue_AccessTokenWithoutCredentials_NoInit(t *testing.T) {
	setTestEnv(t, testApplianceURL, nil)
	factory := &mockClientFactory{}
	provider, err := newProvider(
		plugin_v1.ProviderOptions{Name: "conjur"},
		factory.newClient,
		(&mockStorageModeSetter{}).set,
	)
	require.NoError(t, err)

	_, err = provider.GetValue("accessToken")

	assert.Error(t, err)
	assert.Zero(t, factory.calls.Load())
}

func TestProvider_newClient_ReturnsNilOnError(t *testing.T) {
	for _, mode := range []authnMode{authnModeAPIKey, authnModeTokenFile, authnModeEnvironment} {
		t.Run(string(mode), func(t *testing.T) {
			provider := &Provider{mode: mode}

			client, err := provider.newClient(conjurapi.Config{})

			assert.Error(t, err)
			// assert.Nil would also accept a typed nil wrapped in the interface.
			assert.True(t, client == nil, "expected an untyped nil ConjurClient")
		})
	}
}

// accessToken returns a Conjur access token whose subject identifies it.
func accessToken(t *testing.T, subject string) []byte {
	t.Helper()

	payload, err := json.Marshal(map[string]interface{}{"sub": subject, "iat": time.Now().Unix()})
	require.NoError(t, err)
	token, err := json.Marshal(map[string]string{
		"protected": base64.StdEncoding.EncodeToString([]byte("{}")),
		"payload":   base64.StdEncoding.EncodeToString(payload),
		"signature": base64.StdEncoding.EncodeToString([]byte("signature")),
	})
	require.NoError(t, err)
	return token
}

// tokenSubject returns the subject of the access token in a Conjur
// Authorization header.
func tokenSubject(t *testing.T, authorization string) string {
	t.Helper()

	encoded := strings.TrimSuffix(strings.TrimPrefix(authorization, `Token token="`), `"`)
	tokenJSON, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	var token struct{ Payload string }
	require.NoError(t, json.Unmarshal(tokenJSON, &token))
	payloadJSON, err := base64.StdEncoding.DecodeString(token.Payload)
	require.NoError(t, err)
	var payload struct{ Sub string }
	require.NoError(t, json.Unmarshal(payloadJSON, &payload))
	return payload.Sub
}

func writeAccessTokenFile(t *testing.T, subject string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "access-token")
	require.NoError(t, os.WriteFile(path, accessToken(t, subject), 0600))
	return path
}

func TestProviderFactory_DefaultClientFactoryUsesModeCredentials(t *testing.T) {
	apiKeyToken := accessToken(t, "api-key")
	var mu sync.Mutex
	var authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/authn/dev/admin/authenticate"):
			w.Write(apiKeyToken)
		case strings.HasPrefix(r.URL.Path, "/secrets/dev/variable/"):
			mu.Lock()
			authorization = r.Header.Get("Authorization")
			mu.Unlock()
			w.Write([]byte("s3cr3t"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	testCases := []struct {
		description     string
		env             map[string]string
		envAfterFactory map[string]string
		expectedSubject string
	}{
		{
			description: "API key is used even when a token file is also set",
			env: map[string]string{
				"CONJUR_AUTHN_LOGIN":      "admin",
				"CONJUR_AUTHN_API_KEY":    "api-key",
				"CONJUR_AUTHN_TOKEN_FILE": writeAccessTokenFile(t, "token-file"),
			},
			expectedSubject: "api-key",
		},
		{
			description: "token file path is captured at factory time",
			env: map[string]string{
				"CONJUR_AUTHN_TOKEN_FILE": writeAccessTokenFile(t, "token-file"),
			},
			envAfterFactory: map[string]string{
				"CONJUR_AUTHN_TOKEN_FILE": writeAccessTokenFile(t, "changed-token-file"),
			},
			expectedSubject: "token-file",
		},
		{
			description: "environment fallback uses the SDK's environment authenticator",
			env: map[string]string{
				"CONJUR_AUTHN_TOKEN": string(accessToken(t, "environment-token")),
			},
			expectedSubject: "environment-token",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			setTestEnv(t, server.URL, tc.env)
			provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "conjur"})
			require.NoError(t, err)
			for name, value := range tc.envAfterFactory {
				t.Setenv(name, value)
			}

			t.Run("Provides", testutils.CanProvide(provider, "db/password", "s3cr3t"))

			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tc.expectedSubject, tokenSubject(t, authorization))
		})
	}
}

func TestProvider_GetName(t *testing.T) {
	p := &Provider{Name: "abc"}
	assert.Equal(t, "abc", p.GetName())
}

func TestProvider_GetValues(t *testing.T) {
	p := &Provider{
		Conjur: &conjurapi.Client{},
	}
	_, err := p.GetValues("id1", "id2")
	assert.NoError(t, err)
}

func TestProvider_GetValue_AccessToken_NoClient(t *testing.T) {
	p := &Provider{
		Username: "user",
		APIKey:   "key",
		Conjur:   &conjurapi.Client{},
	}
	assert.Panics(t, func() {
		_, _ = p.GetValue("accessToken")
	})
}

func TestProvider_GetValue_Error(t *testing.T) {
	p := &Provider{}
	_, err := p.GetValue("accessToken")
	assert.Error(t, err)
}

func TestProvider_GetValue_Variable(t *testing.T) {
	p := &Provider{
		Config: conjurapi.Config{Account: "acc"},
		Conjur: &conjurapi.Client{},
	}
	_, err := p.GetValue("varid")
	assert.Error(t, err)
}

func TestProvider_fetchAccessTokenLoop_NilAuthenticator(t *testing.T) {
	p := &Provider{}
	err := p.fetchAccessTokenLoop()
	assert.Error(t, err)
}

func Test_urlSupported(t *testing.T) {
	assert.True(t, urlSupported("authn-k8s/abc"))
	assert.True(t, urlSupported("authn-jwt/abc"))
	assert.False(t, urlSupported(""))
	assert.False(t, urlSupported("other"))
}

func TestTelemetryData_Defaults(t *testing.T) {
	expected := conjurapi.NewTelemetry("Secretless Broker", "idira-secretsmanager", sbversion.FullVersionName, "Idira", "")

	assert.Equal(t, expected, telemetryData)
	assert.Equal(t, "idira-secretsmanager", telemetryData.IntegrationType)
	assert.NotEmpty(t, telemetryData.IntegrationVersion)
	assert.Equal(t, "Idira", telemetryData.VendorName)
}

type mockTokenTimeout struct {
	timeout time.Duration
}

func (m *mockTokenTimeout) GetTokenTimeout() time.Duration {
	return m.timeout
}

func TestProviderFactory_AuthenticatorConfigError(t *testing.T) {
	// Simulate urlSupported returns true, but config fails
	setTestEnv(t, testApplianceURL, map[string]string{
		"CONJUR_AUTHN_URL": "authn-k8s/abc",
		// Unset required env for config to fail
		"CONJUR_ACCOUNT": "",
	})
	_, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "test"})
	assert.Error(t, err)
}

type mockAuthenticatorSuccess struct {
	mu     sync.Mutex
	called bool
}

type mockAuthenticatorOnce struct {
	mu    sync.Mutex
	calls int
}

func (m *mockAuthenticatorSuccess) Authenticate() error {
	m.mu.Lock()
	m.called = true
	m.mu.Unlock()
	return nil
}

func (m *mockAuthenticatorSuccess) AuthenticateWithContext(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return m.Authenticate()
	}
}

func (m *mockAuthenticatorSuccess) GetAccessToken() access_token.AccessToken {
	var t access_token.AccessToken
	return t
}

func (m *mockAuthenticatorOnce) GetAccessToken() access_token.AccessToken {
	var t access_token.AccessToken
	return t
}

func (m *mockAuthenticatorOnce) Authenticate() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.calls == 1 {
		return errors.New("temporary error")
	}
	return nil
}

func (m *mockAuthenticatorOnce) AuthenticateWithContext(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return m.Authenticate()
	}
}

func Test_fetchAccessToken_Succeeds(t *testing.T) {
	m := &mockAuthenticatorSuccess{}
	p := &Provider{
		AuthenticationMutex: &sync.Mutex{},
		Authenticator:       m,
	}
	err := p.fetchAccessToken()
	assert.NoError(t, err)
	assert.True(t, m.called, "Authenticate should have been called")
}
