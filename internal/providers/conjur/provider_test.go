package conjur

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cyberark/conjur-api-go/conjurapi"
	"github.com/cyberark/conjur-api-go/conjurapi/authn"
	"github.com/cyberark/conjur-api-go/conjurapi/response"
	"github.com/cyberark/conjur-api-go/conjurapi/storage"
	"github.com/cyberark/conjur-authn-k8s-client/pkg/access_token"
	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	"github.com/cyberark/secretless-broker/internal/plugin/v1/testutils"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
	sbversion "github.com/cyberark/secretless-broker/pkg/secretless"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testApplianceURL = "https://conjur.example.com"

type mockConjurClient struct {
	mu sync.Mutex
	// retrieveErrs are returned, in turn, by RetrieveSecret before it succeeds.
	retrieveErrs    []error
	authenticateErr error
	// refreshErrs are returned, in turn, by RefreshToken before it succeeds.
	refreshErrs  []error
	refreshCalls int
	// variableIDs and loginPairs record the arguments of each call.
	variableIDs []string
	loginPairs  []authn.LoginPair
}

func (m *mockConjurClient) RefreshToken() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshCalls++
	if len(m.refreshErrs) > 0 {
		err := m.refreshErrs[0]
		m.refreshErrs = m.refreshErrs[1:]
		return err
	}
	return nil
}

func (m *mockConjurClient) RetrieveSecret(variableID string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.variableIDs = append(m.variableIDs, variableID)
	if len(m.retrieveErrs) > 0 {
		err := m.retrieveErrs[0]
		m.retrieveErrs = m.retrieveErrs[1:]
		return nil, err
	}
	return []byte("s3cr3t"), nil
}

func (m *mockConjurClient) Authenticate(loginPair authn.LoginPair) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loginPairs = append(m.loginPairs, loginPair)
	if m.authenticateErr != nil {
		return nil, m.authenticateErr
	}
	return []byte("token"), nil
}

type mockClientFactory struct {
	calls         atomic.Int32
	failFirstCall bool
	// client is returned instead of a new mockConjurClient when set.
	client       ConjurClient
	gotConfig    conjurapi.Config
	gotTelemetry []conjurapi.Telemetry
}

func (f *mockClientFactory) newClient(config conjurapi.Config, telemetry ...conjurapi.Telemetry) (ConjurClient, error) {
	if f.calls.Add(1) == 1 && f.failFirstCall {
		return nil, errors.New("conjur unreachable")
	}
	f.gotConfig = config
	f.gotTelemetry = telemetry
	if f.client != nil {
		return f.client, nil
	}
	return &mockConjurClient{}, nil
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

// certPEM is the PEM encoding of the certificate of an httptest TLS server.
func certPEM(server *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
}

// setTLSTestEnv is setTestEnv for a server started by httptest.NewTLSServer:
// the appliance URL is the server's, which must be https://, and the provider
// trusts the server's certificate.
func setTLSTestEnv(t *testing.T, server *httptest.Server, env map[string]string) {
	t.Helper()

	merged := map[string]string{"CONJUR_SSL_CERTIFICATE": certPEM(server)}
	for name, value := range env {
		merged[name] = value
	}
	setTestEnv(t, server.URL, merged)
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
	)
	require.NoError(t, err)
	return provider
}

// newAPIKeyProviderWithClient returns a P1 provider whose ClientFactory
// returns client. env is applied on top of the API key environment.
func newAPIKeyProviderWithClient(t *testing.T, client ConjurClient, env map[string]string) *Provider {
	t.Helper()

	apiKeyEnv := map[string]string{
		"CONJUR_AUTHN_LOGIN":   "admin",
		"CONJUR_AUTHN_API_KEY": "api-key",
	}
	for name, value := range env {
		apiKeyEnv[name] = value
	}
	setTestEnv(t, testApplianceURL, apiKeyEnv)
	provider, err := newProvider(
		plugin_v1.ProviderOptions{Name: "conjur"},
		(&mockClientFactory{client: client}).newClient,
	)
	require.NoError(t, err)
	return provider
}

func TestProviderFactory(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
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
		// expectedWarns lists, for each expected WARN line, the substrings it
		// must contain; nil means no WARN.
		expectedWarns [][]string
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
			expectedMode:  authnModeAPIKey,
			expectedWarns: [][]string{{"'api-key'", "ignoring CONJUR_AUTHN_URL"}},
		},
		{
			description:  "authn-jwt URL selects P3",
			env:          k8sEnv(server.URL + "/authn-jwt/test"),
			expectedMode: authnModeK8s,
		},
		{
			description:   "login without API key selects P4 and warns",
			env:           map[string]string{"CONJUR_AUTHN_LOGIN": "admin"},
			expectedMode:  authnModeEnvironment,
			expectedWarns: [][]string{{"'environment'", "ignoring CONJUR_AUTHN_LOGIN"}},
		},
		{
			description:   "API key without login selects P4 and warns",
			env:           map[string]string{"CONJUR_AUTHN_API_KEY": "api-key"},
			expectedMode:  authnModeEnvironment,
			expectedWarns: [][]string{{"'environment'", "ignoring CONJUR_AUTHN_API_KEY"}},
		},
		{
			description: "token file and authn-k8s URL selects P2 and warns",
			env: map[string]string{
				"CONJUR_AUTHN_TOKEN_FILE": "/run/conjur/token",
				"CONJUR_AUTHN_URL":        server.URL + "/authn-k8s/test",
			},
			expectedMode:  authnModeTokenFile,
			expectedWarns: [][]string{{"'token-file'", "ignoring CONJUR_AUTHN_URL"}},
		},
		{
			description: "API key and token file selects P1 and warns",
			env: map[string]string{
				"CONJUR_AUTHN_LOGIN":      "admin",
				"CONJUR_AUTHN_API_KEY":    "api-key",
				"CONJUR_AUTHN_TOKEN_FILE": "/run/conjur/token",
			},
			expectedMode:  authnModeAPIKey,
			expectedWarns: [][]string{{"'api-key'", "ignoring CONJUR_AUTHN_TOKEN_FILE"}},
		},
		{
			description: "API key, token file and authn-k8s URL selects P1 and warns once",
			env: map[string]string{
				"CONJUR_AUTHN_LOGIN":      "admin",
				"CONJUR_AUTHN_API_KEY":    "api-key",
				"CONJUR_AUTHN_TOKEN_FILE": "/run/conjur/token",
				"CONJUR_AUTHN_URL":        server.URL + "/authn-k8s/test",
			},
			expectedMode:  authnModeAPIKey,
			expectedWarns: [][]string{{"'api-key'", "ignoring CONJUR_AUTHN_TOKEN_FILE, CONJUR_AUTHN_URL"}},
		},
		{
			description: "token file and login selects P2 and warns",
			env: map[string]string{
				"CONJUR_AUTHN_TOKEN_FILE": "/run/conjur/token",
				"CONJUR_AUTHN_LOGIN":      "admin",
			},
			expectedMode:  authnModeTokenFile,
			expectedWarns: [][]string{{"'token-file'", "ignoring CONJUR_AUTHN_LOGIN"}},
		},
		{
			description:  "unsupported authn URL selects P4 and warns",
			env:          map[string]string{"CONJUR_AUTHN_URL": "https://conjur/authn-k8/test"},
			expectedMode: authnModeEnvironment,
			expectedWarns: [][]string{
				{"CONJUR_AUTHN_URL 'https://conjur/authn-k8/test'", "authn-k8s or authn-jwt", "'environment'"},
			},
		},
		{
			description: "unsupported authn URL and login selects P4 and warns twice",
			env: map[string]string{
				"CONJUR_AUTHN_URL":   "https://conjur/authn-k8/test",
				"CONJUR_AUTHN_LOGIN": "admin",
			},
			expectedMode: authnModeEnvironment,
			expectedWarns: [][]string{
				{"'environment'", "ignoring CONJUR_AUTHN_LOGIN"},
				{"CONJUR_AUTHN_URL 'https://conjur/authn-k8/test'", "authn-k8s or authn-jwt"},
			},
		},
		{
			description: "API key and unsupported authn URL selects P1 and warns",
			env: map[string]string{
				"CONJUR_AUTHN_LOGIN":   "admin",
				"CONJUR_AUTHN_API_KEY": "api-key",
				"CONJUR_AUTHN_URL":     "https://conjur/authn-k8/test",
			},
			expectedMode:  authnModeAPIKey,
			expectedWarns: [][]string{{"'api-key'", "ignoring CONJUR_AUTHN_URL"}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			setTLSTestEnv(t, server, tc.env)
			logs := captureLog(t)
			factory := &mockClientFactory{}

			provider, err := newProvider(
				plugin_v1.ProviderOptions{Name: "conjur"},
				factory.newClient,
			)

			require.NoError(t, err)
			assert.Equal(t, tc.expectedMode, provider.mode)
			assert.Zero(t, factory.calls.Load(), "ClientFactory must not be called at factory time")
			assert.Empty(t, provider.Config.ApplianceURL, "the configuration must not be loaded at factory time")
			assert.Zero(t, requests.Load(), "ProviderFactory must not make network calls")
			assert.Nil(t, provider.Conjur)
			assert.Nil(t, provider.Authenticator)
			assert.Equal(t, tc.expectedMode == authnModeK8s, provider.AuthenticatorConfig != nil)

			// The selected mode is logged at INFO, whatever it is.
			expectedInfo := map[authnMode]string{
				authnModeAPIKey:      "Info: Conjur provider using API key-based authentication",
				authnModeTokenFile:   "Info: Conjur provider using access token-based authentication",
				authnModeK8s:         "Info: Conjur provider authenticating with endpoint " + tc.env["CONJUR_AUTHN_URL"],
				authnModeEnvironment: "Info: Conjur provider using environment-based authentication",
			}[tc.expectedMode]
			require.NotEmpty(t, expectedInfo, "no INFO line expected for mode %v", tc.expectedMode)
			assert.Contains(t, logs.String(), expectedInfo)

			if tc.expectedWarns == nil {
				assert.NotContains(t, logs.String(), "WARN")
				return
			}
			var warns []string
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, "WARN:") {
					warns = append(warns, line)
				}
			}
			require.Len(t, warns, len(tc.expectedWarns))
			for i, substrings := range tc.expectedWarns {
				for _, substring := range substrings {
					assert.Contains(t, warns[i], substring)
				}
			}
		})
	}
}

