package proxyservice

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/cyberark/secretless-broker/internal"
	"github.com/cyberark/secretless-broker/internal/plugin"
	v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	"github.com/cyberark/secretless-broker/internal/providers"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
	v2 "github.com/cyberark/secretless-broker/pkg/secretless/config/v2"
	logapi "github.com/cyberark/secretless-broker/pkg/secretless/log"
	"github.com/cyberark/secretless-broker/pkg/secretless/plugin/connector"
	httpplugin "github.com/cyberark/secretless-broker/pkg/secretless/plugin/connector/http"
	tcpplugin "github.com/cyberark/secretless-broker/pkg/secretless/plugin/connector/tcp"
	"github.com/go-ozzo/ozzo-validation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Unit Tests ---

func TestZeroizeCredentials(t *testing.T) {
	creds := map[string][]byte{
		"foo": []byte("test1"),
		"baz": []byte("test2"),
	}
	internal.ZeroizeCredentials(creds)
	for _, v := range creds {
		for _, b := range v {
			assert.Equal(t, byte(0), b)
		}
	}
}

func TestProxyServicesStart(t *testing.T) {
	ps := &proxyServices{
		availPlugins:  &fakeAvailablePlugins{},
		configsByType: v2.ConfigsByType{TCP: []v2.Service{{Name: "svc", Connector: "mock", ListenOn: v2.NetworkAddress("tcp://localhost:0")}}},
		logger:        &testLogger{},
		resolver:      &mockResolver{},
	}

	err := ps.Start()
	assert.NoError(t, err)
	assert.Len(t, ps.runningServices, 1)
}

func TestProxyServicesStop(t *testing.T) {
	ms1, ms2 := &mockService{}, &mockService{}
	ps := &proxyServices{logger: &testLogger{}, runningServices: []internal.Service{ms1, ms2}}

	assert.NoError(t, ps.Stop())
	assert.True(t, ms1.stopped)
	assert.True(t, ms2.stopped)

	ms1.stopped, ms2.stopped = false, false
	ms2.stopErr = assert.AnError

	ps.runningServices = []internal.Service{ms1, ms2}
	assert.Error(t, ps.Stop())
	assert.Contains(t, ps.Stop().Error(), assert.AnError.Error())
	assert.True(t, ms1.stopped)
	assert.True(t, ms2.stopped)
}

func TestProxyServicesCredsRetriever(t *testing.T) {
	mock := &mockResolver{}
	ps := &proxyServices{resolver: mock}
	svcCreds := []*v2.Credential{{Name: "foo", From: "literal", Get: "bar"}}
	retriever := ps.credsRetriever(v2.Service{Name: "svc", Credentials: svcCreds})
	creds, err := retriever()
	assert.NoError(t, err)
	assert.Equal(t, []byte("bar"), creds["foo"])
	assert.True(t, mock.called, "resolver should have been called")
	assert.Equal(t, svcCreds, mock.creds)
}

