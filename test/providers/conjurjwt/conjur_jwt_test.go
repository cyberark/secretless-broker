//go:build integration

// IT-07 (authn-jwt variant): the Conjur provider in its token-refresh mode logs
// in with the authn-jwt authenticator and, while the authenticator endpoint is
// partitioned, keeps serving secrets with the cached access token until Conjur
// rejects it as expired.
//
// This is the same behaviour as ../conjurk8s, without a Kubernetes cluster: the
// provider runs the same login and refresh code for authn-jwt and authn-k8s.
// The test signs a JWT with a throwaway key and registers the public key with
// Conjur's authn-jwt authenticator. The authenticator URL goes through an
// in-process TCP proxy, so the partition cuts off authentication only:
// retrieval goes to Conjur directly, and a retrieval with an expired token is
// rejected with a 401 rather than failing as unreachable.
package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/joho/godotenv/autoload"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cyberark/conjur-api-go/conjurapi"
	"github.com/cyberark/conjur-api-go/conjurapi/authn"

	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	"github.com/cyberark/secretless-broker/internal/providers"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
)

const (
	account       = "dev"
	authenticator = "it07"
	issuer        = "it07-issuer"
	// subject is the JWT's sub claim: the host jwt-apps/it07, see conjur.yml.
	subject = "it07"

	// variableID and secret are created by conjur.yml and the test.
	variableID = "it07/secret"
	secret     = "it07-s3cr3t"

	// hostTokenTTL is CONJUR_HOST_AUTHORIZATION_TOKEN_TTL on the Conjur server,
	// see docker-compose.yml. They must match.
	hostTokenTTL = 5 * time.Second

	// tokenRefreshInterval is CONJUR_TOKEN_TIMEOUT: the refresh loop's first
	// attempt comes one interval after login, well inside the token TTL.
	tokenRefreshInterval = time.Second

	// loginBound bounds the first GetValues, which logs in: the provider retries
	// a failing login for up to 2 minutes. callBound bounds every later call.
	loginBound = 3 * time.Minute
	callBound  = 30 * time.Second

	// expiryDeadline bounds how long after the latest expiry Conjur may still
	// accept the token: Conjur checks expiry with second granularity.
	expiryDeadline = 3 * time.Second
)

// refreshWARN matches the provider's WARN for a failed authentication attempt
// of the refresh loop.
var refreshWARN = regexp.MustCompile(`WARN: Conjur provider could not authenticate, retrying in `)