func TestIgnoredAuthnSettings(t *testing.T) {
	const (
		login  = "CONJUR_AUTHN_LOGIN"
		key    = "CONJUR_AUTHN_API_KEY"
		file   = "CONJUR_AUTHN_TOKEN_FILE"
		urlVar = "CONJUR_AUTHN_URL"
	)
	k8sURL := "https://conjur/authn-k8s/test"

	testCases := []struct {
		description                    string
		mode                           authnMode
		username, apiKey, tokenFile, u string
		expected                       []string
	}{
		{"api-key, nothing else set", authnModeAPIKey, "admin", "k", "", "", nil},
		{"api-key ignores token file and URL", authnModeAPIKey, "admin", "k", "/t", k8sURL, []string{file, urlVar}},
		{"api-key ignores unsupported URL", authnModeAPIKey, "admin", "k", "", "https://x", []string{urlVar}},
		{"token-file, nothing else set", authnModeTokenFile, "", "", "/t", "", nil},
		{"token-file ignores login, key and URL", authnModeTokenFile, "admin", "k", "/t", k8sURL, []string{login, key, urlVar}},
		{"k8s uses login and URL", authnModeK8s, "host/x", "", "", k8sURL, nil},
		{"k8s ignores API key", authnModeK8s, "host/x", "k", "", k8sURL, []string{key}},
		{"environment, nothing set", authnModeEnvironment, "", "", "", "", nil},
		{"environment ignores lone login", authnModeEnvironment, "admin", "", "", "", []string{login}},
		{"environment ignores lone API key", authnModeEnvironment, "", "k", "", "", []string{key}},
		{"environment leaves URL to its own warning", authnModeEnvironment, "", "", "", "https://x", nil},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			assert.Equal(t, tc.expected, ignoredAuthnSettings(tc.mode, tc.username, tc.apiKey, tc.tokenFile, tc.u))
		})
	}
}

func TestSelectAuthnMode_DoesNotLogCredentialValues(t *testing.T) {
	logs := captureLog(t)

	mode := selectAuthnMode("admin", "s3cr3t-api-key", "/run/conjur/token", "https://conjur/authn-k8s/test")

	assert.Equal(t, authnModeAPIKey, mode)
	assert.Contains(t, logs.String(), "ignoring CONJUR_AUTHN_TOKEN_FILE, CONJUR_AUTHN_URL")
	assert.NotContains(t, logs.String(), "s3cr3t-api-key")
}

func TestProviderFactory_Defaults(t *testing.T) {
	setTestEnv(t, testApplianceURL, nil)

	provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "test"})

	require.NoError(t, err)
	assert.Equal(t, "test", provider.GetName())
	conjurProvider := provider.(*Provider)
	assert.NotNil(t, conjurProvider.clientFactory)
}

func TestGetValues_LazyClientInit(t *testing.T) {
	setTestEnv(t, testApplianceURL, map[string]string{
		"CONJUR_AUTHN_LOGIN":   "admin",
		"CONJUR_AUTHN_API_KEY": "api-key",
	})
	factory := &mockClientFactory{}
	provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, factory.newClient)
	require.NoError(t, err)

	for _, description := range []string{
		"CT-06 first call constructs the client",
		"CT-07 second call reuses the client",
	} {
		t.Run(description, func(t *testing.T) {
			values, err := provider.GetValues("db/password")

			require.NoError(t, err)
			assert.NoError(t, values["db/password"].Error)
			assert.Equal(t, []byte("s3cr3t"), values["db/password"].Value)
			assert.Equal(t, int32(1), factory.calls.Load())
		})
	}

	assert.Equal(t, testApplianceURL, factory.gotConfig.ApplianceURL)
	assert.Equal(t, "dev", factory.gotConfig.Account)
	assert.Equal(t, conjurapi.CredentialStorageModeReadOnly, factory.gotConfig.CredentialStorageMode)
	assert.Equal(t, conjurapi.CredentialStorageNone, factory.gotConfig.CredentialStorage)
	assert.Equal(t, []conjurapi.Telemetry{telemetryData}, factory.gotTelemetry)
}

func TestGetValues_ClientFactoryError(t *testing.T) {
	factory := &mockClientFactory{failFirstCall: true}
	provider := newAPIKeyProvider(t, factory)

	values, err := provider.GetValues("db/password")
	require.NoError(t, err)
	assertCredentialFetchError(t, values["db/password"].Error, providererrors.ErrConfigInvalid, "SSL certificate")
	assert.Contains(t, values["db/password"].Error.Error(), "CONJUR_APPLIANCE_URL")
	assert.NotContains(t, values["db/password"].Error.Error(), "conjur unreachable",
		"the SDK error must not cross the provider boundary")
	assert.Nil(t, provider.Conjur)
	assert.Equal(t, values["db/password"].Error, provider.initErr)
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
	assert.Equal(t, "conjur", fetchErr.Provider)
	assert.Contains(t, fetchErr.Message, messageSubstring)
	// The message reaches proxy clients, so it must not name the variable,
	// the login or the appliance.
	for _, identifier := range []string{testApplianceURL, "127.0.0.1", "dev:variable", "variable:", "'admin'"} {
		assert.NotContains(t, fetchErr.Message, identifier)
	}
}

// assertOpaque asserts that err exposes neither an SDK nor a network error,
// and cannot be unwrapped to reach one. Being exactly a *CredentialFetchError
// without Unwrap means errors.As fails for every SDK error type.
func assertOpaque(t *testing.T, err error) {
	t.Helper()

	assert.IsType(t, &providererrors.CredentialFetchError{}, err)
	var conjurErr *response.ConjurError
	assert.False(t, errors.As(err, &conjurErr), "a *response.ConjurError crossed the provider boundary")
	var urlErr *url.Error
	assert.False(t, errors.As(err, &urlErr), "a *url.Error crossed the provider boundary")
	_, unwraps := err.(interface{ Unwrap() error })
	_, unwrapsMany := err.(interface{ Unwrap() []error })
	assert.False(t, unwraps || unwrapsMany, "the error must not be unwrappable")
}

func connectionRefusedError(rawURL string) error {
	return &url.Error{
		Op:  "Get",
		URL: rawURL,
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
	}
}

func certificateVerificationError(rawURL string) error {
	return &url.Error{
		Op:  "Get",
		URL: rawURL,
		Err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}},
	}
}

func conjurNotFoundError() error {
	return &response.ConjurError{
		Code:    http.StatusNotFound,
		Details: &response.ConjurErrorDetails{Code: "not_found", Message: "CONJ00076E Variable dev:variable:db/password is empty or not found."},
	}
}

func TestGetValues_RetrieveErrors(t *testing.T) {
	testCases := []struct {
		description      string
		err              error
		expectedCode     providererrors.CredentialFetchCode
		messageSubstring string
	}{
		{
			description:      "CT-08 network error",
			err:              connectionRefusedError(testApplianceURL + "/secrets/dev/variable/db%2Fpassword"),
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "could not connect to Conjur while",
		},
		{
			description: "DNS resolution failure",
			err: &url.Error{
				Op:  "Post",
				URL: testApplianceURL + "/authn/dev/admin/authenticate",
				Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{
					Err:        "no such host",
					Name:       "conjur.example.com",
					IsNotFound: true,
				}},
			},
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "network or VPN connectivity",
		},
		{
			description:      "401 unauthorized",
			err:              &response.ConjurError{Code: http.StatusUnauthorized, Message: "Unauthorized"},
			expectedCode:     providererrors.ErrAuthFailed,
			messageSubstring: "CONJUR_AUTHN_API_KEY",
		},
		{
			description:      "403 forbidden",
			err:              &response.ConjurError{Code: http.StatusForbidden, Message: "Forbidden"},
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "granted execute privilege on the variable",
		},
		{
			description:      "404 not found",
			err:              conjurNotFoundError(),
			expectedCode:     providererrors.ErrCredentialMissing,
			messageSubstring: "variable path is correct",
		},
		{
			description:      "404 without a Conjur error body",
			err:              &response.ConjurError{Code: http.StatusNotFound, Message: "404 Not Found"},
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "unexpected response while retrieving the variable",
		},
		{
			description:      "400 bad request",
			err:              &response.ConjurError{Code: http.StatusBadRequest, Message: "Bad Request"},
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "CONJUR_APPLIANCE_URL",
		},
		{
			description:      "429 too many requests",
			err:              &response.ConjurError{Code: http.StatusTooManyRequests, Message: "Too Many Requests"},
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "Conjur server is healthy",
		},
		{
			description:      "500 server error",
			err:              &response.ConjurError{Code: http.StatusInternalServerError, Message: "Internal Server Error"},
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "Conjur server is healthy",
		},
		{
			description:      "TLS certificate verification error",
			err:              certificateVerificationError(testApplianceURL + "/secrets/dev/variable/db%2Fpassword"),
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "CONJUR_SSL_CERTIFICATE",
		},
		{
			description:      "non-HTTP error",
			err:              errors.New("token parse failure"),
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "CONJUR_APPLIANCE_URL",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			logs := captureLog(t)
			client := &mockConjurClient{retrieveErrs: []error{tc.err}}
			provider := newAPIKeyProviderWithClient(t, client, nil)

			values, err := provider.GetValues("db/password")

			require.NoError(t, err)
			fetchErr := values["db/password"].Error
			assert.Nil(t, values["db/password"].Value)
			assertCredentialFetchError(t, fetchErr, tc.expectedCode, tc.messageSubstring)
			assert.NotContains(t, fetchErr.Error(), "dev:variable:db/password")
			assert.NotContains(t, fetchErr.Error(), tc.err.Error())
			assert.Empty(t, fetchErr.(*providererrors.CredentialFetchError).ServiceName,
				"ServiceName is injected later by the proxy service")
			assertOpaque(t, fetchErr)
			// The SDK error is only logged, for the operator.
			assert.Contains(t, logs.String(),
				"WARN: Conjur provider could not retrieve variable 'dev:variable:db/password': "+tc.err.Error())
		})
	}
}