func TestCredsRetriever_ServiceName(t *testing.T) {
	t.Run("injects service name into *CredentialFetchError", func(t *testing.T) {
		cfe := &providererrors.CredentialFetchError{
			Code:     providererrors.ErrRetrieveFailed,
			Provider: "conjur",
			Message:  "variable could not be retrieved",
		}
		// Use the real Resolver so the assertion on err.Error() covers the
		// message as it is actually surfaced, not just the struct field.
		resolver := plugin.NewResolver(
			map[string]func(v1.ProviderOptions) (v1.Provider, error){
				"conjur": func(v1.ProviderOptions) (v1.Provider, error) {
					return &errProvider{name: "conjur", errs: map[string]error{"github/token": cfe}}, nil
				},
			},
			nil,
			nil,
		)
		ps := &proxyServices{resolver: resolver}
		svc := v2.Service{
			Name:        "github-api",
			Credentials: []*v2.Credential{{Name: "token", From: "conjur", Get: "github/token"}},
		}

		_, err := ps.credsRetriever(svc)()

		var got *providererrors.CredentialFetchError
		require.True(t, errors.As(err, &got))
		assert.Equal(t, "github-api", got.ServiceName)
		assert.Contains(t, err.Error(), "[conjur/github-api]")
	})

	t.Run("names every failed credential from a single provider", func(t *testing.T) {
		// A service whose username and password both come from Conjur, which
		// rejects the host's credentials: one provider, two failures.
		usernameErr := &providererrors.CredentialFetchError{
			Code:     providererrors.ErrAuthFailed,
			Provider: "conjur",
			Message:  "cannot authenticate to Conjur for 'prod/orders-db/username'",
		}
		passwordErr := &providererrors.CredentialFetchError{
			Code:     providererrors.ErrAuthFailed,
			Provider: "conjur",
			Message:  "cannot authenticate to Conjur for 'prod/orders-db/password'",
		}
		resolver := plugin.NewResolver(
			map[string]func(v1.ProviderOptions) (v1.Provider, error){
				"literal": providers.ProviderFactories["literal"],
				"conjur": func(v1.ProviderOptions) (v1.Provider, error) {
					return &errProvider{name: "conjur", errs: map[string]error{
						"prod/orders-db/username": usernameErr,
						"prod/orders-db/password": passwordErr,
					}}, nil
				},
			},
			nil,
			nil,
		)
		ps := &proxyServices{resolver: resolver}
		svc := v2.Service{
			Name: "orders-db",
			Credentials: []*v2.Credential{
				{Name: "host", From: "literal", Get: "prod-orders.db.internal"},
				{Name: "username", From: "conjur", Get: "prod/orders-db/username"},
				{Name: "password", From: "conjur", Get: "prod/orders-db/password"},
			},
		}

		_, err := ps.credsRetriever(svc)()

		// The Resolver copies provider errors, so the originals stay untouched.
		assert.Empty(t, usernameErr.ServiceName)
		assert.Empty(t, passwordErr.ServiceName)
		assert.EqualError(t, err, "ERROR: Resolving credentials from provider 'conjur' failed: "+
			"[conjur/orders-db] auth_failed: cannot authenticate to Conjur for 'prod/orders-db/password', "+
			"[conjur/orders-db] auth_failed: cannot authenticate to Conjur for 'prod/orders-db/username'")
	})

	t.Run("names the right service when a provider shares one error instance", func(t *testing.T) {
		// One cached provider serves both services and returns the same
		// instance every time (e.g. a stored init error). Run with -race.
		shared := &providererrors.CredentialFetchError{
			Code: providererrors.ErrAuthFailed, Provider: "conjur", Message: "auth failed",
		}
		resolver := plugin.NewResolver(
			map[string]func(v1.ProviderOptions) (v1.Provider, error){
				"conjur": func(v1.ProviderOptions) (v1.Provider, error) {
					return &errProvider{name: "conjur", errs: map[string]error{"token": shared}}, nil
				},
			},
			nil,
			nil,
		)
		ps := &proxyServices{resolver: resolver}
		creds := []*v2.Credential{{Name: "token", From: "conjur", Get: "token"}}
		serviceNames := []string{"service-a", "service-b"}

		errs := make([]error, 2*len(serviceNames))
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				svc := v2.Service{Name: serviceNames[i%len(serviceNames)], Credentials: creds}
				_, errs[i] = ps.credsRetriever(svc)()
			}(i)
		}
		wg.Wait()

		for i, err := range errs {
			assert.Contains(t, err.Error(), "[conjur/"+serviceNames[i%len(serviceNames)]+"]")
		}
		assert.Empty(t, shared.ServiceName)
	})

	t.Run("injects into every *CredentialFetchError in the tree", func(t *testing.T) {
		first := &providererrors.CredentialFetchError{Provider: "conjur"}
		second := &providererrors.CredentialFetchError{Provider: "keychain"}
		ps := &proxyServices{resolver: &mockResolver{
			err: errors.Join(first, errors.New("plain"), fmt.Errorf("wrapped: %w", second)),
		}}

		_, err := ps.credsRetriever(v2.Service{Name: "github-api"})()

		require.Error(t, err)
		assert.Equal(t, "github-api", first.ServiceName)
		assert.Equal(t, "github-api", second.ServiceName)
	})

	t.Run("does not overwrite an existing service name", func(t *testing.T) {
		cfe := &providererrors.CredentialFetchError{ServiceName: "already-set"}
		ps := &proxyServices{resolver: &mockResolver{err: cfe}}

		_, err := ps.credsRetriever(v2.Service{Name: "github-api"})()

		require.Error(t, err)
		assert.Equal(t, "already-set", cfe.ServiceName)
	})

	t.Run("skips a typed-nil *CredentialFetchError", func(t *testing.T) {
		var typedNil *providererrors.CredentialFetchError
		named := &providererrors.CredentialFetchError{Provider: "conjur"}
		ps := &proxyServices{resolver: &mockResolver{
			err: errors.Join(typedNil, named),
		}}

		require.NotPanics(t, func() {
			_, _ = ps.credsRetriever(v2.Service{Name: "github-api"})()
		})
		assert.Equal(t, "github-api", named.ServiceName)
	})

	t.Run("passes through errors without *CredentialFetchError unchanged", func(t *testing.T) {
		plainErr := errors.New("env cannot find environment variable 'X'")
		ps := &proxyServices{resolver: &mockResolver{err: plainErr}}

		_, err := ps.credsRetriever(v2.Service{Name: "github-api"})()

		assert.Same(t, plainErr, err)
	})
}