func TestIT07_JWTCachedTokenPartition(t *testing.T) {
	logs := captureLogs(t)
	applianceURL := requireEnv(t, "CONJUR_APPLIANCE_URL")
	proxy := newBlockableProxy(t, applianceURL)

	jwtPath := configureAuthenticator(t, applianceURL)

	t.Setenv("CONJURRC", filepath.Join(t.TempDir(), "conjurrc"))
	t.Setenv("CONJUR_ACCOUNT", account)
	t.Setenv("CONJUR_AUTHN_URL", proxy.URL()+"/authn-jwt/"+authenticator)
	t.Setenv("JWT_TOKEN_PATH", jwtPath)
	t.Setenv("CONJUR_TOKEN_TIMEOUT", tokenRefreshInterval.String())
	// Token refresh mode: no API key or token file may take priority over the URL.
	t.Setenv("CONJUR_AUTHN_LOGIN", "")
	t.Setenv("CONJUR_AUTHN_API_KEY", "")
	t.Setenv("CONJUR_AUTHN_TOKEN_FILE", "")

	provider := newConjurProvider(t)

	// The first request logs in with authn-jwt through the proxy; the token it
	// gets is the cached token the rest of the test relies on.
	loggedInAt := time.Now()
	requireValue(t, provider, loginBound)

	proxy.Block()
	blockedAt := time.Now()
	// Only a WARN logged after the block counts as the refresh failing because
	// of the partition; a slow first login may have logged retries before it.
	logLenAtBlock := len(logs.String())
	refreshWarned := func() bool {
		return refreshWARN.MatchString(logs.String()[logLenAtBlock:])
	}
	// The refresh loop issues a new token every second, so the token in use at
	// the block was issued at some point after the login. Conjur checks expiry
	// with second granularity, so it is valid until at least one second short
	// of its TTL after the login (earliestExpiry), and expires at the latest
	// one TTL after the block (latestExpiry).
	earliestExpiry := loggedInAt.Add(hostTokenTTL - time.Second)
	latestExpiry := blockedAt.Add(hostTokenTTL)
	t.Logf("logged in %s before the authenticator was blocked",
		blockedAt.Sub(loggedInAt).Round(time.Millisecond))

	t.Run("Provides with the cached token while the authenticator is partitioned", func(t *testing.T) {
		var warnAt time.Time
		// Until a second before the earliest expiry, the cached token must serve.
		for time.Now().Before(earliestExpiry.Add(-time.Second)) {
			requireValue(t, provider, callBound)
			if warnAt.IsZero() && refreshWarned() {
				warnAt = time.Now()
			}
			time.Sleep(200 * time.Millisecond)
		}
		// The first refresh attempt after the block comes about one interval
		// later. Give a slow first login, which delays it, until the latest
		// expiry, without calling GetValues, as the token may have expired.
		for warnAt.IsZero() && time.Now().Before(latestExpiry) {
			if refreshWarned() {
				warnAt = time.Now()
			}
			time.Sleep(100 * time.Millisecond)
		}
		require.False(t, warnAt.IsZero(),
			"no WARN for a failed refresh within the TTL; log:\n%s", logs.String())
		t.Logf("first WARN %s after the block", warnAt.Sub(blockedAt).Round(time.Millisecond))
	})

	t.Run("Fails with ErrAuthFailed once the cached token expires", func(t *testing.T) {
		var fetchErr *providererrors.CredentialFetchError
		var failedAt time.Time
		for deadline := latestExpiry.Add(expiryDeadline); time.Now().Before(deadline); {
			values, err := getValues(t, provider, callBound)
			require.NoError(t, err)
			if values[variableID].Error != nil {
				failedAt = time.Now()
				var ok bool
				fetchErr, ok = values[variableID].Error.(*providererrors.CredentialFetchError)
				require.True(t, ok, "expected a *CredentialFetchError, got %T: %v",
					values[variableID].Error, values[variableID].Error)
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		require.NotNil(t, fetchErr, "the provider still served the secret %s after the TTL", expiryDeadline)

		assert.Equal(t, providererrors.ErrAuthFailed, fetchErr.Code)
		assert.Equal(t, "conjur", fetchErr.Provider)
		// The error is Conjur's 401 for the expired token, not a failure to
		// authenticate: the message names the rejected credentials, and the
		// K8s mode's hint.
		assert.Contains(t, fetchErr.Message, "Conjur rejected the credentials")
		assert.Contains(t, fetchErr.Message, "CONJUR_AUTHN_URL")
		assert.True(t, failedAt.After(earliestExpiry),
			"ErrAuthFailed came %s after login, before the %s TTL elapsed",
			failedAt.Sub(loggedInAt), hostTokenTTL)
		t.Logf("ErrAuthFailed %s after login", failedAt.Sub(loggedInAt).Round(time.Millisecond))
	})

	assert.NotContains(t, logs.String(), secret, "the secret value must not be logged")
}

// configureAuthenticator generates a signing key, registers its public key with
// the authn-jwt authenticator, gives the secret a value and
// returns the path of a JWT, signed by the key, for the provider to log in with.
func configureAuthenticator(t *testing.T, applianceURL string) string {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	const kid = "it07"

	jwks, err := json.Marshal(map[string]any{
		"type": "jwks",
		"value": map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "alg": "RS256", "use": "sig", "kid": kid,
			"n": b64(key.N.Bytes()),
			"e": b64(big.NewInt(int64(key.E)).Bytes()),
		}}},
	})
	require.NoError(t, err)

	admin := adminClient(t, applianceURL)
	prefix := "conjur/authn-jwt/" + authenticator + "/"
	for name, value := range map[string]string{
		"public-keys":        string(jwks),
		"issuer":             issuer,
		"token-app-property": "sub",
		"identity-path":      "jwt-apps",
	} {
		require.NoError(t, admin.AddSecret(prefix+name, value), name)
	}
	require.NoError(t, admin.AddSecret(variableID, secret))

	jwtPath := filepath.Join(t.TempDir(), "jwt")
	require.NoError(t, os.WriteFile(jwtPath, []byte(signJWT(t, key, kid)), 0600))
	return jwtPath
}

