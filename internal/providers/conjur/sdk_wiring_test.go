package conjur

// These tests run the Provider in the K8s in-process mode against the REAL
// conjur-authn-k8s-client authenticator and the REAL conjur-api-go token-file
// client, with no authenticator or client fakes. Only Conjur itself is
// stubbed, by an httptest TLS server (the SDK requires an SSL certificate, so
// plain http is not an option).
//
// They use the authn-jwt authenticator: a single POST to
// /authn-jwt/<service>/<account>/authenticate with the form body jwt=<jwt>,
// answered with an access token. The authn-k8s authenticator needs a client
// certificate to be injected by the (stubbed) sidecar-style login flow, which
// is out of scope here; both authenticators write the token through the same
// AccessToken.Write call, which is what these tests pin.

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cyberark/conjur-authn-k8s-client/pkg/access_token"
	"github.com/cyberark/conjur-authn-k8s-client/pkg/access_token/file"
	"github.com/cyberark/conjur-authn-k8s-client/pkg/authenticator"
	authnConfig "github.com/cyberark/conjur-authn-k8s-client/pkg/authenticator/config"
	authnjwt "github.com/cyberark/conjur-authn-k8s-client/pkg/authenticator/jwt"
	authnk8s "github.com/cyberark/conjur-authn-k8s-client/pkg/authenticator/k8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
)

const (
	sdkSecretValue = "s3cr3t"
	sdkJWT         = "header.payload.signature"
)

// conjurStub is a stub of the parts of Conjur used by the provider: the
// authn-jwt authenticate endpoint and the secrets endpoint.
type conjurStub struct {
	srv *httptest.Server

	mu sync.Mutex
	// issued holds every access token handed out, by raw content.
	issued map[string]bool
	// jwts are the jwt form values received, in order.
	jwts []string
	// secretTokens are the access tokens received on secret requests, in order.
	secretTokens []string
	// violations describes secret requests whose token was not one issued.
	violations []string

	authnCalls  atomic.Int32
	secretCalls atomic.Int32

	// hang makes the authenticate endpoint block until unblock is called.
	hang    atomic.Bool
	reached chan struct{}
	release chan struct{}
	once    sync.Once

	// padding makes the issued tokens large, which widens the window of a
	// non-atomic write of the token file.
	padding string
}

func newConjurStub(t *testing.T) *conjurStub {
	t.Helper()
	s := &conjurStub{
		issued:  map[string]bool{},
		reached: make(chan struct{}, 1024),
		release: make(chan struct{}),
		padding: strings.Repeat("x", 32*1024),
	}
	s.srv = httptest.NewTLSServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.srv.Close)
	return s
}

// unblock releases the requests hanging in the authenticate endpoint, and stops
// further requests from hanging. It is idempotent.
func (s *conjurStub) unblock() {
	s.hang.Store(false)
	s.once.Do(func() { close(s.release) })
}

func (s *conjurStub) certPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.srv.Certificate().Raw}))
}