func TestNewRetrieveError_HintMatchesMode(t *testing.T) {
	testCases := []struct {
		mode             authnMode
		unauthorizedHint string
		unclassifiedHint string
	}{
		{mode: authnModeAPIKey, unauthorizedHint: "CONJUR_AUTHN_API_KEY", unclassifiedHint: "CONJUR_APPLIANCE_URL"},
		{mode: authnModeTokenFile, unauthorizedHint: "CONJUR_AUTHN_TOKEN_FILE", unclassifiedHint: "CONJUR_APPLIANCE_URL"},
		{mode: authnModeK8s, unauthorizedHint: "CONJUR_AUTHN_URL", unclassifiedHint: "CONJUR_APPLIANCE_URL"},
		{mode: authnModeEnvironment, unauthorizedHint: "conjur login", unclassifiedHint: "CONJUR_APPLIANCE_URL"},
	}

	for _, tc := range testCases {
		t.Run(string(tc.mode), func(t *testing.T) {
			unauthorized := newRetrieveError(tc.mode,
				&response.ConjurError{Code: http.StatusUnauthorized})
			assertCredentialFetchError(t, unauthorized, providererrors.ErrAuthFailed, tc.unauthorizedHint)
			if tc.mode != authnModeAPIKey {
				assert.NotContains(t, unauthorized.Error(), "CONJUR_AUTHN_API_KEY")
			}

			unclassified := newRetrieveError(tc.mode,
				errors.New("token parse failure"))
			assertCredentialFetchError(t, unclassified, providererrors.ErrRetrieveFailed, tc.unclassifiedHint)
		})
	}
}

func TestGetValues_NotFoundMessageIsActionable(t *testing.T) {
	// CT-09
	client := &mockConjurClient{retrieveErrs: []error{&response.ConjurError{
		Code: http.StatusNotFound,
		Details: &response.ConjurErrorDetails{
			Code:    "not_found",
			Message: "CONJ00076E Variable myaccount:variable:db-password is empty or not found.",
		},
	}}}
	provider := newAPIKeyProviderWithClient(t, client, map[string]string{"CONJUR_ACCOUNT": "myaccount"})

	values, err := provider.GetValues("db-password")

	require.NoError(t, err)
	fetchErr := values["db-password"].Error
	assertCredentialFetchError(t, fetchErr, providererrors.ErrCredentialMissing, "The Conjur variable was not found")
	assertOpaque(t, fetchErr)
	message := fetchErr.(*providererrors.CredentialFetchError).Message
	assert.Contains(t, message, "variable path is correct")
	assert.NotContains(t, strings.ToLower(message), "sdk")
	assert.NotContains(t, message, "CONJ0", "Conjur server error text must not be exposed")
	assert.NotContains(t, message, "/", "no file paths")
	assert.NotRegexp(t, regexp.MustCompile(`\d`), message, "no numeric codes or retry counts")
}

func TestVariableIDNormalization(t *testing.T) {
	// CT-10
	testCases := []struct {
		id         string
		variableID string
	}{
		{id: "db-password", variableID: "myaccount:variable:db-password"},
		{id: "variable:db-password", variableID: "myaccount:variable:db-password"},
		{id: "other:variable:db-password", variableID: "other:variable:db-password"},
		{id: "myaccount:variable:a:b", variableID: "myaccount:variable:a:b"},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			client := &mockConjurClient{}
			provider := newAPIKeyProviderWithClient(t, client, map[string]string{"CONJUR_ACCOUNT": "myaccount"})

			values, err := provider.GetValues(tc.id)

			require.NoError(t, err)
			assert.NoError(t, values[tc.id].Error)
			assert.Equal(t, []string{tc.variableID}, client.variableIDs)
			assert.Empty(t, client.loginPairs)
		})
	}
}

func TestGetValues_AccessToken(t *testing.T) {
	t.Run("CT-11 P1 authenticates with the login pair captured at factory time", func(t *testing.T) {
		client := &mockConjurClient{}
		provider := newAPIKeyProviderWithClient(t, client, nil)
		t.Setenv("CONJUR_AUTHN_LOGIN", "changed")
		t.Setenv("CONJUR_AUTHN_API_KEY", "new-key-new-key")

		values, err := provider.GetValues("accessToken")

		require.NoError(t, err)
		assert.NoError(t, values["accessToken"].Error)
		assert.Equal(t, []byte("token"), values["accessToken"].Value)
		assert.Equal(t, []authn.LoginPair{{Login: "admin", APIKey: "api-key"}}, client.loginPairs)
		assert.Empty(t, client.variableIDs, "RetrieveSecret must not be called for accessToken")
	})

	for _, tc := range []struct {
		description string
		env         map[string]string
		mode        authnMode
	}{
		{
			description: "CT-11 P2 token file mode is rejected",
			env:         map[string]string{"CONJUR_AUTHN_TOKEN_FILE": "/run/conjur/token"},
			mode:        authnModeTokenFile,
		},
		{
			description: "CT-11 P3 K8s mode is rejected",
			env: map[string]string{
				"CONJUR_AUTHN_URL":       testApplianceURL + "/authn-k8s/test",
				"CONJUR_AUTHN_LOGIN":     "host/conjur/authn-k8s/test/apps/secretless",
				"MY_POD_NAME":            "secretless",
				"MY_POD_NAMESPACE":       "default",
				"CONJUR_SSL_CERTIFICATE": "dummy-cert",
			},
			mode: authnModeK8s,
		},
		{
			description: "CT-11 P4 environment mode is rejected",
			mode:        authnModeEnvironment,
		},
		{
			description: "CT-11 login without API key is rejected",
			env:         map[string]string{"CONJUR_AUTHN_LOGIN": "admin"},
			mode:        authnModeEnvironment,
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			setTestEnv(t, testApplianceURL, tc.env)
			factory := &mockClientFactory{}
			provider, err := newProvider(
				plugin_v1.ProviderOptions{Name: "conjur"},
				factory.newClient,
			)
			require.NoError(t, err)
			require.Equal(t, tc.mode, provider.mode)

			values, err := provider.GetValues("accessToken")

			require.NoError(t, err)
			assert.Nil(t, values["accessToken"].Value)
			assertCredentialFetchError(t, values["accessToken"].Error, providererrors.ErrAuthFailed,
				"requires Conjur API key authentication")
			assert.Zero(t, factory.calls.Load())
		})
	}

	for _, tc := range []struct {
		description      string
		err              error
		expectedCode     providererrors.CredentialFetchCode
		messageSubstring string
	}{
		{
			description:      "401 from Conjur",
			err:              &response.ConjurError{Code: http.StatusUnauthorized, Message: "Unauthorized"},
			expectedCode:     providererrors.ErrAuthFailed,
			messageSubstring: "Conjur rejected the API key of the configured login",
		},
		{
			description:      "404 from Conjur",
			err:              &response.ConjurError{Code: http.StatusNotFound, Message: "404 Not Found"},
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "unexpected response while requesting an access token",
		},
		{
			description:      "429 from Conjur",
			err:              &response.ConjurError{Code: http.StatusTooManyRequests, Message: "Too Many Requests"},
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "Conjur server is healthy",
		},
		{
			description:      "500 from Conjur",
			err:              &response.ConjurError{Code: http.StatusInternalServerError, Message: "Internal Server Error"},
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "Conjur server is healthy",
		},
		{
			description:      "network error",
			err:              connectionRefusedError(testApplianceURL + "/authn/dev/admin/authenticate"),
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "could not connect to Conjur while",
		},
		{
			description:      "TLS certificate verification error",
			err:              certificateVerificationError(testApplianceURL + "/authn/dev/admin/authenticate"),
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "could not verify the TLS certificate of Conjur while",
		},
		{
			description:      "non-HTTP error",
			err:              errors.New("token parse failure"),
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "unexpected response while requesting an access token",
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			const apiKey = "fake-key-fake-key"
			logs := captureLog(t)
			client := &mockConjurClient{authenticateErr: tc.err}
			provider := newAPIKeyProviderWithClient(t, client, map[string]string{"CONJUR_AUTHN_API_KEY": apiKey})

			values, err := provider.GetValues("accessToken")

			require.NoError(t, err)
			fetchErr := values["accessToken"].Error
			assertCredentialFetchError(t, fetchErr, tc.expectedCode, tc.messageSubstring)
			assertOpaque(t, fetchErr)
			assert.NotContains(t, fetchErr.Error(), apiKey)
			assert.NotContains(t, logs.String(), apiKey)
			assert.Contains(t, logs.String(), "WARN: Conjur provider could not authenticate 'admin'")
		})
	}
}