func TestHandleErrors_ExitsOnError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Exit test not supported on Windows")
	}
	if os.Getenv("TEST_HANDLE_ERRORS_EXIT") == "1" {
		handleErrors(validation.Errors{"svc": errors.New("fail")}, &testLogger{})
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestHandleErrors_ExitsOnError")
	cmd.Env = append(os.Environ(), "TEST_HANDLE_ERRORS_EXIT=1")
	err := cmd.Run()
	if e, ok := err.(*exec.ExitError); ok && !e.Success() {
		return
	}
	t.Fatalf("process did not exit as expected, err=%v", err)
}

func TestCreateServiceFailures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Exit test not supported on Windows")
	}
	if os.Getenv("TEST_FAIL_SERVICE_EXIT") != "" {
		failType := os.Getenv("TEST_FAIL_SERVICE_EXIT")
		ps := &proxyServices{
			logger:   &testLogger{},
			resolver: &mockResolver{},
		}
		switch failType {
		case "tcp":
			ps.configsByType = v2.ConfigsByType{TCP: []v2.Service{{Name: "svc", Connector: "mock", ListenOn: v2.NetworkAddress("tcp://bad:0")}}}
			ps.availPlugins = &fakeAvailablePlugins{}
		case "http":
			ps.configsByType = v2.ConfigsByType{HTTP: []v2.HTTPServiceConfig{{
				SharedListenOn:    v2.NetworkAddress("tcp://bad:0"),
				SubserviceConfigs: []v2.Service{{Name: "svc", Connector: "mock", ConnectorConfig: []byte("{}")}},
			}}}
			ps.availPlugins = &fakeAvailablePlugins{}
		case "ssh":
			ps.configsByType = v2.ConfigsByType{SSH: []v2.Service{{Name: "svc", Connector: "mock", ListenOn: v2.NetworkAddress("tcp://bad:0")}}}
			ps.availPlugins = &fakeAvailablePlugins{}
		case "sshagent":
			ps.configsByType = v2.ConfigsByType{SSHAgent: []v2.Service{{Name: "svc", Connector: "mock", ListenOn: v2.NetworkAddress("tcp://bad:0")}}}
			ps.availPlugins = &fakeAvailablePlugins{}
		}
		ps.Start()
		return
	}
	types := []struct {
		name string
		env  string
	}{
		{"TCP listener fail", "tcp"},
		{"HTTP listener fail", "http"},
		{"SSH listener fail", "ssh"},
		{"SSHAgent listener fail", "sshagent"},
	}
	for _, tt := range types {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=TestCreateServiceFailures")
			cmd.Env = append(os.Environ(), "TEST_FAIL_SERVICE_EXIT="+tt.env)
			err := cmd.Run()
			if e, ok := err.(*exec.ExitError); ok && !e.Success() {
				return
			}
			t.Fatalf("process did not exit as expected for %s, err=%v", tt.name, err)
		})
	}
}

