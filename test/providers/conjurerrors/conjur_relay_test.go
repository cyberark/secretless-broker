//go:build integration

// IT-12 and IT-13: against a live Conjur server, no credential value reaches
// the logs at any level, and a Conjur that becomes unreachable after the broker
// started is relayed to the HTTP client as a structured error, not a TCP reset.
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cyberark/conjur-api-go/conjurapi"
	"github.com/cyberark/conjur-api-go/conjurapi/authn"

	internallog "github.com/cyberark/secretless-broker/internal/log"
	"github.com/cyberark/secretless-broker/internal/plugin/v1/eventnotifier"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
	"github.com/cyberark/secretless-broker/internal/proxyservice"
	v2 "github.com/cyberark/secretless-broker/pkg/secretless/config/v2"
	logapi "github.com/cyberark/secretless-broker/pkg/secretless/log"
	"github.com/cyberark/secretless-broker/pkg/secretless/plugin/sharedobj"
)

// logSecret has characters that each encoding the test scans for changes
// differently (space, quote, "&", "<", ">", "/" and "+"), so every form of it
// is distinct. TestIT12_LogScrub checks that they are.
const logSecret = `it12 a/b+c&d<e>"f`

// syncBuffer is a bytes.Buffer that is safe to write from the broker's
// goroutines while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLogs sends the standard logger, which the Conjur provider writes to,
// to the returned buffer, and restores it after the test.
func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()

	buf := &syncBuffer{}
	prevWriter := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() {
		log.SetOutput(prevWriter)
	})
	return buf
}

// setVariable sets the value of variableID in Conjur, as admin.
func setVariable(t *testing.T, applianceURL, variableID, value string) {
	t.Helper()

	adminKey := os.Getenv("ADMIN_API_KEY")
	require.NotEmpty(t, adminKey, "ADMIN_API_KEY must be set; run ./start")
	client, err := conjurapi.NewClientFromKey(
		sdkConfig(applianceURL),
		authn.LoginPair{Login: "admin", APIKey: adminKey},
	)
	require.NoError(t, err)
	require.NoError(t, client.AddSecret(variableID, value))
}

// TestIT12_LogScrub tests that the value of a credential that was fetched
// successfully appears nowhere in the log output: the provider's WARN, a failed
// fetch, and the broker's DEBUG, INFO and ERROR output, the last from a request
// whose upstream is down.
func TestIT12_LogScrub(t *testing.T) {
	applianceURL := conjurApplianceURL(t)
	setVariable(t, applianceURL, grantedVariable, logSecret)
	useHostIdentity(t, applianceURL)
	logs := captureLogs(t)

	provider := newConjurProvider(t)
	values, err := provider.GetValues(grantedVariable, missingVariable)
	require.NoError(t, err)
	require.NoError(t, values[grantedVariable].Error)
	require.Equal(t, logSecret, string(values[grantedVariable].Value), "the value must have been fetched")
	require.Error(t, values[missingVariable].Error)

	// Ambiguous settings: the API key wins and the provider logs a WARN.
	t.Setenv("CONJUR_AUTHN_URL", applianceURL+"/authn-k8s/ambiguous")
	_ = newConjurProvider(t)

	// The broker's own logger, at the most verbose level, with a request
	// served in full.
	brokerLogger := internallog.NewWithOptions(logs, "", true)
	port := startRelayBroker(t, brokerLogger)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	status, body := relayRequest(t, port, upstream.URL)
	require.Equal(t, http.StatusOK, status, "the broker must have served the request: %s", body)

	// An upstream that refuses the connection, so the broker logs its own
	// error for a request that carries the credential.
	closedUpstream := httptest.NewServer(http.NotFoundHandler())
	closedURL := closedUpstream.URL
	closedUpstream.Close()
	status, body = relayRequest(t, port, closedURL)
	require.GreaterOrEqual(t, status, http.StatusInternalServerError, "the upstream is down: %s", body)

	output := logs.String()
	require.Contains(t, output, "WARN: Conjur provider found conflicting authentication settings",
		"the scan is only meaningful if the WARN was logged")
	// Lines only the broker writes, so the test's own logging can't satisfy
	// these.
	for _, line := range []struct{ level, message string }{
		{"[INFO]", "Starting service"},
		{"[DEBUG]", "Got request"},
		{"[ERROR]", "Upstream request failed"},
	} {
		require.Regexp(t, regexp.QuoteMeta(line.level)+`.*`+regexp.QuoteMeta(line.message), output,
			"the broker's %s output %q was not captured", line.level, line.message)
	}

	forms := map[string]string{
		"plain":          logSecret,
		"URL-encoded":    url.QueryEscape(logSecret),
		"path-encoded":   url.PathEscape(logSecret),
		"base64":         base64.StdEncoding.EncodeToString([]byte(logSecret)),
		"base64 (URL)":   base64.URLEncoding.EncodeToString([]byte(logSecret)),
		"JSON-escaped":   jsonEscaped(t, logSecret),
		"%q-quoted":      fmt.Sprintf("%q", logSecret),
		"without padded": strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(logSecret)), "="),
	}
	seen := map[string]string{}
	for name, form := range forms {
		other, dup := seen[form]
		require.False(t, dup, "the %s and %s forms are identical, so one scan is redundant", name, other)
		seen[form] = name
	}
	for name, form := range forms {
		assert.Equal(t, 0, strings.Count(output, form), "the %s form of the credential is in the logs", name)
	}
}