// TestGetValues_RealClient checks the error mapping against the errors the
// real Conjur client returns, rather than against hand-built ones.
func TestGetValues_RealClient(t *testing.T) {
	token := accessToken(t, "admin")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/authn/dev/admin/authenticate":
			apiKey, _ := io.ReadAll(r.Body)
			if string(apiKey) != "api-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Write(token)
		case "/secrets/dev/variable/missing":
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"code":"not_found","message":"CONJ00076E Variable dev:variable:missing is empty or not found."}}`))
		case "/secrets/dev/variable/denied":
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":{"code":"forbidden","message":"Forbidden"}}`))
		case "/secrets/dev/variable/db-password":
			w.Write([]byte("s3cr3t"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	closedServer := httptest.NewTLSServer(http.NotFoundHandler())
	closedServer.Close()

	testCases := []struct {
		description      string
		applianceURL     string
		apiKey           string
		id               string
		expectedCode     providererrors.CredentialFetchCode
		messageSubstring string
	}{
		{
			description:      "404 for a variable",
			applianceURL:     server.URL,
			apiKey:           "api-key",
			id:               "missing",
			expectedCode:     providererrors.ErrCredentialMissing,
			messageSubstring: "The Conjur variable was not found",
		},
		{
			description:      "404 without a Conjur error body",
			applianceURL:     server.URL,
			apiKey:           "api-key",
			id:               "unrouted",
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "unexpected response while retrieving the variable",
		},
		{
			description:      "403 for a variable",
			applianceURL:     server.URL,
			apiKey:           "api-key",
			id:               "denied",
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "access was denied",
		},
		{
			description:      "401 on login for a variable",
			applianceURL:     server.URL,
			apiKey:           "bad-key-bad-key",
			id:               "db-password",
			expectedCode:     providererrors.ErrAuthFailed,
			messageSubstring: "CONJUR_AUTHN_API_KEY",
		},
		{
			description:      "401 on login for accessToken",
			applianceURL:     server.URL,
			apiKey:           "bad-key-bad-key",
			id:               "accessToken",
			expectedCode:     providererrors.ErrAuthFailed,
			messageSubstring: "Conjur rejected the API key of the configured login",
		},
		{
			description:      "unreachable Conjur",
			applianceURL:     closedServer.URL,
			apiKey:           "api-key",
			id:               "db-password",
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "could not connect to Conjur while",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			setTestEnv(t, tc.applianceURL, map[string]string{
				"CONJUR_AUTHN_LOGIN":     "admin",
				"CONJUR_AUTHN_API_KEY":   tc.apiKey,
				"CONJUR_SSL_CERTIFICATE": certPEM(server),
			})
			provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "conjur"})
			require.NoError(t, err)

			values, err := provider.GetValues(tc.id)

			require.NoError(t, err)
			assert.Nil(t, values[tc.id].Value)
			assertCredentialFetchError(t, values[tc.id].Error, tc.expectedCode, tc.messageSubstring)
			assertOpaque(t, values[tc.id].Error)
			assert.NotContains(t, values[tc.id].Error.Error(), "CONJ00076E")
			assert.NotContains(t, values[tc.id].Error.Error(), tc.apiKey)
		})
	}

	t.Run("succeeds with the right API key", func(t *testing.T) {
		setTLSTestEnv(t, server, map[string]string{
			"CONJUR_AUTHN_LOGIN":   "admin",
			"CONJUR_AUTHN_API_KEY": "api-key",
		})
		provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "conjur"})
		require.NoError(t, err)

		testutils.CanProvide(provider, "db-password", "s3cr3t")(t)
	})

	t.Run("untrusted server certificate", func(t *testing.T) {
		tlsServer := httptest.NewTLSServer(http.NotFoundHandler())
		defer tlsServer.Close()
		setTestEnv(t, tlsServer.URL, map[string]string{
			"CONJUR_AUTHN_LOGIN":     "admin",
			"CONJUR_AUTHN_API_KEY":   "api-key",
			"CONJUR_SSL_CERTIFICATE": "",
			"CONJUR_CERT_FILE":       "",
		})
		provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "conjur"})
		require.NoError(t, err)

		values, err := provider.GetValues("db-password")

		require.NoError(t, err)
		assertCredentialFetchError(t, values["db-password"].Error, providererrors.ErrRetrieveFailed,
			"could not verify the TLS certificate of Conjur while")
		assertOpaque(t, values["db-password"].Error)
	})

	t.Run("first-use timeout", func(t *testing.T) {
		release := make(chan struct{})
		slowServer := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			<-release
		}))
		defer slowServer.Close()
		defer close(release)
		setTLSTestEnv(t, slowServer, map[string]string{
			"CONJUR_AUTHN_LOGIN":   "admin",
			"CONJUR_AUTHN_API_KEY": "api-key",
			"CONJUR_HTTP_TIMEOUT":  "1",
		})
		provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "conjur"})
		require.NoError(t, err)

		values, err := provider.GetValues("db-password")

		require.NoError(t, err)
		assertCredentialFetchError(t, values["db-password"].Error, providererrors.ErrRetrieveFailed,
			"could not connect to Conjur while")
		assertOpaque(t, values["db-password"].Error)
	})

	t.Run("invalid SSL certificate", func(t *testing.T) {
		setTestEnv(t, testApplianceURL, map[string]string{
			"CONJUR_AUTHN_LOGIN":     "admin",
			"CONJUR_AUTHN_API_KEY":   "api-key",
			"CONJUR_SSL_CERTIFICATE": "not a certificate",
		})
		provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "conjur"})
		require.NoError(t, err)

		values, err := provider.GetValues("db-password")

		require.NoError(t, err)
		assertCredentialFetchError(t, values["db-password"].Error, providererrors.ErrConfigInvalid,
			"CONJUR_SSL_CERTIFICATE")
		assertOpaque(t, values["db-password"].Error)
	})
}

// TestGetValues_RealClient_ReauthenticatesAfterTokenExpiry checks that, in the
// API key mode, an access token whose TTL elapses between requests is replaced
// by logging in again, with no error reaching the caller.
func TestGetValues_RealClient_ReauthenticatesAfterTokenExpiry(t *testing.T) {
	// Each token is issued when it is requested, with a lifetime short enough for
	// the SDK to refresh it, at 85% of that, before the second request. A token
	// that was already past that point when issued would be refreshed again by the
	// request that follows the refresh.
	const tokenLifetime = 2 * time.Second
	var logins atomic.Int32
	var mu sync.Mutex
	usedTokens := map[string]bool{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/authn/dev/admin/authenticate":
			now := time.Now()
			w.Write(accessTokenWithClaims(t, map[string]interface{}{
				"sub": "admin",
				"iat": now.Unix(),
				"exp": now.Add(tokenLifetime).Unix(),
				"jti": int(logins.Add(1)),
			}))
		case "/secrets/dev/variable/db-password":
			mu.Lock()
			defer mu.Unlock()
			// Each token expires after its first use, as a Conjur token does
			// once its TTL elapses, so reusing it is rejected.
			authorization := r.Header.Get("Authorization")
			if usedTokens[authorization] {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			usedTokens[authorization] = true
			w.Write([]byte("s3cr3t"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	setTLSTestEnv(t, server, map[string]string{
		"CONJUR_AUTHN_LOGIN":   "admin",
		"CONJUR_AUTHN_API_KEY": "api-key",
	})
	provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "conjur"})
	require.NoError(t, err)

	testutils.CanProvide(provider, "db-password", "s3cr3t")(t)
	assert.Equal(t, int32(1), logins.Load(), "a fresh token is not refreshed again by the retrieval")

	time.Sleep(tokenLifetime)
	testutils.CanProvide(provider, "db-password", "s3cr3t")(t)

	assert.Equal(t, int32(2), logins.Load())
}

func TestProvider_LazyClientInit_ConfigInvalid(t *testing.T) {
	t.Run("configuration cannot be loaded", func(t *testing.T) {
		setTestEnv(t, testApplianceURL, nil)
		require.NoError(t, os.WriteFile(os.Getenv("CONJURRC"), []byte("appliance_url: [unclosed"), 0600))
		factory := &mockClientFactory{}
		provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, factory.newClient)
		require.NoError(t, err)

		_, err = provider.GetValue("db/password")

		assertCredentialFetchError(t, err, providererrors.ErrConfigInvalid, "valid YAML")
		assertOpaque(t, err)
		assert.Zero(t, factory.calls.Load())
	})

	t.Run("configuration is incomplete", func(t *testing.T) {
		setTestEnv(t, "", map[string]string{
			"CONJUR_AUTHN_LOGIN":   "admin",
			"CONJUR_AUTHN_API_KEY": "api-key",
		})
		provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "conjur"})
		require.NoError(t, err)

		values, err := provider.GetValues("db/password")

		require.NoError(t, err)
		assertCredentialFetchError(t, values["db/password"].Error, providererrors.ErrConfigInvalid, "CONJUR_APPLIANCE_URL")
		assertOpaque(t, values["db/password"].Error)
	})
}

