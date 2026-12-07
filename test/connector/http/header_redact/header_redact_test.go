package headerredact

import (
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The dummy credential injected by secretless.yml. It is not a real secret.
const dummyToken = "dummy-token-value"

// body is what the echo backend returns. It holds the credential on purpose:
// body reflection is an accepted residual risk and must pass through.
const body = "reflected in body: " + dummyToken

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// echoBackend reflects the injected Authorization credential in response
// headers (raw, base64, percent-encoded, and in a header name) and in the body.
func echoBackend(t *testing.T) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)

	srv := &httptest.Server{
		Listener: listener,
		Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			w.Header().Set("X-Echo-Raw", "v="+token)
			w.Header().Set("X-Echo-B64", base64.StdEncoding.EncodeToString([]byte(token)))
			w.Header().Set("X-Echo-Pct", url.QueryEscape(token))
			w.Header().Set("X-Echo-"+token, "name-carries-credential")
			w.Header().Add("Set-Cookie", "a="+token)
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = io.WriteString(w, body)
		})},
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func get(t *testing.T, proxy string, srv *httptest.Server) (*http.Response, string) {
	t.Helper()
	proxyURL, err := url.Parse(proxy)
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)

	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer transport.CloseIdleConnections()
	resp, err := (&http.Client{Transport: transport}).Get(
		fmt.Sprintf("http://%s:%s/resource", env("HEADER_REDACT_ECHO_HOST", "test"), port))
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, string(b)
}

func TestHeaderRedaction_RedactsHeadersAndLeavesBodyUntouched(t *testing.T) {
	resp, got := get(t, env("HEADER_REDACT_PROXY", "http://secretless:8080"), echoBackend(t))

	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "v=[REDACTED]", resp.Header.Get("X-Echo-Raw"))
	assert.Equal(t, "[REDACTED]", resp.Header.Get("X-Echo-B64"))
	assert.Equal(t, "[REDACTED]", resp.Header.Get("X-Echo-Pct"))
	assert.Equal(t, []string{"a=[REDACTED]"}, resp.Header.Values("Set-Cookie"))
	for name := range resp.Header {
		assert.NotContains(t, strings.ToLower(name), dummyToken, "a header named after the credential must be dropped")
	}

	assert.Equal(t, body, got, "body passes through byte-for-byte")
	assert.Equal(t, int64(len(body)), resp.ContentLength, "Content-Length is untouched")
}

func TestHeaderRedaction_DisabledPassesHeadersThrough(t *testing.T) {
	resp, got := get(t, env("HEADER_REDACT_PROXY_DISABLED", "http://secretless:8081"), echoBackend(t))

	assert.Equal(t, "v="+dummyToken, resp.Header.Get("X-Echo-Raw"))
	assert.Equal(t, body, got)
}