// signJWT returns an RS256 JWT for the test's host, valid for an hour.
func signJWT(t *testing.T, key *rsa.PrivateKey, kid string) string {
	t.Helper()

	header, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
	require.NoError(t, err)
	now := time.Now()
	claims, err := json.Marshal(map[string]any{
		"iss": issuer, "sub": subject,
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
	require.NoError(t, err)
	signingInput := b64(header) + "." + b64(claims)
	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	require.NoError(t, err)
	return signingInput + "." + b64(signature)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// adminClient is a Conjur client logged in as admin.
func adminClient(t *testing.T, applianceURL string) *conjurapi.Client {
	t.Helper()

	client, err := conjurapi.NewClientFromKey(
		conjurapi.Config{
			ApplianceURL:      applianceURL,
			SSLCertPath:       os.Getenv("CONJUR_CERT_FILE"),
			Account:           account,
			CredentialStorage: conjurapi.CredentialStorageNone,
		},
		authn.LoginPair{Login: "admin", APIKey: requireEnv(t, "ADMIN_API_KEY")},
	)
	require.NoError(t, err)
	return client
}

// getValues calls GetValues with a bound, so a hang fails the test instead of
// running into the go test timeout.
func getValues(t *testing.T, provider plugin_v1.Provider, bound time.Duration) (map[string]plugin_v1.ProviderResponse, error) {
	t.Helper()

	type result struct {
		values map[string]plugin_v1.ProviderResponse
		err    error
	}
	done := make(chan result, 1)
	go func() {
		values, err := provider.GetValues(variableID)
		done <- result{values, err}
	}()
	select {
	case r := <-done:
		return r.values, r.err
	case <-time.After(bound):
		t.Fatalf("GetValues did not return within %s", bound)
		return nil, nil
	}
}

func requireValue(t *testing.T, provider plugin_v1.Provider, bound time.Duration) {
	t.Helper()

	values, err := getValues(t, provider, bound)
	require.NoError(t, err)
	require.NoError(t, values[variableID].Error)
	require.Equal(t, secret, string(values[variableID].Value))
}

func newConjurProvider(t *testing.T) plugin_v1.Provider {
	t.Helper()

	provider, err := providers.ProviderFactories["conjur"](plugin_v1.ProviderOptions{Name: "conjur"})
	require.NoError(t, err)
	if closer, ok := provider.(io.Closer); ok {
		t.Cleanup(func() { assert.NoError(t, closer.Close()) })
	}
	return provider
}

func requireEnv(t *testing.T, name string) string {
	t.Helper()

	value := os.Getenv(name)
	require.NotEmpty(t, value, "%s must be set; run the test with ./start and ./test", name)
	return value
}

// syncBuffer is a strings.Builder that is safe to write from the provider's
// goroutines while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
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
// to the returned buffer as well as to the test output, and restores it after
// the test.
func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()

	buf := &syncBuffer{}
	prevWriter := log.Writer()
	log.SetOutput(io.MultiWriter(buf, prevWriter))
	t.Cleanup(func() {
		log.SetOutput(prevWriter)
	})
	return buf
}

// blockableProxy forwards TCP connections on localhost to Conjur until it is
// blocked, after which nothing is listening and open connections are closed.
// It forwards raw TCP, so the authn-k8s client's mutual TLS with Conjur is
// unchanged.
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

// URL is the https URL of the proxy. Conjur's certificate names localhost, see
// start.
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