func TestProvider_GetValue_AccessTokenWithoutCredentials_NoInit(t *testing.T) {
	setTestEnv(t, testApplianceURL, nil)
	factory := &mockClientFactory{}
	provider, err := newProvider(
		plugin_v1.ProviderOptions{Name: "conjur"},
		factory.newClient,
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

	return accessTokenWithClaims(t, map[string]interface{}{"sub": subject, "iat": time.Now().Unix()})
}

// accessTokenWithClaims returns a Conjur access token with the given payload
// claims.
func accessTokenWithClaims(t *testing.T, claims map[string]interface{}) []byte {
	t.Helper()

	payload, err := json.Marshal(claims)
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
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			description: "CT-02 token file path is captured at factory time",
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
			setTLSTestEnv(t, server, tc.env)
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

func Test_fetchAccessTokenLoop_NilAuthenticator(t *testing.T) {
	logs := captureLog(t)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		fetchAccessTokenLoop(context.Background(), nil, "/run/conjur/access-token", refreshOptions{})
	}()

	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("fetchAccessTokenLoop did not return without an authenticator")
	}
	assert.Contains(t, logs.String(), "without a Kubernetes authenticator")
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

func Test_authenticateWithBackoff_Succeeds(t *testing.T) {
	m := &mockAuthenticatorSuccess{}
	err := authenticateWithBackoff(context.Background(), m, newDefaultBackOff())
	assert.NoError(t, err)
	assert.True(t, m.called, "Authenticate should have been called")
}

func Test_authenticateWithBackoff_RetriesFailure(t *testing.T) {
	m := &mockAuthenticatorOnce{}
	err := authenticateWithBackoff(context.Background(), m, newTestBackOff(time.Second))
	assert.NoError(t, err)
	assert.Equal(t, 2, m.calls)
}

// CT-02 (P2 token file) and CT-04 (P4 environment): the configuration is
// loaded read-only once, on the first use.
func TestProvider_LazyClientInit_ReadOnlyStorageOnFirstUse(t *testing.T) {
	testCases := []struct {
		description     string
		env             map[string]string
		storageDisabled bool
	}{
		{
			description:     "CT-02 P2 token file",
			env:             map[string]string{"CONJUR_AUTHN_TOKEN_FILE": "/run/conjur/access-token"},
			storageDisabled: true,
		},
		{description: "CT-04 P4 environment"},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			setTestEnv(t, testApplianceURL, tc.env)
			factory := &mockClientFactory{}
			provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, factory.newClient)
			require.NoError(t, err)
			assert.Equal(t, int32(0), factory.calls.Load(), "nothing is configured before the first use")

			// The provider captures the token file path now, and newClient passes
			// it on, whatever the environment says by the first use. The client
			// factory here is a mock, so that it reaches NewClientFromTokenFile
			// is checked with the real SDK by
			// TestProviderFactory_DefaultClientFactoryUsesModeCredentials.
			if tokenFile := tc.env["CONJUR_AUTHN_TOKEN_FILE"]; tokenFile != "" {
				t.Setenv("CONJUR_AUTHN_TOKEN_FILE", "/run/conjur/changed-token")
				assert.Equal(t, tokenFile, provider.tokenFile)
			}

			for range 2 {
				_, err = provider.GetValue("db/password")
				require.NoError(t, err)
			}

			assert.Equal(t, int32(1), factory.calls.Load())
			assert.Equal(t, testApplianceURL, factory.gotConfig.ApplianceURL)
			assert.Equal(t, conjurapi.CredentialStorageModeReadOnly, factory.gotConfig.CredentialStorageMode)
			assert.Equal(t, tc.storageDisabled, factory.gotConfig.CredentialStorage == conjurapi.CredentialStorageNone)
		})
	}
}

// LoadConfig doesn't fail for a missing ~/.conjurrc, so an incomplete
// configuration fails when the client is constructed. It is the operator's
// configuration to fix, not a session to log in to.
func TestProvider_EnvironmentMode_IncompleteConfiguration_IsConfigInvalid(t *testing.T) {
	testCases := []struct {
		description string
		env         map[string]string
		want        []string
	}{
		{
			"no .conjurrc and no CONJUR_* settings",
			map[string]string{"CONJUR_APPLIANCE_URL": "", "CONJUR_ACCOUNT": ""},
			[]string{"no .conjurrc found at", "CONJUR_APPLIANCE_URL", "CONJUR_ACCOUNT"},
		},
		{"no appliance URL", map[string]string{"CONJUR_APPLIANCE_URL": ""}, []string{"CONJUR_APPLIANCE_URL"}},
		{"no account", map[string]string{"CONJUR_ACCOUNT": ""}, []string{"CONJUR_ACCOUNT"}},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			setTestEnv(t, testApplianceURL, tc.env)
			t.Setenv("HOME", t.TempDir())
			logs := captureLog(t)
			factory := &mockClientFactory{}
			provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, factory.newClient)
			require.NoError(t, err)

			_, err = provider.GetValue("db/password")

			assertConfigInvalid(t, err, tc.want...)
			assert.NotContains(t, err.Error(), "login", "logging in can't fix the configuration")
			assert.Zero(t, factory.calls.Load(), "no client is constructed from an invalid configuration")
			assert.Contains(t, logs.String(), "configuration is invalid", "the cause is logged")
		})
	}
}

// The environment can set the credential storage mode, and that wins over the
// default the provider sets, so the provider sets the mode on the loaded
// configuration too: it must never write or refresh stored credentials.
func TestProvider_loadConfig_ReadOnlyWhateverTheEnvironmentSays(t *testing.T) {
	for _, mode := range []authnMode{authnModeAPIKey, authnModeTokenFile, authnModeK8s, authnModeEnvironment} {
		t.Run(string(mode), func(t *testing.T) {
			setTestEnv(t, testApplianceURL, map[string]string{"CONJUR_CREDENTIAL_STORAGE_MODE": string(conjurapi.CredentialStorageModeReadWrite)})
			provider := &Provider{mode: mode}

			require.NoError(t, provider.loadConfig())

			assert.Equal(t, conjurapi.CredentialStorageModeReadOnly, provider.Config.CredentialStorageMode)
		})
	}
}

// Only the environment mode reads stored credentials. Opening file storage
// makes the SDK create an empty ~/.netrc, which the other modes must not do:
// their pods may have a read-only file system.
func TestProvider_loadConfig_DisablesCredentialStorageOutsideEnvironmentMode(t *testing.T) {
	for _, mode := range []authnMode{authnModeAPIKey, authnModeTokenFile, authnModeK8s, authnModeEnvironment} {
		t.Run(string(mode), func(t *testing.T) {
			setTestEnv(t, testApplianceURL, nil)
			provider := &Provider{mode: mode}

			require.NoError(t, provider.loadConfig())

			assert.Equal(t, conjurapi.CredentialStorageModeReadOnly, provider.Config.CredentialStorageMode)
			assert.Equal(t, mode != authnModeEnvironment, provider.Config.CredentialStorage == conjurapi.CredentialStorageNone)
		})
	}
}

func TestProvider_NonEnvironmentModesDoNotCreateNetrc(t *testing.T) {
	testCases := map[string]map[string]string{
		"P1 API key":    {"CONJUR_AUTHN_LOGIN": "admin", "CONJUR_AUTHN_API_KEY": "api-key"},
		"P2 token file": {"CONJUR_AUTHN_TOKEN_FILE": writeAccessTokenFile(t, "token-file")},
	}

	for description, env := range testCases {
		t.Run(description, func(t *testing.T) {
			home := t.TempDir()
			setTestEnv(t, testApplianceURL, env)
			t.Setenv("HOME", home)
			t.Setenv("CONJUR_CREDENTIAL_STORAGE", conjurapi.CredentialStorageFile)
			provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "conjur"})
			require.NoError(t, err)

			_, err = provider.(*Provider).conjurClient()

			require.NoError(t, err)
			assert.NoFileExists(t, filepath.Join(home, ".netrc"))
		})
	}
}

// A token, JWT or certificate set in the environment is used instead of a
// stored session, so the environment mode must not open credential storage for
// it: the SDK would create ~/.netrc, which fails on a read-only home.
func TestProvider_EnvironmentMode_ExplicitCredentialsDoNotOpenStorage(t *testing.T) {
	jwtFile := filepath.Join(t.TempDir(), "jwt")
	require.NoError(t, os.WriteFile(jwtFile, []byte("header.payload.signature"), 0600))

	testCases := map[string]map[string]string{
		"CONJUR_AUTHN_TOKEN": {"CONJUR_AUTHN_TOKEN": string(accessToken(t, "host/agent"))},
		"CONJUR_AUTHN_JWT_SERVICE_ID": {
			"CONJUR_AUTHN_JWT_SERVICE_ID": "k8s",
			"JWT_TOKEN_PATH":              jwtFile,
		},
	}

	for description, env := range testCases {
		for _, readOnly := range []bool{false, true} {
			name := description + map[bool]string{false: " / writable HOME", true: " / read-only HOME"}[readOnly]
			t.Run(name, func(t *testing.T) {
				home := t.TempDir()
				setTestEnv(t, testApplianceURL, env)
				t.Setenv("HOME", home)
				t.Setenv("CONJUR_CREDENTIAL_STORAGE", conjurapi.CredentialStorageFile)
				if readOnly {
					require.NoError(t, os.Chmod(home, 0500))
					t.Cleanup(func() { _ = os.Chmod(home, 0700) })
				}
				provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "conjur"})
				require.NoError(t, err)

				_, err = provider.(*Provider).conjurClient()

				require.NoError(t, err)
				assert.Equal(t, authnModeEnvironment, provider.(*Provider).mode)
				assert.NoFileExists(t, filepath.Join(home, ".netrc"))
			})
		}
	}
}

func TestReadsStoredCredentials(t *testing.T) {
	jwtFile := filepath.Join(t.TempDir(), "jwt")
	testCases := []struct {
		description string
		env         map[string]string
		config      conjurapi.Config
		want        bool
	}{
		{"nothing set", nil, conjurapi.Config{}, true},
		{"oidc", nil, conjurapi.Config{AuthnType: "oidc"}, true},
		{"cloud", nil, conjurapi.Config{AuthnType: conjurapi.AuthnTypeCloud}, true},
		{"token", map[string]string{"CONJUR_AUTHN_TOKEN": "token"}, conjurapi.Config{}, false},
		{"JWT service ID", map[string]string{"CONJUR_AUTHN_JWT_SERVICE_ID": "k8s"}, conjurapi.Config{}, false},
		{"JWT file", nil, conjurapi.Config{JWTFilePath: jwtFile}, false},
		{"cert", nil, conjurapi.Config{AuthnType: "cert"}, false},
		{"iam", nil, conjurapi.Config{AuthnType: "iam"}, false},
		{"azure", nil, conjurapi.Config{AuthnType: "azure"}, false},
		{"gcp", nil, conjurapi.Config{AuthnType: "gcp"}, false},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Setenv("CONJUR_AUTHN_TOKEN", "")
			t.Setenv("CONJUR_AUTHN_JWT_SERVICE_ID", "")
			for name, value := range tc.env {
				t.Setenv(name, value)
			}

			assert.Equal(t, tc.want, readsStoredCredentials(tc.config))
		})
	}
}

