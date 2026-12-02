package http

import (
	"encoding/base64"
	"io"
	"net"
	gohttp "net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cyberark/secretless-broker/internal/log"
)

// Dummy, low-entropy credential values. None of these is a real secret.
// The value is chosen so that standard and URL-safe base64 differ ("??>>"
// encodes to "Pz8+Pg==" and "Pz8-Pg==") and so that percent-encoding differs
// from the raw form (space, '@', '/').
const dummyCredential = "??>> p@ss/word"

// startReflectingProxy starts a proxy whose upstream sets the headers returned
// by reflect, and whose only credential is dummyCredential under "token".
// It returns an HTTP client that sends requests through the proxy, and the
// upstream URL to request.
func startReflectingProxy(
	t *testing.T,
	body string,
	reflect func(h gohttp.Header),
) (*gohttp.Client, string) {
	t.Helper()

	upstream := httptest.NewServer(gohttp.HandlerFunc(
		func(w gohttp.ResponseWriter, _ *gohttp.Request) {
			reflect(w.Header())
			w.WriteHeader(200)
			_, _ = io.WriteString(w, body)
		}))
	t.Cleanup(upstream.Close)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	svc, err := NewProxyService(
		[]Subservice{{
			ConnectorID: "fake",
			Connector:   &recordingConnector{},
			RetrieveCredentials: func() (map[string][]byte, error) {
				return map[string][]byte{"token": []byte(dummyCredential)}, nil
			},
			AuthenticateURLsMatching: []*regexp.Regexp{regexp.MustCompile(".*")},
		}},
		listener,
		log.New(false),
	)
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(func() { _ = svc.Stop() })

	proxyURL, err := url.Parse("http://" + listener.Addr().String())
	require.NoError(t, err)
	transport := &gohttp.Transport{Proxy: gohttp.ProxyURL(proxyURL)}
	t.Cleanup(transport.CloseIdleConnections)

	return &gohttp.Client{Transport: transport}, upstream.URL + "/resource"
}

// TestT4_Headers_ReflectedCredentialIsRedacted proves threat T4 for response
// headers: a backend that reflects the injected credential value, raw or in
// any variant, must not deliver it to the client.
func TestT4_Headers_ReflectedCredentialIsRedacted(t *testing.T) {
	reflections := map[string]string{
		"raw":              dummyCredential,
		"standard base64":  base64.StdEncoding.EncodeToString([]byte(dummyCredential)),
		"url-safe base64":  base64.URLEncoding.EncodeToString([]byte(dummyCredential)),
		"percent-encoding": url.QueryEscape(dummyCredential),
	}

	for name, reflected := range reflections {
		t.Run(name, func(t *testing.T) {
			client, target := startReflectingProxy(t, "ok", func(h gohttp.Header) {
				h.Set("X-Echo", "prefix-"+reflected+"-suffix")
			})

			resp, err := client.Get(target)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, 200, resp.StatusCode)
			assert.Equal(t, "prefix-[REDACTED]-suffix", resp.Header.Get("X-Echo"))
			assert.NotContains(t, resp.Header.Get("X-Echo"), reflected)
		})
	}
}