func TestCreateHTTPService_ConfigParseFail(t *testing.T) {
	ps := &proxyServices{
		logger:   &testLogger{},
		resolver: &mockResolver{},
	}
	badCfg := v2.HTTPServiceConfig{
		SharedListenOn:    v2.NetworkAddress("tcp://localhost:0"),
		SubserviceConfigs: []v2.Service{{Connector: "mock", ConnectorConfig: []byte("bad: [!!!]")}},
	}
	ps.availPlugins = &fakeAvailablePluginsWithHTTPMock{}
	_, err := ps.createHTTPService(badCfg, ps.availPlugins.HTTPPlugins())
	assert.Error(t, err)
}

func TestCreateSSHAndSSHAgentService_SuccessAndListenerFail(t *testing.T) {
	ps := &proxyServices{logger: &testLogger{}, resolver: &mockResolver{}}
	types := []struct {
		name     string
		createFn func(cfg v2.Service) (internal.Service, error)
	}{
		{"SSHService", ps.createSSHService},
		{"SSHAgentService", ps.createSSHAgentService},
	}
	for _, tt := range types {
		t.Run(tt.name, func(t *testing.T) {
			for _, tc := range []struct {
				listen  string
				wantErr bool
			}{
				{"tcp://localhost:0", false},
				{"tcp://bad:0", true},
			} {
				cfg := v2.Service{
					Name:      tt.name,
					Connector: "mock",
					ListenOn:  v2.NetworkAddress(tc.listen),
				}
				ps.availPlugins = &fakeAvailablePlugins{}
				svc, err := tt.createFn(cfg)
				if tc.wantErr {
					assert.Error(t, err)
					assert.Nil(t, svc)
				} else {
					assert.NoError(t, err)
					assert.NotNil(t, svc)
				}
			}
		})
	}
}

func TestCreateTCPService_NonLoopbackWarning(t *testing.T) {
	cases := []struct {
		name        string
		listenOn    string
		wantWarning bool
	}{
		{"loopback IPv4", "tcp://127.0.0.1:0", false},
		{"localhost name", "tcp://localhost:0", false},
		{"all interfaces", "tcp://0.0.0.0:0", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger := &capturingLogger{}
			ps := &proxyServices{
				logger:   logger,
				resolver: &mockResolver{},
			}
			cfg := v2.Service{
				Name:      "test-svc",
				Connector: "mock",
				ListenOn:  v2.NetworkAddress(tc.listenOn),
			}
			svc, err := ps.createTCPService(cfg, &fakeTCPPlugin{})
			require.NoError(t, err)
			defer svc.Stop()

			hasWarning := false
			for _, msg := range logger.warnings {
				if strings.Contains(msg, "[SECURITY]") {
					hasWarning = true
					break
				}
			}
			assert.Equal(t, tc.wantWarning, hasWarning)
		})
	}
}

// --- Helpers & Mocks ---

type mockService struct {
	stopped bool
	stopErr error
}

func (m *mockService) Start() error { return nil }
func (m *mockService) Stop() error  { m.stopped = true; return m.stopErr }

type mockResolver struct {
	called bool
	creds  []*v2.Credential
	err    error
}