func TestProvider_EnvironmentMode_NoSession_RecoversAfterLogin(t *testing.T) {
	setTestEnv(t, testApplianceURL, nil)
	factory := &mockClientFactory{failFirstCall: true}
	provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, factory.newClient)
	require.NoError(t, err)

	values, err := provider.GetValues("db/password")

	require.NoError(t, err)
	assertCredentialFetchError(t, values["db/password"].Error, providererrors.ErrAuthFailed, "run `conjur login`")
	assert.NotContains(t, values["db/password"].Error.Error(), "conjur unreachable",
		"the SDK error must not cross the provider boundary")

	// The operator runs `conjur login`; the next request retries without a
	// restart.
	values, err = provider.GetValues("db/password")

	require.NoError(t, err)
	assert.NoError(t, values["db/password"].Error)
	assert.Equal(t, []byte("s3cr3t"), values["db/password"].Value)
	assert.Equal(t, int32(2), factory.calls.Load())
}

func TestProvider_EnvironmentMode_SessionRejected_RecoversAfterLogin(t *testing.T) {
	rejection := &response.ConjurError{Code: http.StatusUnauthorized, Message: "Unauthorized"}
	provider, factory := newEnvironmentModeProvider(t, &mockConjurClient{retrieveErrs: []error{rejection}})

	_, err := provider.GetValue("db/password")

	assertCredentialFetchError(t, err, providererrors.ErrAuthFailed, "run `conjur login`")

	// The client may hold credentials read when it was constructed, so it is
	// discarded: the next request constructs a client again, which reads
	// the session stored by the next `conjur login`.
	value, err := provider.GetValue("db/password")

	require.NoError(t, err)
	assert.Equal(t, []byte("s3cr3t"), value)
	assert.Equal(t, int32(2), factory.calls.Load())
}

// Until the operator logs in, every request is told so, and builds a client
// again, rather than the provider giving up or serving from the rejected one.
func TestProvider_EnvironmentMode_SessionStillRejected_ReportedOnEachRequest(t *testing.T) {
	rejection := &response.ConjurError{Code: http.StatusUnauthorized, Message: "Unauthorized"}
	provider, factory := newEnvironmentModeProvider(t, &mockConjurClient{retrieveErrs: []error{rejection, rejection, rejection}})

	for range 3 {
		_, err := provider.GetValue("db/password")
		assertCredentialFetchError(t, err, providererrors.ErrAuthFailed, "run `conjur login`")
	}

	value, err := provider.GetValue("db/password")

	require.NoError(t, err)
	assert.Equal(t, []byte("s3cr3t"), value)
	assert.Equal(t, int32(4), factory.calls.Load(), "a client is built again after each rejection")
}

func newEnvironmentModeProvider(t *testing.T, client *mockConjurClient) (*Provider, *mockClientFactory) {
	t.Helper()
	setTestEnv(t, testApplianceURL, nil)
	factory := &mockClientFactory{client: client}
	provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, factory.newClient)
	require.NoError(t, err)
	return provider, factory
}

// The provider holds no credentials in the environment mode, makes no login of
// its own, and reuses one client, so authentication is left to the SDK. It asks
// the SDK to refresh the token before each request, so a refresh failure is told
// from a retrieval failure; the SDK decides how to authenticate.
func TestProvider_EnvironmentMode_LeavesAuthenticationToTheSDK(t *testing.T) {
	client := &mockConjurClient{}
	provider, factory := newEnvironmentModeProvider(t, client)

	value, err := provider.GetValue("db/password")

	require.NoError(t, err)
	assert.Equal(t, []byte("s3cr3t"), value)
	// These are what the default ClientFactory would pass to the SDK as the
	// login and API key.
	assert.Empty(t, provider.Username)
	assert.Empty(t, provider.APIKey)

	// A second request is served by the client of the first.
	_, err = provider.GetValue("db/password")

	require.NoError(t, err)
	assert.Equal(t, int32(1), factory.calls.Load(), "the client must be built once and reused")

	client.mu.Lock()
	loginPairs, refreshCalls := client.loginPairs, client.refreshCalls
	client.mu.Unlock()
	assert.Empty(t, loginPairs, "the provider must not log in; the SDK does")
	assert.Equal(t, 2, refreshCalls, "the SDK refreshes the token once before each request")
}

// Conjur rejects the refresh of an expired stored OIDC session with 401 or, because
// the SDK then replays an empty authorization code, 400. The token is refreshed
// before the variable is requested, so a rejection is about the session whatever
// its status, and the variable is never requested.
func TestProvider_EnvironmentMode_FailedTokenRefresh_RecoversAfterLogin(t *testing.T) {
	for _, rejection := range []*response.ConjurError{
		{Code: http.StatusBadRequest, Message: "Bad Request"},
		{Code: http.StatusUnauthorized, Message: "Unauthorized"},
	} {
		t.Run(fmt.Sprintf("refresh answered %d", rejection.Code), func(t *testing.T) {
			client := &mockConjurClient{refreshErrs: []error{rejection}}
			provider, factory := newEnvironmentModeProvider(t, client)

			_, err := provider.GetValue("db/password")

			assertCredentialFetchError(t, err, providererrors.ErrAuthFailed, "run `conjur login`")
			assert.NotContains(t, err.Error(), "Bad Request", "the SDK error must not cross the provider boundary")
			assert.Equal(t, 1, client.refreshCalls)
			assert.Empty(t, client.variableIDs, "the variable is not requested without an access token")

			// The next request constructs a client again and succeeds.
			value, err := provider.GetValue("db/password")

			require.NoError(t, err)
			assert.Equal(t, []byte("s3cr3t"), value)
			assert.Equal(t, int32(2), factory.calls.Load())
		})
	}
}

// A refresh that fails for a reason that says nothing about the session (Conjur
// unreachable or answering 5xx, a failure inside the SDK) is reported as such and
// the client is kept.
func TestProvider_EnvironmentMode_FailedTokenRefresh_NotMappedToSession(t *testing.T) {
	testCases := []struct {
		description      string
		refreshErr       error
		expectedCode     providererrors.CredentialFetchCode
		messageSubstring string
	}{
		{
			"refresh cannot reach Conjur",
			&url.Error{Op: "Post", URL: testApplianceURL, Err: errors.New("connection refused")},
			providererrors.ErrRetrieveFailed, "could not connect to Conjur while authenticating",
		},
		{
			"refresh answered 503",
			&response.ConjurError{Code: http.StatusServiceUnavailable},
			providererrors.ErrRetrieveFailed, "Conjur server is healthy",
		},
		{
			"refresh failed inside the SDK",
			errors.New("authenticator not initialized"),
			providererrors.ErrRetrieveFailed, "unexpected response while authenticating",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			client := &mockConjurClient{refreshErrs: []error{tc.refreshErr}}
			provider, factory := newEnvironmentModeProvider(t, client)

			_, err := provider.GetValue("db/password")

			assertCredentialFetchError(t, err, tc.expectedCode, tc.messageSubstring)
			assert.NotContains(t, err.Error(), "conjur login", "must not be reported as a session failure")
			assert.Empty(t, client.variableIDs)

			_, err = provider.GetValue("db/password")
			require.NoError(t, err)
			assert.Equal(t, int32(1), factory.calls.Load(), "the client is kept")
		})
	}
}

// A 400 from the variable request is about the request, not the session: the
// token was refreshed first, so it is returned as it is, without refreshing the
// token again to find out, and the client is kept.
func TestProvider_EnvironmentMode_BadRequest_NotMappedToSession(t *testing.T) {
	badRequest := &response.ConjurError{Code: http.StatusBadRequest, Message: "Bad Request"}
	client := &mockConjurClient{retrieveErrs: []error{badRequest}}
	provider, factory := newEnvironmentModeProvider(t, client)

	_, err := provider.GetValue("db/password")

	assertCredentialFetchError(t, err, providererrors.ErrRetrieveFailed, "unexpected response")
	assert.NotContains(t, err.Error(), "conjur login", "must not be reported as a session failure")
	assert.Equal(t, 1, client.refreshCalls, "the token is not refreshed again to diagnose the 400")

	_, err = provider.GetValue("db/password")
	require.NoError(t, err)
	assert.Equal(t, int32(1), factory.calls.Load(), "the client is kept")
}

// A refresh rejected outside the stored-session mode is a credential problem
// with the hint of that mode; the client is kept, because it has no session to
// replace.
func TestProvider_GetValue_FailedTokenRefresh_HintMatchesMode(t *testing.T) {
	testCases := []struct {
		description string
		env         map[string]string
		hint        string
	}{
		{"P1", map[string]string{"CONJUR_AUTHN_LOGIN": "admin", "CONJUR_AUTHN_API_KEY": "api-key"}, "CONJUR_AUTHN_API_KEY"},
		{"P2", map[string]string{"CONJUR_AUTHN_TOKEN_FILE": "/run/conjur/access-token"}, "CONJUR_AUTHN_TOKEN_FILE"},
	}

	for _, tc := range testCases {
		for _, status := range []int{http.StatusUnauthorized, http.StatusBadRequest} {
			t.Run(fmt.Sprintf("%s refresh answered %d", tc.description, status), func(t *testing.T) {
				setTestEnv(t, testApplianceURL, tc.env)
				client := &mockConjurClient{refreshErrs: []error{&response.ConjurError{Code: status}}}
				factory := &mockClientFactory{client: client}
				provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, factory.newClient)
				require.NoError(t, err)

				_, err = provider.GetValue("db/password")

				assertCredentialFetchError(t, err, providererrors.ErrAuthFailed, tc.hint)
				assert.Empty(t, client.variableIDs)
				_, err = provider.GetValue("db/password")
				require.NoError(t, err)
				assert.Equal(t, int32(1), factory.calls.Load(), "the client is kept")
			})
		}
	}
}

