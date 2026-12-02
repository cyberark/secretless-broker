package http

import (
	"encoding/base64"
	"io"
	"net"
	gohttp "net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cyberark/secretless-broker/internal/log"
	apilog "github.com/cyberark/secretless-broker/pkg/secretless/log"
)

// Dummy, low-entropy credential values. None of these is a real secret.
// The value is chosen so that standard and URL-safe base64 differ ("??>>"
// encodes to "Pz8+Pg==" and "Pz8-Pg==") and so that percent-encoding differs
// from the raw form (space, '@', '/').
const dummyCredential = "??>> p@ss/word"

type reflectingProxyOption func(*[]Subservice)

// withCredentials replaces the credentials the subservice retrieves.
func withCredentials(creds map[string][]byte) reflectingProxyOption {
	return func(subs *[]Subservice) {
		(*subs)[0].RetrieveCredentials = func() (map[string][]byte, error) {
			out := make(map[string][]byte, len(creds))
			for k, v := range creds {
				out[k] = append([]byte(nil), v...)
			}
			return out, nil
		}
	}
}

// startReflectingProxy starts a proxy with redaction on and the default
// credential. See startReflectingProxyLogged.
func startReflectingProxy(
	t *testing.T,
	body string,
	reflect func(h gohttp.Header),
) (*gohttp.Client, string) {
	t.Helper()
	return startReflectingProxyWith(t, body, false, reflect)
}

func startReflectingProxyWith(
	t *testing.T,
	body string,
	disable bool,
	reflect func(h gohttp.Header),
) (*gohttp.Client, string) {
	t.Helper()
	return startReflectingProxyLogged(t, body, disable, log.New(false), reflect)
}

// startReflectingProxyLogged starts a proxy whose upstream sets the headers
// returned by reflect, and whose only credential is dummyCredential under
// "token" unless an option replaces it. It returns an HTTP client that sends
// requests through the proxy, and the upstream URL to request.
func startReflectingProxyLogged(
	t *testing.T,
	body string,
	disable bool,
	logger apilog.Logger,
	reflect func(h gohttp.Header),
	opts ...reflectingProxyOption,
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

	subs := []Subservice{{
		ConnectorID: "fake",
		Connector:   &recordingConnector{},
		RetrieveCredentials: func() (map[string][]byte, error) {
			return map[string][]byte{"token": []byte(dummyCredential)}, nil
		},
		AuthenticateURLsMatching:       []*regexp.Regexp{regexp.MustCompile(".*")},
		DisableResponseHeaderRedaction: disable,
	}}
	for _, opt := range opts {
		opt(&subs)
	}

	svc, err := NewProxyService(subs, listener, logger)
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

func TestHeaderRedaction_BodyAndFramingUnchanged(t *testing.T) {
	body := "reflected " + dummyCredential + " in body"
	client, target := startReflectingProxy(t, body, func(h gohttp.Header) {
		h.Set("X-Echo", dummyCredential)
		h.Set("Content-Type", "text/plain")
	})

	resp, err := client.Get(target)
	require.NoError(t, err)
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equal(t, body, string(got), "body passes through byte-for-byte")
	assert.Equal(t, int64(len(body)), resp.ContentLength)
	assert.Equal(t, "[REDACTED]", resp.Header.Get("X-Echo"))
}

func TestHeaderRedaction_DisabledPassesHeadersThrough(t *testing.T) {
	client, target := startReflectingProxyWith(t, "ok", true, func(h gohttp.Header) {
		h.Set("X-Echo", dummyCredential)
	})

	resp, err := client.Get(target)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, dummyCredential, resp.Header.Get("X-Echo"))
}

func TestHeaderRedaction_LogsServiceAndHeaderNamesButNoValue(t *testing.T) {
	logger, buf := newLogCapture()
	client, target := startReflectingProxyLogged(t, "ok", false, logger, func(h gohttp.Header) {
		h.Set("X-Echo", dummyCredential)
		h.Set("X-"+url.QueryEscape(dummyCredential), "v")
	})

	resp, err := client.Get(target)
	require.NoError(t, err)
	resp.Body.Close()

	out := buf.String()
	assert.Contains(t, out, "fake")
	assert.Contains(t, out, "X-Echo")
	assert.Contains(t, out, "1 header(s) dropped")
	assert.NotContains(t, out, dummyCredential)
	assert.NotContains(t, out, url.QueryEscape(dummyCredential))
	assert.NotContains(t, out, "p@ss")
}

func TestHeaderRedaction_ShortValueWarnsOncePerKeyWithoutValue(t *testing.T) {
	logger, buf := newLogCapture()
	client, target := startReflectingProxyLogged(t, "ok", false, logger, func(gohttp.Header) {},
		withCredentials(map[string][]byte{"username": []byte("adm")}))

	for i := 0; i < 3; i++ {
		resp, err := client.Get(target)
		require.NoError(t, err)
		resp.Body.Close()
	}

	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "username"), "once per connector and key")
	assert.Contains(t, out, "fake")
	assert.NotContains(t, out, "adm\"")
}

func TestHeaderRedaction_DisabledLogsStartupWarning(t *testing.T) {
	logger, buf := newLogCapture()
	_, _ = startReflectingProxyLogged(t, "ok", true, logger, func(gohttp.Header) {})

	assert.Contains(t, buf.String(), "[SECURITY]")
	assert.Contains(t, buf.String(), "fake")
}