func (s *conjurStub) handle(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/authn-jwt/svc/dev/authenticate":
		s.handleAuthenticate(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/secrets/dev/variable/db/password":
		s.handleSecret(w, r)
	default:
		http.Error(w, "unexpected request "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

func (s *conjurStub) handleAuthenticate(w http.ResponseWriter, r *http.Request) {
	n := s.authnCalls.Add(1)
	if s.hang.Load() {
		select {
		case s.reached <- struct{}{}:
		default:
		}
		select {
		case <-s.release:
		case <-r.Context().Done():
			return
		}
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
		http.Error(w, "bad content type "+ct, http.StatusBadRequest)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	token := s.newToken(n)
	s.mu.Lock()
	s.jwts = append(s.jwts, r.PostForm.Get("jwt"))
	s.issued[token] = true
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(token))
}

// newToken returns a Conjur access token, unique for n, that the conjur-api-go
// client accepts: a JSON object of protected, payload and signature, where the
// payload is the base64 of a JSON object with iat and exp.
func (s *conjurStub) newToken(n int32) string {
	now := time.Now().Unix()
	payload := fmt.Sprintf(`{"sub":"host/test","iat":%d,"exp":%d,"n":%d}`, now-1, now+480, n)
	token, err := json.Marshal(map[string]string{
		"protected": "e30=",
		"payload":   base64.StdEncoding.EncodeToString([]byte(payload)),
		"signature": fmt.Sprintf("sig-%d-%s", n, s.padding),
	})
	if err != nil {
		panic(err)
	}
	return string(token)
}

func (s *conjurStub) handleSecret(w http.ResponseWriter, r *http.Request) {
	s.secretCalls.Add(1)
	token, ok := accessTokenFromHeader(r.Header.Get("Authorization"))
	s.mu.Lock()
	issued := ok && s.issued[token]
	if issued {
		s.secretTokens = append(s.secretTokens, token)
	} else {
		s.violations = append(s.violations, fmt.Sprintf("ok=%v len=%d header=%.80q", ok, len(token), r.Header.Get("Authorization")))
	}
	s.mu.Unlock()
	if !issued {
		http.Error(w, "unknown access token", http.StatusUnauthorized)
		return
	}
	_, _ = w.Write([]byte(sdkSecretValue))
}

// accessTokenFromHeader decodes the `Token token="<base64>"` Authorization
// header into the raw access token.
func accessTokenFromHeader(header string) (string, bool) {
	const prefix = `Token token="`
	if !strings.HasPrefix(header, prefix) || !strings.HasSuffix(header, `"`) {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(strings.TrimPrefix(header, prefix), `"`))
	if err != nil {
		return "", false
	}
	return string(raw), true
}

func (s *conjurStub) issuedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.issued)
}

// recordingToken decorates the AccessToken the test injects into the SDK authenticator, and records
// every call the SDK authenticator makes on it.
type recordingToken struct {
	inner access_token.AccessToken

	mu    sync.Mutex
	calls []string
	// writeEntered and writeDone receive a value when a Write starts, before
	// it reaches inner, and when it returns.
	writeEntered chan struct{}
	writeDone    chan struct{}
}

func newRecordingToken(inner access_token.AccessToken) *recordingToken {
	return &recordingToken{
		inner:        inner,
		writeEntered: make(chan struct{}, 1024),
		writeDone:    make(chan struct{}, 1024),
	}
}

func (r *recordingToken) record(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
}

func (r *recordingToken) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func (r *recordingToken) Read() ([]byte, error) {
	r.record("Read")
	return r.inner.Read()
}

func (r *recordingToken) Write(data []byte) error {
	r.record("Write")
	r.writeEntered <- struct{}{}
	err := r.inner.Write(data)
	r.writeDone <- struct{}{}
	return err
}

func (r *recordingToken) Delete() error {
	r.record("Delete")
	return r.inner.Delete()
}

// newSDKProvider returns a K8s in-process provider built by ProviderFactory,
// which uses the real authenticator and client constructors, against stub. Only
// the token file location and the refresh timing, which are not configurable
// from the environment, are set. wrap, if not nil, decorates the AccessToken
// the real authenticator writes the token file through (the file AccessToken of
// the SDK, which writes atomically). The provider is closed when the test ends.
func newSDKProvider(
	t *testing.T,
	stub *conjurStub,
	interval time.Duration,
	wrap func(access_token.AccessToken) access_token.AccessToken,
) *Provider {
	t.Helper()

	jwtPath := filepath.Join(t.TempDir(), "jwt")
	require.NoError(t, os.WriteFile(jwtPath, []byte(sdkJWT), 0600))
	setTestEnv(t, stub.srv.URL, map[string]string{
		"CONJUR_AUTHN_URL":       stub.srv.URL + "/authn-jwt/svc",
		"CONJUR_SSL_CERTIFICATE": stub.certPEM(),
		"JWT_TOKEN_PATH":         jwtPath,
	})

	provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "conjur"})
	require.NoError(t, err)
	p, ok := provider.(*Provider)
	require.True(t, ok)
	require.Equal(t, authnModeK8s, p.mode)

	p.k8sTokenFile = filepath.Join(t.TempDir(), "access-token")
	p.refresh = refreshOptions{interval: interval, newBackOff: fastBackOff(time.Second)}
	// The real authenticator writes the token file at the path its configuration
	// gives, /run/conjur/access-token unless overridden; redirect it to the temp file.
	switch c := p.AuthenticatorConfig.(type) {
	case *authnk8s.Config:
		c.Common.TokenFilePath = p.k8sTokenFile
	case *authnjwt.Config:
		c.Common.TokenFilePath = p.k8sTokenFile
	default:
		t.Fatalf("unexpected authenticator configuration %T", c)
	}
	if wrap != nil {
		tokenFile := p.k8sTokenFile
		p.newAuthenticator = func(conf authnConfig.Configuration) (authenticator.Authenticator, error) {
			token, err := file.NewAccessToken(tokenFile, file.WithAtomicWrite())
			if err != nil {
				return nil, err
			}
			return authenticator.NewAuthenticatorWithAccessToken(conf, wrap(token))
		}
	}
	t.Cleanup(func() {
		// A request hanging in the stub is not interrupted by Close.
		stub.unblock()
		if err := p.Close(); err != nil {
			t.Errorf("Close: %s", err)
		}
	})
	return p
}

// requireNoLeaks fails the test if it leaks goroutines. It is registered as a
// cleanup, so it runs after every other cleanup of the test registered later.
func requireNoLeaks(t *testing.T) {
	t.Helper()
	opt := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, opt) })
}

func readTokenFile(t *testing.T, p *Provider) string {
	t.Helper()
	data, err := os.ReadFile(p.k8sTokenFile)
	require.NoError(t, err)
	return string(data)
}