// The token-file mode reads the access token from the file, so a refresh that
// fails outside HTTP and the network failed to read or parse it.
func TestProvider_TokenFileMode_UnreadableToken(t *testing.T) {
	setTestEnv(t, testApplianceURL, map[string]string{"CONJUR_AUTHN_TOKEN_FILE": "/run/conjur/access-token"})
	client := &mockConjurClient{refreshErrs: []error{errors.New("open /run/conjur/access-token: no such file")}}
	provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, (&mockClientFactory{client: client}).newClient)
	require.NoError(t, err)

	_, err = provider.GetValue("db/password")

	assertCredentialFetchError(t, err, providererrors.ErrRetrieveFailed, "CONJUR_AUTHN_TOKEN_FILE")
	assert.NotContains(t, err.Error(), "no such file")
	assert.Empty(t, client.variableIDs)
}

// Each request refreshes the access token once, before requesting the variable,
// and never again to diagnose a failure.
func TestProvider_GetValue_RefreshesTokenOncePerRequest(t *testing.T) {
	testCases := []struct {
		description string
		env         map[string]string
		retrieveErr error
	}{
		{"P4 success", nil, nil},
		{"P4 401", nil, &response.ConjurError{Code: http.StatusUnauthorized}},
		{"P4 403", nil, &response.ConjurError{Code: http.StatusForbidden}},
		{"P4 404", nil, &response.ConjurError{Code: http.StatusNotFound}},
		{"P1 400", map[string]string{"CONJUR_AUTHN_LOGIN": "admin", "CONJUR_AUTHN_API_KEY": "api-key"}, &response.ConjurError{Code: http.StatusBadRequest}},
		{"P2 400", map[string]string{"CONJUR_AUTHN_TOKEN_FILE": "/run/conjur/access-token"}, &response.ConjurError{Code: http.StatusBadRequest}},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			setTestEnv(t, testApplianceURL, tc.env)
			client := &mockConjurClient{}
			if tc.retrieveErr != nil {
				client.retrieveErrs = []error{tc.retrieveErr}
			}
			factory := &mockClientFactory{client: client}
			provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, factory.newClient)
			require.NoError(t, err)

			_, _ = provider.GetValue("db/password")

			assert.Equal(t, 1, client.refreshCalls)
		})
	}
}

// expiredAccessToken returns a copy of the access token that says it was issued
// an hour ago, so that the SDK considers it expired and refreshes it.
func expiredAccessToken(t *testing.T, token []byte) []byte {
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

// newStoredSessionProvider builds a P4 provider with the real SDK against
// applianceURL, with a .conjurrc that ends with conjurrcExtra and file storage
// in a temporary HOME, which it returns.
func newStoredSessionProvider(t *testing.T, server *httptest.Server, conjurrcExtra string) (plugin_v1.Provider, string) {
	t.Helper()

	applianceURL := server.URL
	home := t.TempDir()
	setTLSTestEnv(t, server, nil)
	t.Setenv("HOME", home)
	conjurrc := filepath.Join(home, ".conjurrc")
	conjurrcContent := fmt.Sprintf("appliance_url: %s\naccount: dev\n%s", applianceURL, conjurrcExtra)
	require.NoError(t, os.WriteFile(conjurrc, []byte(conjurrcContent), 0600))
	t.Setenv("CONJURRC", conjurrc)
	t.Setenv("CONJUR_CREDENTIAL_STORAGE", conjurapi.CredentialStorageFile)
	for _, name := range []string{"CONJUR_AUTHN_TYPE", "CONJUR_SERVICE_ID", "CONJUR_CREDENTIAL_STORAGE_MODE", "CONJUR_NETRC_PATH"} {
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}

	provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "conjur"})
	require.NoError(t, err)
	return provider, home
}

const oidcConjurrc = "authn_type: oidc\nservice_id: idp\n"

// The mock-based tests return the errors the SDK is believed to produce. This
// one uses the real SDK, with a stored OIDC session, against a server that
// answers like Conjur's OIDC authenticator does for a refresh: 400, because the
// SDK replays an empty authorization code. IT-02 does the same against Conjur.
func TestProvider_EnvironmentMode_StoredOIDCSessionExpires_RealSDK(t *testing.T) {
	var refreshes atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/authn-oidc/idp/dev/authenticate":
			refreshes.Add(1)
			http.Error(w, "CONJ00009E Field 'code' is missing or empty in request body", http.StatusBadRequest)
		case strings.HasPrefix(r.URL.Path, "/secrets/dev/variable/"):
			w.Write([]byte("s3cr3t"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	provider, home := newStoredSessionProvider(t, server, oidcConjurrc)
	netrc, err := storage.NewNetrcStorageProvider(filepath.Join(home, ".netrc"), server.URL+"/authn-oidc/idp")
	require.NoError(t, err)
	token := accessToken(t, "alice")
	require.NoError(t, netrc.StoreAuthnToken(token))

	t.Run("Provides with a valid stored session", testutils.CanProvide(provider, "db/password", "s3cr3t"))
	assert.Zero(t, refreshes.Load(), "a valid token is not refreshed")

	require.NoError(t, netrc.StoreAuthnToken(expiredAccessToken(t, token)))

	values, err := provider.GetValues("db/password")

	require.NoError(t, err)
	assertCredentialFetchError(t, values["db/password"].Error, providererrors.ErrAuthFailed, "run `conjur login`")
	assert.Positive(t, refreshes.Load(), "the SDK tried to refresh the expired token")

	require.NoError(t, netrc.StoreAuthnToken(token))
	t.Run("Provides again after conjur login", testutils.CanProvide(provider, "db/password", "s3cr3t"))
}

// A 400 is put down to an expired session only if refreshing the token fails
// again. This pins the SDK behaviour that relies on: with a valid stored OIDC
// session, RefreshToken does nothing, so a real bad request is not mistaken for
// an expired session.
func TestProvider_EnvironmentMode_ValidStoredOIDCSession_VariableErrors_RealSDK(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var refreshes, retrievals atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/authn-oidc/idp/dev/authenticate":
					refreshes.Add(1)
					http.Error(w, "CONJ00009E Field 'code' is missing or empty in request body", http.StatusBadRequest)
				case strings.HasPrefix(r.URL.Path, "/secrets/dev/variable/"):
					retrievals.Add(1)
					http.Error(w, "variable error", status)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			provider, home := newStoredSessionProvider(t, server, oidcConjurrc)
			netrc, err := storage.NewNetrcStorageProvider(filepath.Join(home, ".netrc"), server.URL+"/authn-oidc/idp")
			require.NoError(t, err)
			require.NoError(t, netrc.StoreAuthnToken(accessToken(t, "alice")))

			for i := 0; i < 2; i++ {
				_, err := provider.(*Provider).GetValue("db/password")

				wantMessage := map[int]string{
					http.StatusBadRequest: "unexpected response",
					http.StatusForbidden:  "access was denied",
				}[status]
				assertCredentialFetchError(t, err, providererrors.ErrRetrieveFailed, wantMessage)
				assert.NotContains(t, err.Error(), "conjur login", "must not be reported as a session failure")
				assert.NotContains(t, err.Error(), "variable error", "the SDK error must not cross the provider boundary")
			}
			assert.Zero(t, refreshes.Load(), "a valid session is not refreshed")
			assert.Equal(t, int32(2), retrievals.Load())
		})
	}
}

// A stored API key is read once, when the client is built, so after `conjur
// login` stores a new one, the client Conjur rejected must be discarded for the
// next request to use it. With a stored OIDC session the SDK re-reads the token
// on every request, so only this test fails without the discard.
func TestProvider_EnvironmentMode_StoredAPIKeyRotated_RealSDK(t *testing.T) {
	token := accessToken(t, "alice")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/authn/dev/"):
			apiKey, err := io.ReadAll(r.Body)
			if err != nil || string(apiKey) != "new-api-key" {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
			w.Write(token)
		case strings.HasPrefix(r.URL.Path, "/secrets/dev/variable/"):
			w.Write([]byte("s3cr3t"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	provider, home := newStoredSessionProvider(t, server, "")
	netrc, err := storage.NewNetrcStorageProvider(filepath.Join(home, ".netrc"), server.URL+"/authn")
	require.NoError(t, err)
	require.NoError(t, netrc.StoreCredentials("alice", "old-api-key"))

	values, err := provider.GetValues("db/password")

	require.NoError(t, err)
	assertCredentialFetchError(t, values["db/password"].Error, providererrors.ErrAuthFailed, "run `conjur login`")

	require.NoError(t, netrc.StoreCredentials("alice", "new-api-key"))
	t.Run("Provides with the new API key after conjur login", testutils.CanProvide(provider, "db/password", "s3cr3t"))
}

// A missing appliance URL is a configuration error in every mode, not an SDK
// error from the client constructor.
func TestProvider_GetValue_ConfigInvalidInEveryMode(t *testing.T) {
	testCases := map[string]map[string]string{
		"P1": {"CONJUR_AUTHN_LOGIN": "admin", "CONJUR_AUTHN_API_KEY": "api-key"},
		"P2": {"CONJUR_AUTHN_TOKEN_FILE": "/run/conjur/access-token"},
		"P4": nil,
	}

	for description, env := range testCases {
		t.Run(description, func(t *testing.T) {
			setTestEnv(t, "", env)
			factory := &mockClientFactory{}
			provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, factory.newClient)
			require.NoError(t, err)

			_, err = provider.GetValue("db/password")

			assertCredentialFetchError(t, err, providererrors.ErrConfigInvalid, "CONJUR_APPLIANCE_URL")
			assert.NotContains(t, err.Error(), "Must specify")
			assert.Zero(t, factory.calls.Load())
		})
	}
}

func TestProvider_discardClient_KeepsReplacedClient(t *testing.T) {
	stale, current := &mockConjurClient{}, &mockConjurClient{}
	provider := &Provider{Conjur: current}

	provider.discardClient(stale)

	assert.Same(t, current, provider.Conjur)

	provider.discardClient(current)

	assert.Nil(t, provider.Conjur)
}

// A rejected session discards the client, so concurrent requests rebuild it,
// and so reload the configuration, while others read the account from it.
func TestProvider_GetValue_ConcurrentSessionRejections(t *testing.T) {
	const requests, iterations = 8, 50
	setTestEnv(t, testApplianceURL, nil)
	rejection := &response.ConjurError{Code: http.StatusUnauthorized, Message: "Unauthorized"}
	// Every client Conjur rejects once.
	factory := func(conjurapi.Config, ...conjurapi.Telemetry) (ConjurClient, error) {
		return &mockConjurClient{retrieveErrs: []error{rejection}}, nil
	}
	provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, factory)
	require.NoError(t, err)

	// require must not be called off the test goroutine, so the goroutines only
	// use assert and count the outcomes.
	var rejected, provided atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				value, err := provider.GetValue("db/password")
				if err == nil {
					assert.Equal(t, []byte("s3cr3t"), value)
					provided.Add(1)
					continue
				}
				var fetchErr *providererrors.CredentialFetchError
				if assert.True(t, errors.As(err, &fetchErr), "expected a *CredentialFetchError, got %v", err) {
					assert.Equal(t, providererrors.ErrAuthFailed, fetchErr.Code)
					assert.Contains(t, fetchErr.Message, "run `conjur login`")
				}
				rejected.Add(1)
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, int32(requests*iterations), rejected.Load()+provided.Load())
	assert.Positive(t, rejected.Load(), "a rejection must have been reported")
	assert.Positive(t, provided.Load(), "a request must have succeeded on a replacement client")
}