func (m *mockResolver) Resolve(creds []*v2.Credential) (map[string][]byte, error) {
	m.called = true
	m.creds = creds
	if m.err != nil {
		return map[string][]byte{}, m.err
	}
	return map[string][]byte{"foo": []byte("bar")}, nil
}
func (m *mockResolver) Provider(string) (v1.Provider, error) { return nil, nil }

// errProvider fails each requested id with the error mapped to it in errs.
type errProvider struct {
	name string
	errs map[string]error
}

func (p *errProvider) GetName() string { return p.name }

func (p *errProvider) GetValues(ids ...string) (map[string]v1.ProviderResponse, error) {
	responses := make(map[string]v1.ProviderResponse, len(ids))
	for _, id := range ids {
		responses[id] = v1.ProviderResponse{Error: p.errs[id]}
	}
	return responses, nil
}

type testLogger struct{}

func (l *testLogger) CopyWith(name string, debug bool) logapi.Logger { return l }
func (l *testLogger) DebugEnabled() bool                             { return false }
func (l *testLogger) Prefix() string                                 { return "" }
func (l *testLogger) Debug(args ...interface{})                      {}
func (l *testLogger) Debugf(format string, args ...interface{})      {}
func (l *testLogger) Debugln(args ...interface{})                    {}
func (l *testLogger) Info(args ...interface{})                       {}
func (l *testLogger) Infof(format string, args ...interface{})       {}
func (l *testLogger) Infoln(args ...interface{})                     {}
func (l *testLogger) Warn(args ...interface{})                       {}
func (l *testLogger) Warnf(format string, args ...interface{})       {}
func (l *testLogger) Warnln(args ...interface{})                     {}
func (l *testLogger) Error(args ...interface{})                      {}
func (l *testLogger) Errorf(format string, args ...interface{})      {}
func (l *testLogger) Errorln(args ...interface{})                    {}
func (l *testLogger) Panic(args ...interface{})                      {}
func (l *testLogger) Panicf(format string, args ...interface{})      {}
func (l *testLogger) Panicln(args ...interface{})                    {}

type fakeTCPPlugin struct{}

func (f *fakeTCPPlugin) NewConnector(_ connector.Resources) tcpplugin.Connector {
	return &fakeTCPConnector{}
}

type fakeTCPConnector struct{}

func (f *fakeTCPConnector) Connect(_ net.Conn, _ connector.CredentialValuesByID) (net.Conn, error) {
	return nil, nil
}

type fakeAvailablePlugins struct{}

func (f *fakeAvailablePlugins) HTTPPlugins() map[string]httpplugin.Plugin { return nil }
func (f *fakeAvailablePlugins) TCPPlugins() map[string]tcpplugin.Plugin {
	return map[string]tcpplugin.Plugin{"mock": &fakeTCPPlugin{}}
}

type fakeAvailablePluginsWithHTTPMock struct{}

func (f *fakeAvailablePluginsWithHTTPMock) HTTPPlugins() map[string]httpplugin.Plugin {
	return map[string]httpplugin.Plugin{"mock": &httpPluginParseFail{}}
}
func (f *fakeAvailablePluginsWithHTTPMock) TCPPlugins() map[string]tcpplugin.Plugin { return nil }

type capturingLogger struct {
	testLogger
	warnings []string
}

func (l *capturingLogger) CopyWith(name string, debug bool) logapi.Logger { return l }
func (l *capturingLogger) Warnf(format string, args ...interface{}) {
	l.warnings = append(l.warnings, fmt.Sprintf(format, args...))
}

type httpPluginParseFail struct{}

func (h *httpPluginParseFail) NewConnector(_ connector.Resources) httpplugin.Connector {
	return &httpConnectorParseFail{}
}

type httpConnectorParseFail struct{}

func (h *httpConnectorParseFail) Connect(_ *http.Request, _ connector.CredentialValuesByID) error {
	return errors.New("parse fail")
}
