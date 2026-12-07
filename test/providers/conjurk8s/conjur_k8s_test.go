//go:build integration

// IT-07: in a Kubernetes cluster, the Conjur provider in K8s mode logs in with
// the real authn-k8s authenticator and, while the authenticator endpoint is
// partitioned, keeps serving secrets with the cached access token until Conjur
// rejects it as expired.
//
// The test runs inside a pod whose identity Conjur's authn-k8s policy grants,
// see ../start and manifests/. The authenticator URL goes through an in-process
// TCP proxy, so the partition cuts off authentication only: retrieval goes to
// Conjur directly, and a retrieval with an expired token is rejected with a 401
// rather than failing as unreachable.
package main

import (
	"io"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	"github.com/cyberark/secretless-broker/internal/providers"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
	"github.com/cyberark/secretless-broker/test/util/conjurtest"
)

const (
	// variableID and secret are created by container/up.
	variableID = "it07/secret"
	secret     = "it07-s3cr3t"

	// hostTokenTTL is CONJUR_HOST_AUTHORIZATION_TOKEN_TTL on the Conjur
	// deployment, set by container/up from HOST_TOKEN_TTL in utils.sh. They must
	// match.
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

func TestIT07_K8sCachedTokenPartition(t *testing.T) {
	logs := conjurtest.CaptureLogs(t)
	proxy := conjurtest.NewBlockableProxy(t, requireEnv(t, "CONJUR_APPLIANCE_URL"))

	authnURL := proxy.URL() + "/authn-k8s/" + requireEnv(t, "IT07_AUTHENTICATOR_ID")
	t.Setenv("CONJUR_AUTHN_URL", authnURL)
	t.Setenv("CONJUR_TOKEN_TIMEOUT", tokenRefreshInterval.String())
	// K8s mode: no API key or token file may take priority over the URL.
	t.Setenv("CONJUR_AUTHN_API_KEY", "")
	t.Setenv("CONJUR_AUTHN_TOKEN_FILE", "")

	provider := newConjurProvider(t)

	// The first request logs in with authn-k8s through the proxy; the token
	// it gets is the cached token the rest of the test relies on.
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