func jsonEscaped(t *testing.T, s string) string {
	t.Helper()

	b, err := json.Marshal(s)
	require.NoError(t, err)
	return strings.Trim(string(b), `"`)
}

// TestIT13_ConjurBlockedAfterStartup tests that when Conjur becomes
// unreachable after the broker started, the HTTP client gets a structured
// error response, not a connection reset.
func TestIT13_ConjurBlockedAfterStartup(t *testing.T) {
	realURL := conjurApplianceURL(t)
	addSecrets(t, realURL)
	useHostIdentity(t, realURL)
	blocker := newBlockableProxy(t, realURL)
	// The proxy is on localhost, which the test certificate names.
	t.Setenv("CONJUR_APPLIANCE_URL", blocker.URL())
	logs := captureLogs(t)

	port := startRelayBroker(t, internallog.NewWithOptions(logs, "", true))
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()

	status, body := relayRequest(t, port, upstream.URL)
	require.Equal(t, http.StatusOK, status, "the broker must work before Conjur is blocked: %s", body)

	blocker.Block()

	// A fresh client, so that no connection is reused. A reset would surface
	// as an error from the client.
	status, body = relayRequest(t, port, upstream.URL)

	assert.Equal(t, http.StatusBadGateway, status, "an unreachable Conjur is a 502: %s", body)
	var fields map[string]interface{}
	require.NoError(t, json.Unmarshal(body, &fields), "expected a JSON error body, got: %s", body)
	assert.Equal(t, "conjur", fields["provider"])
	assert.Equal(t, "conjur-backed", fields["serviceName"])
	assert.Equal(t, string(providererrors.ErrRetrieveFailed), fields["code"])
	message, _ := fields["message"].(string)
	assert.NotEmpty(t, message)
	assert.NotContains(t, message, "dial tcp")
	assert.NotContains(t, message, blocker.URL())
	assert.NotContains(t, string(body), "connection refused")
}

const relayBrokerConfig = `
version: 2
services:
  conjur-backed:
    connector: generic_http
    listenOn: tcp://127.0.0.1:%d
    credentials:
      token:
        from: conjur
        get: granted/db-password
    config:
      headers:
        X-Token: '{{ .token }}'
      authenticateURLsMatching:
        - ^http
      forceSSL: false
`

// startRelayBroker starts the broker in-process, with the real providers and a
// real listener, with one Conjur-backed HTTP service. It returns the port of
// that service.
func startRelayBroker(t *testing.T, logger logapi.Logger) int {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())

	availPlugins, err := sharedobj.AllAvailablePlugins("", "", logger)
	require.NoError(t, err)
	cfg, err := v2.NewConfig([]byte(fmt.Sprintf(relayBrokerConfig, port)))
	require.NoError(t, err)

	broker := proxyservice.NewProxyServices(*cfg, availPlugins, logger, eventnotifier.New(nil))
	require.NoError(t, broker.Start())
	t.Cleanup(func() { _ = broker.Stop() })

	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, 5*time.Second, 25*time.Millisecond, "nothing is listening on port %d", port)
	return port
}

// relayRequest sends a GET for target through the proxy service on port, with
// a new connection each time. The request must get a response.
func relayRequest(t *testing.T, port int, target string) (int, []byte) {
	t.Helper()

	proxyURL, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", port))
	require.NoError(t, err)
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	resp, err := (&http.Client{Timeout: 10 * time.Second, Transport: transport}).Get(target)
	require.NoError(t, err, "the client must get an HTTP response, not a transport error such as a reset")
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, body
}

// blockableProxy forwards TCP connections on localhost to Conjur until it is
// blocked, after which nothing is listening and open connections are closed.
type blockableProxy struct {
	listener net.Listener
	target   string
	mu       sync.Mutex
	blocked  bool
	conns    []net.Conn
}

func newBlockableProxy(t *testing.T, applianceURL string) *blockableProxy {
	t.Helper()

	u, err := url.Parse(applianceURL)
	require.NoError(t, err)
	target := u.Host
	if u.Port() == "" {
		target = net.JoinHostPort(u.Hostname(), "443")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &blockableProxy{listener: listener, target: target}
	go p.serve()
	t.Cleanup(p.Block)
	return p
}

// URL is the https appliance URL that goes through the proxy.
func (p *blockableProxy) URL() string {
	return fmt.Sprintf("https://localhost:%d", p.listener.Addr().(*net.TCPAddr).Port)
}

func (p *blockableProxy) serve() {
	for {
		client, err := p.listener.Accept()
		if err != nil {
			return
		}
		upstream, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		p.mu.Lock()
		if p.blocked {
			// Block() ran after Accept returned: don't let this
			// connection outlive it.
			p.mu.Unlock()
			_ = client.Close()
			_ = upstream.Close()
			return
		}
		p.conns = append(p.conns, client, upstream)
		p.mu.Unlock()
		go func() { _, _ = io.Copy(upstream, client); _ = upstream.Close() }()
		go func() { _, _ = io.Copy(client, upstream); _ = client.Close() }()
	}
}

// Block stops accepting connections and closes the open ones. It can be called
// more than once.
func (p *blockableProxy) Block() {
	_ = p.listener.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocked = true
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}
