package proxyservice

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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

// closingResolver is a resolver that records being closed, after the services
// it was given have been stopped, and fails to close with closeErr.
type closingResolver struct {
	mockResolver
	services []*mockService
	closes   int
	// servicesStopped records whether the services were stopped at the first
	// close.
	servicesStopped bool
	closeErr        error
}

func (r *closingResolver) Close() error {
	r.closes++
	if r.closes == 1 {
		r.servicesStopped = true
		for _, svc := range r.services {
			r.servicesStopped = r.servicesStopped && svc.stopped
		}
	}
	return r.closeErr
}

func TestProxyServicesStop_ClosesResolver(t *testing.T) {
	t.Run("closes the resolver after stopping the services", func(t *testing.T) {
		ms := &mockService{}
		resolver := &closingResolver{services: []*mockService{ms}}
		ps := &proxyServices{logger: &testLogger{}, resolver: resolver, runningServices: []internal.Service{ms}}

		require.NoError(t, ps.Stop())
		assert.Equal(t, 1, resolver.closes)
		assert.True(t, resolver.servicesStopped, "services must be stopped before the resolver is closed")
	})

	t.Run("reports a close failure with the stop failures", func(t *testing.T) {
		ms := &mockService{stopErr: errors.New("service did not stop")}
		resolver := &closingResolver{closeErr: errors.New("provider did not stop")}
		ps := &proxyServices{logger: &testLogger{}, resolver: resolver, runningServices: []internal.Service{ms}}

		err := ps.Stop()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "service did not stop")
		assert.Contains(t, err.Error(), "provider did not stop")
		assert.Equal(t, 1, resolver.closes)
	})

	t.Run("closes the resolver built by NewProxyServices", func(t *testing.T) {
		ps := NewProxyServices(v2.Config{}, &fakeAvailablePlugins{}, &testLogger{}, nil).(*proxyServices)
		_, ok := ps.resolver.(io.Closer)
		require.True(t, ok, "the plugin resolver must implement io.Closer")
		assert.NoError(t, ps.Stop())
	})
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

// TestCT17_CredentialFetchErrorThroughListener covers CT-17 end to end: a mock
// provider's CredentialFetchError passes through the real Resolver,
// credsRetriever and HTTP connector, and the client behind the listener gets a
// structured JSON error naming the subservice its request matched.
func TestCT17_CredentialFetchErrorThroughListener(t *testing.T) {
	var upstreamHit atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHit.Store(true)
		w.WriteHeader(200)
	}))
	defer upstream.Close()

	const (
		githubMessage = "Conjur is unreachable — check your VPN and the appliance URL in .conjurrc"
		gitlabMessage = "variable 'gitlab/token' not found — check the variable path in secretless.yml"
	)
	provider := &errProvider{name: "conjur", errs: map[string]error{
		"github/token": &providererrors.CredentialFetchError{
			Code: providererrors.ErrRetrieveFailed, Provider: "conjur", Message: githubMessage,
		},
		"gitlab/token": &providererrors.CredentialFetchError{
			Code: providererrors.ErrCredentialMissing, Provider: "conjur", Message: gitlabMessage,
		},
	}}
	httpPlugin := &recordingHTTPPlugin{}
	ps := &proxyServices{
		logger: &testLogger{},
		resolver: plugin.NewResolver(
			map[string]func(v1.ProviderOptions) (v1.Provider, error){
				"conjur": func(v1.ProviderOptions) (v1.Provider, error) { return provider, nil },
			},
			nil,
			nil,
		),
	}

	subservice := func(name, path string) v2.Service {
		return v2.Service{
			Name:        name,
			Connector:   "recording",
			Credentials: []*v2.Credential{{Name: "token", From: "conjur", Get: path + "/token"}},
			ConnectorConfig: []byte(fmt.Sprintf(
				"authenticateURLsMatching:\n  - '^%s/%s/'\n", regexp.QuoteMeta(upstream.URL), path,
			)),
		}
	}
	addr := freeLocalAddr(t)
	svc, err := ps.createHTTPService(
		v2.HTTPServiceConfig{
			SharedListenOn: v2.NetworkAddress("tcp://" + addr),
			SubserviceConfigs: []v2.Service{
				subservice("github-api", "github"),
				subservice("gitlab-api", "gitlab"),
			},
		},
		map[string]httpplugin.Plugin{"recording": httpPlugin},
	)
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(func() { _ = svc.Stop() })

	proxyURL, err := url.Parse("http://" + addr)
	require.NoError(t, err)
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport}

	cases := []struct {
		path        string
		wantService string
		wantStatus  int
		wantCode    providererrors.CredentialFetchCode
		wantMessage string
	}{
		{"github", "github-api", 502, providererrors.ErrRetrieveFailed, githubMessage},
		{"gitlab", "gitlab-api", 404, providererrors.ErrCredentialMissing, gitlabMessage},
	}
	for _, tc := range cases {
		t.Run(tc.wantService, func(t *testing.T) {
			resp, err := client.Get(upstream.URL + "/" + tc.path + "/resource")
			require.NoError(t, err, "a transport error is the silent TCP reset CT-17 forbids")
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			assert.Equal(t, tc.wantStatus, resp.StatusCode)
			assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
			var got map[string]string
			require.NoError(t, json.Unmarshal(body, &got), "body must be a JSON object: %q", body)
			assert.Equal(t, map[string]string{
				"provider":    "conjur",
				"serviceName": tc.wantService,
				"code":        string(tc.wantCode),
				"message":     tc.wantMessage,
			}, got)
		})
	}

	assert.False(t, httpPlugin.connected.Load(), "connector must not run without credentials")
	assert.False(t, upstreamHit.Load(), "request must not be forwarded upstream")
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

