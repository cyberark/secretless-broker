//go:build integration

// IT-10, IT-11 and FF-20: a broken Conjur configuration is reported at the
// first request that needs Conjur, as a config_invalid error that names what to
// fix, and does not stop the broker.
//
// The broker runs in-process, with the real providers and a real listener. No
// Conjur server is needed, because every failure here happens before the
// provider makes a network call. One service is backed by Conjur and the other
// by a literal, which stands in for a keychain-backed service on Linux.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cyberark/secretless-broker/internal/log"
	"github.com/cyberark/secretless-broker/internal/plugin/v1/eventnotifier"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
	"github.com/cyberark/secretless-broker/internal/proxyservice"
	v2 "github.com/cyberark/secretless-broker/pkg/secretless/config/v2"
	"github.com/cyberark/secretless-broker/pkg/secretless/plugin/sharedobj"
)

const (
	completeApplianceURL = "https://conjur.example.com"
	insecureApplianceURL = "http://conjur.internal.example"
)

// brokerConfig has a Conjur-backed service and a literal-backed one, each on
// its own listener. The port in each listenOn is replaced before the broker
// starts.
const brokerConfig = `
version: 2
services:
  conjur-backed:
    connector: generic_http
    listenOn: tcp://127.0.0.1:%d
    credentials:
      token:
        from: conjur
        get: some/variable
    config:
      headers:
        X-Token: '{{ .token }}'
      authenticateURLsMatching:
        - ^http
      forceSSL: false
  literal-backed:
    connector: generic_http
    listenOn: tcp://127.0.0.1:%d
    credentials:
      token: still-works
    config:
      headers:
        X-Token: '{{ .token }}'
      authenticateURLsMatching:
        - ^http
      forceSSL: false
`

// conjurConfigEnv isolates the test from the developer's own Conjur setup and
// returns the path the provider looks for the .conjurrc at.
func conjurConfigEnv(t *testing.T, applianceURL, account string) string {
	t.Helper()

	conjurrc := filepath.Join(t.TempDir(), "conjurrc")
	t.Setenv("CONJURRC", conjurrc)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CONJUR_APPLIANCE_URL", applianceURL)
	t.Setenv("CONJUR_ACCOUNT", account)
	for _, name := range []string{
		"CONJUR_AUTHN_LOGIN", "CONJUR_AUTHN_API_KEY", "CONJUR_AUTHN_TOKEN_FILE",
		"CONJUR_AUTHN_TOKEN", "CONJUR_AUTHN_URL", "CONJUR_SSL_CERTIFICATE", "CONJUR_CERT_FILE",
	} {
		t.Setenv(name, "")
	}
	return conjurrc
}

// freePorts returns n distinct ports that were free a moment ago.
func freePorts(t *testing.T, n int) []int {
	t.Helper()

	ports := make([]int, n)
	listeners := make([]net.Listener, n)
	for i := range ports {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		listeners[i], ports[i] = l, l.Addr().(*net.TCPAddr).Port
	}
	for _, l := range listeners {
		require.NoError(t, l.Close())
	}
	return ports
}

// startBroker starts the broker in-process and returns the ports of the
// Conjur-backed and the literal-backed services.
func startBroker(t *testing.T) (conjurPort, literalPort int) {
	t.Helper()

	ports := freePorts(t, 2)
	conjurPort, literalPort = ports[0], ports[1]

	logger := log.New(false)
	availPlugins, err := sharedobj.AllAvailablePlugins("", "", logger)
	require.NoError(t, err)
	cfg, err := v2.NewConfig([]byte(fmt.Sprintf(brokerConfig, conjurPort, literalPort)))
	require.NoError(t, err)

	broker := proxyservice.NewProxyServices(*cfg, availPlugins, logger, eventnotifier.New(nil))
	require.NoError(t, broker.Start(), "the broker must start even though the Conjur configuration is broken")
	t.Cleanup(func() { _ = broker.Stop() })

	for _, port := range ports {
		waitForListener(t, port)
	}
	return conjurPort, literalPort
}

func waitForListener(t *testing.T, port int) {
	t.Helper()

	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, 5*time.Second, 25*time.Millisecond, "nothing is listening on port %d", port)
}

// assertListenerBound is the port check of IT-10: the listener still accepts
// connections after the error.
func assertListenerBound(t *testing.T, port int) {
	t.Helper()

	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	require.NoError(t, err, "the listener must still be bound after the configuration error")
	require.NoError(t, conn.Close())
}

type errorBody struct {
	Provider string                             `json:"provider"`
	Code     providererrors.CredentialFetchCode `json:"code"`
	Message  string                             `json:"message"`
}

// request sends an HTTP request through the service on port, to target. For the
// Conjur-backed service the request is never forwarded, because the credential
// can't be retrieved.
func request(t *testing.T, port int, target string) (status int, body []byte) {
	t.Helper()

	proxyURL, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", port))
	require.NoError(t, err)
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
	}
	resp, err := client.Get(target)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, body
}

