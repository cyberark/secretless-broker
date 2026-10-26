package conjur

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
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
	// variableIDs and loginPairs record the arguments of each call.
	variableIDs []string
	loginPairs  []authn.LoginPair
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

// callOrder records the order in which the provider calls its injected
// dependencies.
type callOrder struct {
	mu    sync.Mutex
	calls []string
}

func (o *callOrder) add(call string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, call)
}

func (o *callOrder) get() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.calls...)
}

type mockClientFactory struct {
	calls         atomic.Int32
	failFirstCall bool
	// client is returned instead of a new mockConjurClient when set.
	client       ConjurClient
	order        *callOrder
	gotConfig    conjurapi.Config
	gotTelemetry []conjurapi.Telemetry
}

func (f *mockClientFactory) newClient(config conjurapi.Config, telemetry ...conjurapi.Telemetry) (ConjurClient, error) {
	f.order.add("ClientFactory")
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

type mockStorageModeSetter struct {
	calls atomic.Int32
	order *callOrder
	// onSet, when set, runs after each call.
	onSet func()
}

func (s *mockStorageModeSetter) set(mode conjurapi.CredentialStorageMode) {
	s.order.add(fmt.Sprintf("StorageModeSetter(%s)", mode))
	s.calls.Add(1)
	if s.onSet != nil {
		s.onSet()
	}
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
			assert.Empty(t, provider.Config.ApplianceURL, "the configuration must not be loaded at factory time")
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

func TestGetValues_LazyClientInit(t *testing.T) {
	const urlAfterSetter = "https://after-setter.example.com"
	setTestEnv(t, testApplianceURL, map[string]string{
		"CONJUR_AUTHN_LOGIN":   "admin",
		"CONJUR_AUTHN_API_KEY": "api-key",
	})
	order := &callOrder{}
	factory := &mockClientFactory{order: order}
	// LoadConfig reads CONJUR_APPLIANCE_URL, so it ran after the setter if the
	// client gets the value the setter changed it to.
	setter := &mockStorageModeSetter{order: order, onSet: func() {
		t.Setenv("CONJUR_APPLIANCE_URL", urlAfterSetter)
	}}
	provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, factory.newClient, setter.set)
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

	assert.Equal(t, []string{
		"StorageModeSetter(readonly)",
		"ClientFactory",
	}, order.get(), "the storage mode must be set only on first use")
	assert.Equal(t, urlAfterSetter, factory.gotConfig.ApplianceURL,
		"the storage mode must be set before LoadConfig")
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
			messageSubstring: "could not connect to Conjur at '" + testApplianceURL + "'",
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
			messageSubstring: "execute privilege on it in Conjur policy",
		},
		{
			description:      "404 not found",
			err:              conjurNotFoundError(),
			expectedCode:     providererrors.ErrCredentialMissing,
			messageSubstring: "secretless.yml",
		},
		{
			description:      "404 without a Conjur error body",
			err:              &response.ConjurError{Code: http.StatusNotFound, Message: "404 Not Found"},
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "unexpected response while retrieving variable",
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
			assert.Contains(t, fetchErr.Error(), "dev:variable:db/password")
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
		{mode: authnModeTokenFile, unauthorizedHint: "CONJUR_AUTHN_TOKEN_FILE", unclassifiedHint: "CONJUR_AUTHN_TOKEN_FILE"},
		{mode: authnModeK8s, unauthorizedHint: "CONJUR_AUTHN_URL", unclassifiedHint: "CONJUR_APPLIANCE_URL"},
		{mode: authnModeEnvironment, unauthorizedHint: "conjur login", unclassifiedHint: "CONJUR_APPLIANCE_URL"},
	}

	for _, tc := range testCases {
		t.Run(string(tc.mode), func(t *testing.T) {
			unauthorized := newRetrieveError("dev:variable:db/password", testApplianceURL, tc.mode,
				&response.ConjurError{Code: http.StatusUnauthorized})
			assertCredentialFetchError(t, unauthorized, providererrors.ErrAuthFailed, tc.unauthorizedHint)
			if tc.mode != authnModeAPIKey {
				assert.NotContains(t, unauthorized.Error(), "CONJUR_AUTHN_API_KEY")
			}

			unclassified := newRetrieveError("dev:variable:db/password", testApplianceURL, tc.mode,
				errors.New("token parse failure"))
			assertCredentialFetchError(t, unclassified, providererrors.ErrRetrieveFailed, tc.unclassifiedHint)
			assert.Contains(t, unclassified.Error(), "'dev:variable:db/password'")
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
	assertCredentialFetchError(t, fetchErr, providererrors.ErrCredentialMissing, "'myaccount:variable:db-password'")
	assertOpaque(t, fetchErr)
	message := fetchErr.(*providererrors.CredentialFetchError).Message
	assert.Contains(t, message, "secretless.yml")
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
				(&mockStorageModeSetter{}).set,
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
			messageSubstring: "Conjur rejected the API key for login 'admin'",
		},
		{
			description:      "404 from Conjur",
			err:              &response.ConjurError{Code: http.StatusNotFound, Message: "404 Not Found"},
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "unexpected response while requesting an access token for login 'admin'",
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
			messageSubstring: "could not connect to Conjur at '" + testApplianceURL + "'",
		},
		{
			description:      "TLS certificate verification error",
			err:              certificateVerificationError(testApplianceURL + "/authn/dev/admin/authenticate"),
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "could not verify the TLS certificate of Conjur at '" + testApplianceURL + "'",
		},
		{
			description:      "non-HTTP error",
			err:              errors.New("token parse failure"),
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "unexpected response while requesting an access token for login 'admin'",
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	closedServer := httptest.NewServer(http.NotFoundHandler())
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
			messageSubstring: "'dev:variable:missing' was not found",
		},
		{
			description:      "404 without a Conjur error body",
			applianceURL:     server.URL,
			apiKey:           "api-key",
			id:               "unrouted",
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "unexpected response while retrieving variable 'dev:variable:unrouted'",
		},
		{
			description:      "403 for a variable",
			applianceURL:     server.URL,
			apiKey:           "api-key",
			id:               "denied",
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "denied access to variable 'dev:variable:denied'",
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
			messageSubstring: "Conjur rejected the API key for login 'admin'",
		},
		{
			description:      "unreachable Conjur",
			applianceURL:     closedServer.URL,
			apiKey:           "api-key",
			id:               "db-password",
			expectedCode:     providererrors.ErrRetrieveFailed,
			messageSubstring: "could not connect to Conjur at '" + closedServer.URL + "'",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			setTestEnv(t, tc.applianceURL, map[string]string{
				"CONJUR_AUTHN_LOGIN":   "admin",
				"CONJUR_AUTHN_API_KEY": tc.apiKey,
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
		setTestEnv(t, server.URL, map[string]string{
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
			"could not verify the TLS certificate of Conjur at '"+tlsServer.URL+"'")
		assertOpaque(t, values["db-password"].Error)
	})

	t.Run("first-use timeout", func(t *testing.T) {
		release := make(chan struct{})
		slowServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			<-release
		}))
		defer slowServer.Close()
		defer close(release)
		setTestEnv(t, slowServer.URL, map[string]string{
			"CONJUR_AUTHN_LOGIN":   "admin",
			"CONJUR_AUTHN_API_KEY": "api-key",
			"CONJUR_HTTP_TIMEOUT":  "1",
		})
		provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "conjur"})
		require.NoError(t, err)

		values, err := provider.GetValues("db-password")

		require.NoError(t, err)
		assertCredentialFetchError(t, values["db-password"].Error, providererrors.ErrRetrieveFailed,
			"could not connect to Conjur at '"+slowServer.URL+"'")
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

func TestProvider_LazyClientInit_ConfigInvalid(t *testing.T) {
	t.Run("configuration cannot be loaded", func(t *testing.T) {
		setTestEnv(t, testApplianceURL, nil)
		require.NoError(t, os.WriteFile(os.Getenv("CONJURRC"), []byte("appliance_url: [unclosed"), 0600))
		factory := &mockClientFactory{}
		provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, factory.newClient, (&mockStorageModeSetter{}).set)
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