// recordingHTTPPlugin builds a connector that records whether Connect was reached.
type recordingHTTPPlugin struct{ connected atomic.Bool }

func (p *recordingHTTPPlugin) NewConnector(_ connector.Resources) httpplugin.Connector { return p }

func (p *recordingHTTPPlugin) Connect(_ *http.Request, _ connector.CredentialValuesByID) error {
	p.connected.Store(true)
	return nil
}

// freeLocalAddr returns a loopback address for services that open their own listener.
func freeLocalAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

type httpPluginParseFail struct{}

func (h *httpPluginParseFail) NewConnector(_ connector.Resources) httpplugin.Connector {
	return &httpConnectorParseFail{}
}

type httpConnectorParseFail struct{}

func (h *httpConnectorParseFail) Connect(_ *http.Request, _ connector.CredentialValuesByID) error {
	return errors.New("parse fail")
}

// fixedResolver returns one dummy, low-entropy credential value.
type fixedResolver struct{ value string }

func (f *fixedResolver) Resolve(_ []*v2.Credential) (map[string][]byte, error) {
	return map[string][]byte{"token": []byte(f.value)}, nil
}
func (f *fixedResolver) Provider(string) (v1.Provider, error) { return nil, nil }

// TestCreateHTTPService_RedactResponseHeaders drives the redactResponseHeaders
// key from connector YAML to a live response.
func TestCreateHTTPService_RedactResponseHeaders(t *testing.T) {
	const reflected = "dummy-credential-value"

	cases := map[string]struct {
		extraConfig string
		wantHeader  string
	}{
		"omitted redacts":      {"", "[REDACTED]"},
		"true redacts":         {"redactResponseHeaders: true\n", "[REDACTED]"},
		"false passes through": {"redactResponseHeaders: false\n", reflected},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Echo", reflected)
				w.WriteHeader(200)
			}))
			defer upstream.Close()

			ps := &proxyServices{logger: &testLogger{}, resolver: &fixedResolver{value: reflected}}
			addr := freeLocalAddr(t)
			svc, err := ps.createHTTPService(
				v2.HTTPServiceConfig{
					SharedListenOn: v2.NetworkAddress("tcp://" + addr),
					SubserviceConfigs: []v2.Service{{
						Name:        "echo-api",
						Connector:   "recording",
						Credentials: []*v2.Credential{{Name: "token", From: "conjur", Get: "x"}},
						ConnectorConfig: []byte(fmt.Sprintf(
							"authenticateURLsMatching:\n  - '^%s'\n%s",
							regexp.QuoteMeta(upstream.URL), tc.extraConfig,
						)),
					}},
				},
				map[string]httpplugin.Plugin{"recording": &recordingHTTPPlugin{}},
			)
			require.NoError(t, err)
			require.NoError(t, svc.Start())
			t.Cleanup(func() { _ = svc.Stop() })

			proxyURL, err := url.Parse("http://" + addr)
			require.NoError(t, err)
			transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
			t.Cleanup(transport.CloseIdleConnections)

			resp, err := (&http.Client{Transport: transport}).Get(upstream.URL + "/r")
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, tc.wantHeader, resp.Header.Get("X-Echo"))
		})
	}
}

func TestCreateHTTPService_RedactResponseHeadersBadTypeIsConfigError(t *testing.T) {
	ps := &proxyServices{logger: &testLogger{}, resolver: &mockResolver{}}

	_, err := ps.createHTTPService(
		v2.HTTPServiceConfig{
			SharedListenOn: v2.NetworkAddress("tcp://localhost:0"),
			SubserviceConfigs: []v2.Service{{
				Connector:       "recording",
				ConnectorConfig: []byte("authenticateURLsMatching: '.*'\nredactResponseHeaders: \"no\"\n"),
			}},
		},
		map[string]httpplugin.Plugin{"recording": &recordingHTTPPlugin{}},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "redactResponseHeaders")
}