func requireConfigInvalid(t *testing.T, port int, wantInMessage ...string) errorBody {
	t.Helper()

	status, body := request(t, port, "http://conjur-backed.invalid/")

	assert.Equal(t, http.StatusServiceUnavailable, status, "config_invalid is a 503: %s", body)
	var got errorBody
	require.NoError(t, json.Unmarshal(body, &got), "expected the structured error body, got: %s", body)
	assert.Equal(t, providererrors.ErrConfigInvalid, got.Code)
	assert.Equal(t, "conjur", got.Provider)
	for _, want := range wantInMessage {
		assert.Contains(t, got.Message, want)
	}
	assert.NotContains(t, got.Message, "yaml:", "SDK and parser text must not reach the client")
	assert.NotContains(t, got.Message, "Must specify", "SDK text must not reach the client")
	return got
}

// assertOtherServiceUnaffected checks that the service that doesn't use Conjur
// is not touched by the Conjur error: it resolves its credential, injects it
// into the request, and gets the upstream's answer.
func assertOtherServiceUnaffected(t *testing.T, port int) {
	t.Helper()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.Header.Get("X-Token")))
	}))
	defer upstream.Close()

	status, body := request(t, port, upstream.URL)

	assert.Equal(t, http.StatusOK, status, "the literal-backed service must still answer: %s", body)
	assert.Equal(t, "still-works", string(body), "the literal-backed service must still inject its credential")
}

func TestIT10_MissingConjurrc_ListenerStaysBound(t *testing.T) {
	conjurrc := conjurConfigEnv(t, "", "")
	_, err := os.Stat(conjurrc)
	require.True(t, os.IsNotExist(err), "the test needs a missing .conjurrc")
	conjurPort, literalPort := startBroker(t)

	got := requireConfigInvalid(t, conjurPort, "no .conjurrc found at "+conjurrc, "CONJUR_APPLIANCE_URL")

	assert.Contains(t, got.Message, "CONJUR_ACCOUNT")
	assertListenerBound(t, conjurPort)
	assertListenerBound(t, literalPort)
	assertOtherServiceUnaffected(t, literalPort)
}

func TestIT11_MissingRequiredField_NamesField(t *testing.T) {
	conjurrc := conjurConfigEnv(t, "", "")
	require.NoError(t, os.WriteFile(conjurrc, []byte("appliance_url: "+completeApplianceURL+"\n"), 0600))
	conjurPort, literalPort := startBroker(t)

	got := requireConfigInvalid(t, conjurPort, "account", "CONJUR_ACCOUNT", conjurrc)

	assert.NotContains(t, got.Message, "no .conjurrc found", "the file exists")
	assert.NotContains(t, got.Message, "CONJUR_APPLIANCE_URL", "only the missing field is named")
	assertListenerBound(t, conjurPort)
	assertOtherServiceUnaffected(t, literalPort)
}

func TestIT11_InvalidYAML_NamesFile(t *testing.T) {
	conjurrc := conjurConfigEnv(t, completeApplianceURL, "dev")
	require.NoError(t, os.WriteFile(conjurrc, []byte("appliance_url: [unclosed"), 0600))
	conjurPort, literalPort := startBroker(t)

	got := requireConfigInvalid(t, conjurPort, conjurrc, "not valid YAML")

	assert.NotContains(t, got.Message, "unclosed")
	assertListenerBound(t, conjurPort)
	assertOtherServiceUnaffected(t, literalPort)
}

func TestFF20_HTTPApplianceURL_MustUseHTTPS(t *testing.T) {
	conjurrc := conjurConfigEnv(t, "", "")
	require.NoError(t, os.WriteFile(conjurrc,
		[]byte("appliance_url: "+insecureApplianceURL+"\naccount: dev\n"), 0600))
	conjurPort, literalPort := startBroker(t)

	got := requireConfigInvalid(t, conjurPort, "must use https://")

	assert.NotContains(t, got.Message, "conjur.internal.example", "the configured URL is not repeated")
	assertListenerBound(t, conjurPort)
	assertOtherServiceUnaffected(t, literalPort)
}

func TestBrokerRecoversOnceTheConfigurationIsFixed(t *testing.T) {
	conjurrc := conjurConfigEnv(t, "", "")
	conjurPort, _ := startBroker(t)
	requireConfigInvalid(t, conjurPort, "no .conjurrc found at "+conjurrc)

	require.NoError(t, os.WriteFile(conjurrc,
		[]byte("appliance_url: "+insecureApplianceURL+"\naccount: dev\n"), 0600))
	time.Sleep(10 * time.Millisecond)

	requireConfigInvalid(t, conjurPort, "must use https://")
	assertListenerBound(t, conjurPort)
}