func getSecret(t *testing.T, p *Provider) {
	t.Helper()
	value, err := p.GetValue("db/password")
	require.NoError(t, err)
	assert.Equal(t, []byte(sdkSecretValue), value)
}

func TestSDKWiring_EndToEnd(t *testing.T) {
	requireNoLeaks(t)
	stub := newConjurStub(t)
	p := newSDKProvider(t, stub, time.Hour, nil)

	// Nothing talks to Conjur before the first request.
	require.Zero(t, stub.authnCalls.Load())

	values, err := p.GetValues("db/password")
	require.NoError(t, err)
	require.Contains(t, values, "db/password")
	require.NoError(t, values["db/password"].Error)
	assert.Equal(t, []byte(sdkSecretValue), values["db/password"].Value)

	require.EqualValues(t, 1, stub.authnCalls.Load())
	stub.mu.Lock()
	defer stub.mu.Unlock()
	assert.Equal(t, []string{sdkJWT}, stub.jwts, "the stub must see the JWT read from JWT_TOKEN_PATH")
	require.Len(t, stub.issued, 1)
	fileToken := readTokenFile(t, p)
	assert.True(t, stub.issued[fileToken], "the token file must hold the token the stub issued")
	assert.Equal(t, []string{fileToken}, stub.secretTokens, "the secret request must carry the issued token")
	assert.Empty(t, stub.violations)
}

func TestSDKWiring_OnlyWriteIsCalled(t *testing.T) {
	requireNoLeaks(t)
	stub := newConjurStub(t)
	var rec *recordingToken
	p := newSDKProvider(t, stub, 30*time.Millisecond, func(token access_token.AccessToken) access_token.AccessToken {
		rec = newRecordingToken(token)
		return rec
	})

	getSecret(t, p)
	require.NotNil(t, rec)
	waitFor(t, rec.writeDoneChan(), "the first token write")

	// A refresh updates the token file, through Write.
	drain(rec.writeDone)
	first := readTokenFile(t, p)
	waitFor(t, rec.writeDone, "a refresh to write the token")
	assert.NotEqual(t, first, readTokenFile(t, p), "the refresh must update the token file")

	getSecret(t, p)

	calls := rec.recorded()
	require.GreaterOrEqual(t, len(calls), 2, "expected the first authentication and at least one refresh")
	for _, call := range calls {
		assert.Equal(t, "Write", call, "the SDK authenticator must only call AccessToken.Write; calls: %v", calls)
	}
}

func (r *recordingToken) writeDoneChan() <-chan struct{} { return r.writeDone }

func drain(ch chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func TestSDKWiring_HangingRefresh_ServesCachedToken(t *testing.T) {
	requireNoLeaks(t)
	stub := newConjurStub(t)
	p := newSDKProvider(t, stub, 30*time.Millisecond, nil)

	getSecret(t, p)

	stub.hang.Store(true)
	waitFor(t, stub.reached, "a refresh to reach the hanging authenticate endpoint")
	cached := readTokenFile(t, p)

	done := make(chan struct{})
	go func() {
		defer close(done)
		getSecret(t, p)
	}()
	waitFor(t, done, "a request served from the cached token during the outage")
	assert.Equal(t, cached, readTokenFile(t, p), "the token file must not change while the refresh hangs")

	stub.unblock()
	require.Eventually(t, func() bool { return readTokenFile(t, p) != cached }, waitTimeout, 5*time.Millisecond,
		"a refresh after the outage must update the token file")
	getSecret(t, p)

	stub.mu.Lock()
	defer stub.mu.Unlock()
	assert.Empty(t, stub.violations)
}

func TestSDKWiring_NoTornTokenRead(t *testing.T) {
	requireNoLeaks(t)
	stub := newConjurStub(t)
	p := newSDKProvider(t, stub, 2*time.Millisecond, nil)
	getSecret(t, p)

	const workers = 8
	deadline := time.Now().Add(1200 * time.Millisecond)
	var requests, failures atomic.Int32
	var firstErr atomic.Value
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				requests.Add(1)
				value, err := p.GetValue("db/password")
				if err != nil || string(value) != sdkSecretValue {
					failures.Add(1)
					firstErr.CompareAndSwap(nil, fmt.Sprintf("value=%q err=%v", value, err))
				}
			}
		}()
	}
	wg.Wait()

	stub.mu.Lock()
	violations := append([]string(nil), stub.violations...)
	stub.mu.Unlock()

	assert.Empty(t, violations, "a secret request carried a token the stub never issued (torn read)")
	assert.Zero(t, failures.Load(), "requests failed, first: %v", firstErr.Load())
	assert.Greater(t, stub.issuedCount(), 10, "too few refreshes happened during the run to exercise the race")
	assert.Greater(t, int(requests.Load()), 50, "too few requests were made")
	assert.EqualValues(t, requests.Load()+1, stub.secretCalls.Load(), "every request must reach the secrets endpoint")
}