// Like the stored-session test above, but `conjur login` was never run: there
// is an OIDC .conjurrc and no ~/.netrc entry.
func TestProvider_EnvironmentMode_NoStoredOIDCSession_RealSDK(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	provider, _ := newStoredSessionProvider(t, server, oidcConjurrc)

	values, err := provider.GetValues("db/password")

	require.NoError(t, err)
	assertCredentialFetchError(t, values["db/password"].Error, providererrors.ErrAuthFailed, "conjur login")
	message := values["db/password"].Error.Error()
	assert.NotContains(t, message, "No valid OIDC token found", "the SDK error must not cross the provider boundary")
	assert.NotContains(t, message, "OIDC")
	assert.Zero(t, requests.Load(), "no session means no request to Conjur")
}

func TestProvider_LazyClientInit_ConfigErrorsAreActionable(t *testing.T) {
	newTestProvider := func(t *testing.T, applianceURL string, env map[string]string) (*Provider, *mockClientFactory) {
		t.Helper()
		setTestEnv(t, applianceURL, env)
		factory := &mockClientFactory{}
		provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, factory.newClient)
		require.NoError(t, err)
		return provider, factory
	}

	t.Run("IT-10 no .conjurrc and nothing configured names the path", func(t *testing.T) {
		provider, factory := newTestProvider(t, "", map[string]string{"CONJUR_ACCOUNT": ""})
		path := os.Getenv("CONJURRC")

		values, err := provider.GetValues("db/password")

		require.NoError(t, err)
		assertConfigInvalid(t, values["db/password"].Error, "no .conjurrc found at "+path, "CONJUR_APPLIANCE_URL", "CONJUR_ACCOUNT")
		assertOpaque(t, values["db/password"].Error)
		assert.Zero(t, factory.calls.Load())
	})

	t.Run("no .conjurrc is fine when the environment configures everything", func(t *testing.T) {
		provider, _ := newTestProvider(t, testApplianceURL, nil)

		_, err := provider.GetValue("db/password")

		require.NoError(t, err)
	})

	t.Run("IT-11 a field missing from the .conjurrc is named", func(t *testing.T) {
		provider, factory := newTestProvider(t, "", map[string]string{"CONJUR_ACCOUNT": ""})
		path := os.Getenv("CONJURRC")
		require.NoError(t, os.WriteFile(path, []byte("appliance_url: "+testApplianceURL+"\n"), 0600))

		_, err := provider.GetValue("db/password")

		assertConfigInvalid(t, err, "missing account", "account in "+path, "CONJUR_ACCOUNT")
		assert.NotContains(t, err.Error(), "no .conjurrc found", "the file exists")
		assert.NotContains(t, err.Error(), "CONJUR_APPLIANCE_URL", "only the missing field is named")
		assert.Zero(t, factory.calls.Load())
	})

	t.Run("FF-20 an http appliance URL in the .conjurrc is rejected", func(t *testing.T) {
		provider, factory := newTestProvider(t, "", map[string]string{"CONJUR_ACCOUNT": ""})
		require.NoError(t, os.WriteFile(os.Getenv("CONJURRC"),
			[]byte("appliance_url: http://conjur.internal.example\naccount: dev\n"), 0600))

		_, err := provider.GetValue("db/password")

		assertConfigInvalid(t, err, "must use https://")
		assert.NotContains(t, err.Error(), "conjur.internal.example", "the URL is not repeated")
		assert.Zero(t, factory.calls.Load())
	})

	t.Run("FF-20 an http appliance URL in the environment is rejected in every mode", func(t *testing.T) {
		for description, env := range map[string]map[string]string{
			"P1": {"CONJUR_AUTHN_LOGIN": "admin", "CONJUR_AUTHN_API_KEY": "api-key"},
			"P2": {"CONJUR_AUTHN_TOKEN_FILE": "/run/conjur/access-token"},
			"P4": nil,
		} {
			t.Run(description, func(t *testing.T) {
				provider, factory := newTestProvider(t, "http://conjur.internal.example", env)

				_, err := provider.GetValue("db/password")

				assertConfigInvalid(t, err, "must use https://")
				assert.NotContains(t, err.Error(), "conjur.internal.example")
				assert.Zero(t, factory.calls.Load())
			})
		}
	})

	t.Run("a .conjurrc that is not valid YAML is reported as such", func(t *testing.T) {
		provider, _ := newTestProvider(t, testApplianceURL, nil)
		path := os.Getenv("CONJURRC")
		require.NoError(t, os.WriteFile(path, []byte("appliance_url: [unclosed"), 0600))
		logs := captureLog(t)

		_, err := provider.GetValue("db/password")

		assertConfigInvalid(t, err, path, "not valid YAML")
		assert.NotContains(t, err.Error(), "unclosed", "parser output is not returned")
		assert.Contains(t, logs.String(), "could not load configuration", "the cause is logged")
	})

	t.Run("a .conjurrc that cannot be read is reported as such", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can read any file")
		}
		provider, _ := newTestProvider(t, testApplianceURL, nil)
		path := os.Getenv("CONJURRC")
		require.NoError(t, os.WriteFile(path, []byte("account: dev\n"), 0000))

		_, err := provider.GetValue("db/password")

		assertConfigInvalid(t, err, path, "not readable")
		assert.NotContains(t, err.Error(), "YAML")
	})

	t.Run("a failed load is retried and recovers once the file is fixed", func(t *testing.T) {
		provider, _ := newTestProvider(t, testApplianceURL, nil)
		path := os.Getenv("CONJURRC")
		require.NoError(t, os.WriteFile(path, []byte("appliance_url: [unclosed"), 0600))
		_, err := provider.GetValue("db/password")
		assertConfigInvalid(t, err, "not valid YAML")

		require.NoError(t, os.WriteFile(path, []byte("appliance_url: "+testApplianceURL+"\naccount: dev\n"), 0600))
		time.Sleep(time.Millisecond) // initFailedAt must precede the next request

		_, err = provider.GetValue("db/password")

		require.NoError(t, err)
	})
}

func TestProvider_LazyClientInit_AuthnURLMustUseHTTPS(t *testing.T) {
	k8sEnv := func(authnURL string) map[string]string {
		return map[string]string{
			"CONJUR_AUTHN_URL":       authnURL,
			"CONJUR_AUTHN_LOGIN":     "host/conjur/authn-k8s/test/apps/secretless",
			"MY_POD_NAME":            "secretless",
			"MY_POD_NAMESPACE":       "default",
			"CONJUR_SSL_CERTIFICATE": "dummy-cert",
		}
	}

	t.Run("P3 rejects an http authn URL without a login attempt", func(t *testing.T) {
		setTestEnv(t, testApplianceURL, k8sEnv("http://conjur.internal.example/authn-k8s/test"))
		jwtTokenPath := filepath.Join(t.TempDir(), "jwt")
		require.NoError(t, os.WriteFile(jwtTokenPath, []byte("jwt"), 0600))
		t.Setenv("JWT_TOKEN_PATH", jwtTokenPath)
		provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, (&mockClientFactory{}).newClient)
		require.NoError(t, err, "the broker still starts")
		require.Equal(t, authnModeK8s, provider.mode)

		_, err = provider.GetValue("db/password")

		assertConfigInvalid(t, err, "CONJUR_AUTHN_URL", "must use https://")
		assertOpaque(t, err)
		assert.NotContains(t, err.Error(), "conjur.internal.example")
		assert.Nil(t, provider.Authenticator, "no login is attempted over http")
	})

	t.Run("an http authn URL that P1 ignores is not rejected", func(t *testing.T) {
		env := k8sEnv("http://conjur.internal.example/authn-k8s/test")
		env["CONJUR_AUTHN_LOGIN"] = "admin"
		env["CONJUR_AUTHN_API_KEY"] = "api-key"
		setTestEnv(t, testApplianceURL, env)
		provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, (&mockClientFactory{}).newClient)
		require.NoError(t, err)
		require.Equal(t, authnModeAPIKey, provider.mode)

		_, err = provider.GetValue("db/password")

		require.NoError(t, err)
	})

	t.Run("an http authn URL that is not an authn-k8s or authn-jwt endpoint is ignored by P4", func(t *testing.T) {
		setTestEnv(t, testApplianceURL, map[string]string{"CONJUR_AUTHN_URL": "http://conjur.internal.example/other"})
		provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, (&mockClientFactory{}).newClient)
		require.NoError(t, err)
		require.Equal(t, authnModeEnvironment, provider.mode)

		_, err = provider.GetValue("db/password")

		require.NoError(t, err)
	})
}
