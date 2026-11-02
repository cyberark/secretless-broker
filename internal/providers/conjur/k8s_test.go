package conjur

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cenkalti/backoff"
	"github.com/cyberark/conjur-api-go/conjurapi"
	"github.com/cyberark/conjur-api-go/conjurapi/response"
	"github.com/cyberark/conjur-authn-k8s-client/pkg/access_token"
	"github.com/cyberark/conjur-authn-k8s-client/pkg/authenticator"
	authnConfig "github.com/cyberark/conjur-authn-k8s-client/pkg/authenticator/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
)

// closeBound is the most Close may take, as required of the Provider Engine
// teardown.
const closeBound = 2 * time.Second

// fakeK8sAuthenticator counts its calls and hands each one, numbered from 1, to
// authenticate. A nil authenticate succeeds. It writes no token file: the
// provider no longer takes part in that write.
type fakeK8sAuthenticator struct {
	calls        atomic.Int32
	authenticate func(ctx context.Context, call int32) error
}

func (f *fakeK8sAuthenticator) Authenticate() error {
	return f.AuthenticateWithContext(context.Background())
}

func (f *fakeK8sAuthenticator) AuthenticateWithContext(ctx context.Context) error {
	call := f.calls.Add(1)
	if f.authenticate != nil {
		if err := f.authenticate(ctx, call); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeK8sAuthenticator) GetAccessToken() access_token.AccessToken {
	return nil
}

// blockUntilCancelled returns an authenticate func that succeeds on the calls
// before call, and blocks on call and after until ctx is cancelled. entered is
// closed when call starts.
func blockUntilCancelled(call int32, entered chan struct{}) func(context.Context, int32) error {
	var once sync.Once
	return func(ctx context.Context, n int32) error {
		if n < call {
			return nil
		}
		once.Do(func() { close(entered) })
		<-ctx.Done()
		return ctx.Err()
	}
}

// syncBuffer is a log output that may be read while the token refresh loop
// writes to it.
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

// newTestBackOff returns a backoff of a few milliseconds per attempt, which
// stops after maxElapsed.
func newTestBackOff(maxElapsed time.Duration) *backoff.ExponentialBackOff {
	b := backoff.NewExponentialBackOff()
	b.InitialInterval = time.Millisecond
	b.RandomizationFactor = 0
	b.Multiplier = 2
	b.MaxInterval = 5 * time.Millisecond
	b.MaxElapsedTime = maxElapsed
	return b
}

// k8sTestProvider is a P3 provider wired to fakes, and the log it writes.
type k8sTestProvider struct {
	*Provider
	logs *syncBuffer
	// authenticators counts the authenticators constructed.
	authenticators atomic.Int32
}

// newK8sTestProvider returns a P3 provider that uses auth, builds its clients
// with factory, waits interval between token refreshes and backs off
// according to newBackOff. It makes no network calls. The provider is closed
// when the test ends, before the log output is restored.
func newK8sTestProvider(
	t *testing.T,
	auth authenticator.Authenticator,
	factory ClientFactory,
	interval time.Duration,
	newBackOff func() *backoff.ExponentialBackOff,
) *k8sTestProvider {
	t.Helper()

	jwtTokenPath := filepath.Join(t.TempDir(), "jwt")
	require.NoError(t, os.WriteFile(jwtTokenPath, []byte("jwt"), 0600))
	setTestEnv(t, testApplianceURL, map[string]string{
		"CONJUR_AUTHN_URL":       testApplianceURL + "/authn-k8s/test",
		"CONJUR_AUTHN_LOGIN":     "host/conjur/authn-k8s/test/apps/secretless",
		"MY_POD_NAME":            "secretless",
		"MY_POD_NAMESPACE":       "default",
		"CONJUR_SSL_CERTIFICATE": "dummy-cert",
		"JWT_TOKEN_PATH":         jwtTokenPath,
	})
	logs := &syncBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	provider, err := newProvider(plugin_v1.ProviderOptions{Name: "conjur"}, factory, (&mockStorageModeSetter{}).set)
	require.NoError(t, err)
	require.Equal(t, authnModeK8s, provider.mode)

	tp := &k8sTestProvider{Provider: provider, logs: logs}
	provider.newAuthenticator = func(authnConfig.Configuration) (authenticator.Authenticator, error) {
		tp.authenticators.Add(1)
		return auth, nil
	}
	provider.k8sTokenFile = filepath.Join(t.TempDir(), "access-token")
	provider.refresh = refreshOptions{interval: interval, newBackOff: newBackOff}
	t.Cleanup(func() {
		// Bounded, so that a Close that hangs fails the test instead of hanging it.
		select {
		case <-startClose(tp):
		case <-time.After(closeBound + time.Second):
			t.Errorf("Close did not return within %s", closeBound)
		}
	})
	return tp
}

// fastBackOff returns newBackOff for rounds of maxElapsed.
func fastBackOff(maxElapsed time.Duration) func() *backoff.ExponentialBackOff {
	return func() *backoff.ExponentialBackOff { return newTestBackOff(maxElapsed) }
}

// loopDone returns the done channel of the running token refresh loop, nil if
// none was started.
func (p *k8sTestProvider) loopDoneChan() chan struct{} {
	p.lifeMu.Lock()
	defer p.lifeMu.Unlock()
	return p.loopDone
}

// requireGetValue requires that the provider returns the secret of the fake
// client.
func requireGetValue(t *testing.T, p *k8sTestProvider) {
	t.Helper()
	value, err := p.GetValue("db/password")
	require.NoError(t, err)
	assert.Equal(t, []byte("s3cr3t"), value)
}

// waitTimeout bounds every wait of a test on the code under test, so that a
// regression fails the test instead of hanging it.
const waitTimeout = 5 * time.Second

// waitFor requires that ch is closed within waitTimeout.
func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(waitTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// closeResult is the outcome of a Close run by startClose.
type closeResult struct {
	err     error
	elapsed time.Duration
}

// startClose runs p.Close in a goroutine, so that a Close that hangs fails the
// test rather than blocking it.
func startClose(p *k8sTestProvider) <-chan closeResult {
	result := make(chan closeResult, 1)
	go func() {
		start := time.Now()
		err := p.Close()
		result <- closeResult{err: err, elapsed: time.Since(start)}
	}()
	return result
}

// waitClose requires that the Close started by startClose returns within
// closeBound, and returns its error.
func waitClose(t *testing.T, result <-chan closeResult) error {
	t.Helper()
	select {
	case r := <-result:
		require.Less(t, r.elapsed, closeBound, "Close must return within %s", closeBound)
		return r.err
	case <-time.After(closeBound + time.Second):
		t.Fatalf("Close did not return within %s", closeBound)
		return nil
	}
}

// closeWithinBound closes p and requires that Close returns within closeBound.
func closeWithinBound(t *testing.T, p *k8sTestProvider) error {
	t.Helper()
	return waitClose(t, startClose(p))
}

// getValueWithin requires that a request returns within waitTimeout, and
// returns its result.
func getValueWithin(t *testing.T, p *k8sTestProvider) ([]byte, error) {
	t.Helper()
	type result struct {
		value []byte
		err   error
	}
	got := make(chan result, 1)
	go func() {
		value, err := p.GetValue("db/password")
		got <- result{value, err}
	}()
	select {
	case r := <-got:
		return r.value, r.err
	case <-time.After(waitTimeout):
		t.Fatal("the request did not return; is it blocked?")
		return nil, nil
	}
}

// requireLoopStopped requires that the token refresh loop has returned.
func requireLoopStopped(t *testing.T, p *k8sTestProvider) {
	t.Helper()
	done := p.loopDoneChan()
	require.NotNil(t, done, "the token refresh loop was never started")
	select {
	case <-done:
	default:
		t.Fatal("the token refresh loop is still running")
	}
}

// CT-14: the token refresh goroutine stops within the bound on Close, whatever
// it is doing, and leaks nothing.
func TestK8sGoroutineClose(t *testing.T) {
	t.Run("idle provider", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		p := newK8sTestProvider(t, &fakeK8sAuthenticator{}, (&mockClientFactory{}).newClient, time.Hour, fastBackOff(time.Second))

		require.NoError(t, closeWithinBound(t, p))
		assert.Nil(t, p.loopDoneChan())
	})

	t.Run("goroutine in the interval wait", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		p := newK8sTestProvider(t, &fakeK8sAuthenticator{}, (&mockClientFactory{}).newClient, time.Hour, fastBackOff(time.Second))
		requireGetValue(t, p)

		require.NoError(t, closeWithinBound(t, p))
		requireLoopStopped(t, p)
	})

	t.Run("goroutine in a backoff wait", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		failed := make(chan struct{})
		var once sync.Once
		auth := &fakeK8sAuthenticator{authenticate: func(_ context.Context, call int32) error {
			if call == 1 {
				return nil
			}
			once.Do(func() { close(failed) })
			return errors.New("conjur unreachable")
		}}
		hourBackOff := func() *backoff.ExponentialBackOff {
			b := newTestBackOff(0)
			b.InitialInterval, b.MaxInterval = time.Hour, time.Hour
			return b
		}
		p := newK8sTestProvider(t, auth, (&mockClientFactory{}).newClient, time.Millisecond, hourBackOff)
		requireGetValue(t, p)
		waitFor(t, failed, "a failed refresh")

		require.NoError(t, closeWithinBound(t, p))
		requireLoopStopped(t, p)
		assert.Equal(t, int32(2), auth.calls.Load(), "the backoff wait must not be cut short by a retry")
	})

	t.Run("goroutine blocked in AuthenticateWithContext", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		entered := make(chan struct{})
		auth := &fakeK8sAuthenticator{authenticate: blockUntilCancelled(2, entered)}
		p := newK8sTestProvider(t, auth, (&mockClientFactory{}).newClient, time.Millisecond, fastBackOff(time.Second))
		requireGetValue(t, p)
		waitFor(t, entered, "a blocked refresh")

		require.NoError(t, closeWithinBound(t, p))
		requireLoopStopped(t, p)
	})

	t.Run("goroutine that ignores ctx and does not stop in time", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		auth := &fakeK8sAuthenticator{authenticate: func(_ context.Context, call int32) error {
			if call < 2 {
				return nil
			}
			once.Do(func() { close(entered) })
			<-release // ignores ctx, like an authenticator stuck in a call that can't be interrupted
			return nil
		}}
		p := newK8sTestProvider(t, auth, (&mockClientFactory{}).newClient, 10*time.Millisecond, fastBackOff(time.Second))
		p.closeTimeout = 100 * time.Millisecond
		requireGetValue(t, p)
		waitFor(t, entered, "a stuck refresh")

		err := closeWithinBound(t, p)

		require.Error(t, err)
		assert.Contains(t, p.logs.String(), "WARN: Conjur provider access token refresh did not stop within 100ms")
		// Once it has stopped, closing again succeeds.
		close(release)
		require.NoError(t, closeWithinBound(t, p))
		requireLoopStopped(t, p)
	})

	t.Run("Close is idempotent", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		p := newK8sTestProvider(t, &fakeK8sAuthenticator{}, (&mockClientFactory{}).newClient, time.Hour, fastBackOff(time.Second))
		requireGetValue(t, p)

		require.NoError(t, closeWithinBound(t, p))
		require.NoError(t, closeWithinBound(t, p))
		requireLoopStopped(t, p)
	})

	t.Run("Close is safe alongside GetValues", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		p := newK8sTestProvider(t, &fakeK8sAuthenticator{}, (&mockClientFactory{}).newClient, time.Millisecond, fastBackOff(time.Second))
		requireGetValue(t, p)

		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 20; j++ {
					_, _ = p.GetValues("db/password")
				}
			}()
		}
		require.NoError(t, closeWithinBound(t, p))
		wg.Wait()
		requireLoopStopped(t, p)
	})

	t.Run("Close in the standard modes does nothing", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		apiKeyProvider := newAPIKeyProvider(t, &mockClientFactory{})
		_, err := apiKeyProvider.GetValue("db/password")
		require.NoError(t, err)

		assert.NoError(t, apiKeyProvider.Close())
		assert.NoError(t, apiKeyProvider.Close())
		assert.NoError(t, (&Provider{}).Close())
	})
}

// The first request initializes the client and starts exactly one token
// refresh loop; later requests reuse it.
func TestK8s_StartsOneTokenRefreshLoop(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	auth := &fakeK8sAuthenticator{}
	factory := &mockClientFactory{}
	p := newK8sTestProvider(t, auth, factory.newClient, time.Hour, fastBackOff(time.Second))

	requireGetValue(t, p)
	done := p.loopDoneChan()
	require.NotNil(t, done)
	for i := 0; i < 3; i++ {
		requireGetValue(t, p)
	}

	assert.Equal(t, int32(1), p.authenticators.Load())
	assert.Equal(t, int32(1), auth.calls.Load(), "only the initialization authenticates before the interval")
	assert.Equal(t, done, p.loopDoneChan(), "later requests must not start another loop")
	assert.Equal(t, int32(4), factory.calls.Load(), "each request builds a client from the current token")
	require.NoError(t, p.Close())
	requireLoopStopped(t, p)
}

// A refresh that fails leaves the last token in place, so requests keep
// succeeding while the token is valid.
func TestK8s_RefreshFailure_ServesLastToken(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	auth := &fakeK8sAuthenticator{authenticate: func(_ context.Context, call int32) error {
		if call == 1 {
			return nil
		}
		return errors.New("conjur unreachable")
	}}
	p := newK8sTestProvider(t, auth, (&mockClientFactory{}).newClient, time.Millisecond, fastBackOff(20*time.Millisecond))
	requireGetValue(t, p)

	require.Eventually(t, func() bool {
		return strings.Contains(p.logs.String(), "backoff exhausted, retrying")
	}, closeBound, time.Millisecond)
	requireGetValue(t, p)

	logs := p.logs.String()
	assert.Contains(t, logs, "WARN: Conjur provider could not authenticate, retrying in")
	assert.Contains(t, logs, "WARN: Conjur provider could not refresh the access token in '"+p.k8sTokenFile+"'")
	require.NoError(t, p.Close())
	requireLoopStopped(t, p)
}

// Once the token has expired, Conjur answers 401, which is ErrAuthFailed.
func TestK8s_ExpiredToken_IsAuthFailed(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	client := &mockConjurClient{}
	p := newK8sTestProvider(t, &fakeK8sAuthenticator{}, (&mockClientFactory{client: client}).newClient, time.Hour, fastBackOff(time.Second))
	requireGetValue(t, p)

	// The token has expired.
	client.mu.Lock()
	client.retrieveErrs = []error{&response.ConjurError{Code: http.StatusUnauthorized, Message: "Unauthorized"}}
	client.mu.Unlock()
	_, err := p.GetValue("db/password")

	var cfe *providererrors.CredentialFetchError
	require.ErrorAs(t, err, &cfe)
	assert.Equal(t, providererrors.ErrAuthFailed, cfe.Code)
	assert.Contains(t, cfe.Message, "CONJUR_AUTHN_URL")
	require.NoError(t, p.Close())
}

// A client that can't be built from the token file on a later request is
// reported, rather than ending the process.
func TestK8s_PerRequestClientFailure_IsCredentialFetchError(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	var calls atomic.Int32
	client := &mockConjurClient{}
	factory := func(conjurapi.Config, ...conjurapi.Telemetry) (ConjurClient, error) {
		if calls.Add(1) == 2 {
			return nil, errors.New("bad certificate")
		}
		return client, nil
	}
	p := newK8sTestProvider(t, &fakeK8sAuthenticator{}, factory, time.Hour, fastBackOff(time.Second))
	requireGetValue(t, p)

	_, err := p.GetValue("db/password")

	var cfe *providererrors.CredentialFetchError
	require.ErrorAs(t, err, &cfe)
	assert.Equal(t, providererrors.ErrConfigInvalid, cfe.Code)
	assert.NotContains(t, cfe.Message, "bad certificate")
	assert.Contains(t, p.logs.String(), "bad certificate")

	// The token can't be loaded: reported as an authentication failure.
	client.refreshErrs = []error{errors.New("token unreadable")}
	_, err = p.GetValue("db/password")
	require.ErrorAs(t, err, &cfe)
	assert.Equal(t, providererrors.ErrAuthFailed, cfe.Code)
	assert.NotContains(t, cfe.Message, "token unreadable")

	// The next request recovers.
	requireGetValue(t, p)
	require.NoError(t, p.Close())
}

// Close during an initialization that is still authenticating cuts it short,
// and no token refresh loop is started.
func TestK8s_CloseDuringInit_StartsNoLoop(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	entered := make(chan struct{})
	auth := &fakeK8sAuthenticator{authenticate: blockUntilCancelled(1, entered)}
	p := newK8sTestProvider(t, auth, (&mockClientFactory{}).newClient, time.Millisecond, fastBackOff(time.Minute))

	got := make(chan error, 1)
	go func() {
		_, err := p.GetValue("db/password")
		got <- err
	}()
	waitFor(t, entered, "the initialization to authenticate")
	require.NoError(t, closeWithinBound(t, p))

	var cfe *providererrors.CredentialFetchError
	select {
	case err := <-got:
		require.ErrorAs(t, err, &cfe)
	case <-time.After(waitTimeout):
		t.Fatal("Close did not cut the initialization short")
	}
	assert.Equal(t, providererrors.ErrAuthFailed, cfe.Code)
	// A later request doesn't authenticate or start a loop either.
	_, err := p.GetValue("db/password")
	require.ErrorAs(t, err, &cfe)
	assert.Nil(t, p.loopDoneChan())
	assert.Equal(t, int32(1), auth.calls.Load())
}

// Close after the initialization has authenticated, but before it starts the
// token refresh loop, keeps the loop from starting.
func TestK8s_CloseBeforeLoopStarts_StartsNoLoop(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	var p *k8sTestProvider
	factory := func(conjurapi.Config, ...conjurapi.Telemetry) (ConjurClient, error) {
		// Closed while the initialization holds initMu, which Close must not wait for.
		select {
		case r := <-startClose(p):
			assert.NoError(t, r.err)
		case <-time.After(closeBound + time.Second):
			t.Errorf("Close blocked on the initialization")
		}
		return &mockConjurClient{}, nil
	}
	p = newK8sTestProvider(t, &fakeK8sAuthenticator{}, factory, time.Millisecond, fastBackOff(time.Second))

	_, err := p.GetValue("db/password")

	var cfe *providererrors.CredentialFetchError
	require.ErrorAs(t, err, &cfe)
	assert.Nil(t, p.loopDoneChan())
	assert.Nil(t, p.Conjur)
	assert.Contains(t, p.logs.String(), "not starting the access token refresh")
}

// fetchAccessTokenLoop runs the loop until stop returns, then cancels it, and
// requires that it returns within closeBound.
func runTokenRefreshLoop(t *testing.T, auth authenticator.Authenticator, opts refreshOptions, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		fetchAccessTokenLoop(ctx, auth, "/run/conjur/access-token", opts)
	}()

	stop()
	cancel()
	select {
	case <-returned:
	case <-time.After(closeBound):
		t.Fatal("fetchAccessTokenLoop did not return once its context was cancelled")
	}
}

func Test_fetchAccessTokenLoop(t *testing.T) {
	t.Run("retries a failing refresh until it succeeds", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		logs := &syncBuffer{}
		log.SetOutput(logs)
		defer log.SetOutput(os.Stderr)
		succeeded := make(chan struct{})
		var once sync.Once
		// Each round of 3ms fits a few attempts, so 6 failures span rounds.
		auth := &fakeK8sAuthenticator{authenticate: func(_ context.Context, call int32) error {
			if call <= 6 {
				return errors.New("conjur unreachable")
			}
			once.Do(func() { close(succeeded) })
			return nil
		}}

		runTokenRefreshLoop(t, auth, refreshOptions{interval: time.Millisecond, newBackOff: fastBackOff(3 * time.Millisecond)}, func() {
			waitFor(t, succeeded, "a successful refresh")
		})

		assert.GreaterOrEqual(t, auth.calls.Load(), int32(7))
		assert.Contains(t, logs.String(), "WARN: Conjur provider could not authenticate, retrying in")
		assert.Contains(t, logs.String(), "backoff exhausted, retrying")
		assert.NotContains(t, logs.String(), "s3cr3t")
	})

	t.Run("returns when cancelled during the interval wait", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		auth := &fakeK8sAuthenticator{}

		runTokenRefreshLoop(t, auth, refreshOptions{interval: time.Hour, newBackOff: fastBackOff(time.Second)}, func() {
			time.Sleep(10 * time.Millisecond)
		})

		assert.Zero(t, auth.calls.Load())
	})

	t.Run("returns when cancelled during a backoff wait", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		failed := make(chan struct{})
		var once sync.Once
		auth := &fakeK8sAuthenticator{authenticate: func(context.Context, int32) error {
			once.Do(func() { close(failed) })
			return errors.New("conjur unreachable")
		}}
		hourBackOff := func() *backoff.ExponentialBackOff {
			b := newTestBackOff(0)
			b.InitialInterval, b.MaxInterval = time.Hour, time.Hour
			return b
		}

		runTokenRefreshLoop(t, auth, refreshOptions{interval: time.Millisecond, newBackOff: hourBackOff}, func() {
			waitFor(t, failed, "a failed refresh")
		})

		assert.Equal(t, int32(1), auth.calls.Load())
	})

	t.Run("returns when cancelled during a blocked AuthenticateWithContext", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		entered := make(chan struct{})
		auth := &fakeK8sAuthenticator{authenticate: blockUntilCancelled(1, entered)}

		runTokenRefreshLoop(t, auth, refreshOptions{interval: time.Millisecond, newBackOff: fastBackOff(time.Minute)}, func() {
			waitFor(t, entered, "a blocked refresh")
		})

		assert.Equal(t, int32(1), auth.calls.Load())
	})
}

// While a refresh waits out its backoff, requests are served with
// the last token instead of waiting for the refresh.
func TestK8s_BackoffWait_DoesNotBlockRequests(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	failed := make(chan struct{})
	var once sync.Once
	auth := &fakeK8sAuthenticator{authenticate: func(_ context.Context, call int32) error {
		if call == 1 {
			return nil
		}
		once.Do(func() { close(failed) })
		return errors.New("conjur unreachable")
	}}
	hourBackOff := func() *backoff.ExponentialBackOff {
		b := newTestBackOff(0)
		b.InitialInterval, b.MaxInterval = time.Hour, time.Hour
		return b
	}
	p := newK8sTestProvider(t, auth, (&mockClientFactory{}).newClient, time.Millisecond, hourBackOff)
	requireGetValue(t, p)
	waitFor(t, failed, "a failed refresh")

	value, err := getValueWithin(t, p)

	require.NoError(t, err)
	assert.Equal(t, []byte("s3cr3t"), value)
	// The refresh logs the WARN after the authenticator has returned, so it may
	// land after the request is served.
	require.Eventually(t, func() bool {
		return strings.Contains(p.logs.String(), "WARN: Conjur provider could not authenticate, retrying in 1h0m0s")
	}, closeBound, time.Millisecond)
	require.NoError(t, closeWithinBound(t, p))
}

// Requests run concurrently: a slow request to Conjur doesn't delay the others.
func TestK8s_Requests_RunConcurrently(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	var inFlight, peak atomic.Int32
	var armed atomic.Bool
	bothIn := make(chan struct{})
	var once sync.Once
	factory := func(conjurapi.Config, ...conjurapi.Telemetry) (ConjurClient, error) {
		return &concurrencyClient{mockConjurClient: &mockConjurClient{}, inFlight: &inFlight, peak: &peak, armed: &armed, bothIn: bothIn, once: &once}, nil
	}
	p := newK8sTestProvider(t, &fakeK8sAuthenticator{}, factory, time.Hour, fastBackOff(time.Second))
	requireGetValue(t, p)
	armed.Store(true)

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := p.GetValue("db/password")
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	assert.Equal(t, int32(2), peak.Load(), "two requests should have been in flight at once")
	require.NoError(t, p.Close())
}

// concurrencyClient blocks each RetrieveSecret until two are in flight.
type concurrencyClient struct {
	*mockConjurClient
	inFlight, peak *atomic.Int32
	armed          *atomic.Bool
	bothIn         chan struct{}
	once           *sync.Once
}

func (c *concurrencyClient) RetrieveSecret(variableID string) ([]byte, error) {
	if !c.armed.Load() {
		return c.mockConjurClient.RetrieveSecret(variableID)
	}
	n := c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	for {
		peak := c.peak.Load()
		if n <= peak || c.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	if n == 2 {
		c.once.Do(func() { close(c.bothIn) })
	}
	select {
	case <-c.bothIn:
	case <-time.After(2 * time.Second):
	}
	return c.mockConjurClient.RetrieveSecret(variableID)
}

// An initialization that can't authenticate fails the request with
// ErrAuthFailed and starts no token refresh loop; a later request retries it.
func TestK8s_InitFailure_IsRetriedByLaterRequest(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	var failing atomic.Bool
	failing.Store(true)
	auth := &fakeK8sAuthenticator{authenticate: func(context.Context, int32) error {
		if failing.Load() {
			return errors.New("authenticator rejected the pod")
		}
		return nil
	}}
	factory := &mockClientFactory{}
	p := newK8sTestProvider(t, auth, factory.newClient, time.Hour, fastBackOff(10*time.Millisecond))

	_, err := getValueWithin(t, p)

	var cfe *providererrors.CredentialFetchError
	require.ErrorAs(t, err, &cfe)
	assert.Equal(t, providererrors.ErrAuthFailed, cfe.Code)
	assert.NotContains(t, cfe.Message, "authenticator rejected the pod")
	assert.Contains(t, p.logs.String(), "authenticator rejected the pod")
	assert.Greater(t, auth.calls.Load(), int32(1), "the initialization must retry with backoff")
	assert.Nil(t, p.Conjur)
	assert.Nil(t, p.loopDoneChan(), "no token refresh loop may start after a failed initialization")
	assert.Zero(t, factory.calls.Load(), "no client may be built without a token")

	failing.Store(false)
	requireGetValue(t, p)
	assert.NotNil(t, p.loopDoneChan())
	require.NoError(t, p.Close())
	requireLoopStopped(t, p)
}

// An authenticator that can't be constructed fails the request with
// ErrAuthFailed and doesn't end the process.
func TestK8s_AuthenticatorConstructionFailure_IsAuthFailed(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	p := newK8sTestProvider(t, &fakeK8sAuthenticator{}, (&mockClientFactory{}).newClient, time.Hour, fastBackOff(time.Second))
	p.newAuthenticator = func(authnConfig.Configuration) (authenticator.Authenticator, error) {
		return nil, errors.New("bad authenticator config")
	}

	_, err := p.GetValue("db/password")

	var cfe *providererrors.CredentialFetchError
	require.ErrorAs(t, err, &cfe)
	assert.Equal(t, providererrors.ErrAuthFailed, cfe.Code)
	assert.Contains(t, p.logs.String(), "bad authenticator config")
	assert.Nil(t, p.loopDoneChan())
}

// A refresh that hangs in the authenticator doesn't block requests: they are
// served with the cached token.
func TestK8s_HangingRefresh_DoesNotBlockRequests(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	entered := make(chan struct{})
	auth := &fakeK8sAuthenticator{authenticate: blockUntilCancelled(2, entered)}
	p := newK8sTestProvider(t, auth, (&mockClientFactory{}).newClient, time.Millisecond, fastBackOff(time.Second))
	requireGetValue(t, p)
	waitFor(t, entered, "a hanging refresh")

	for i := 0; i < 5; i++ {
		value, err := getValueWithin(t, p)
		require.NoError(t, err)
		assert.Equal(t, []byte("s3cr3t"), value)
	}

	require.NoError(t, closeWithinBound(t, p))
	requireLoopStopped(t, p)
}

// A request in flight never delays a refresh or other requests: nothing is
// shared between them, because the token file is written atomically.
func TestK8s_SlowRequest_DoesNotDelayRefreshOrRequests(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	slowEntered := make(chan struct{})
	release := make(chan struct{})
	var slowOnce sync.Once
	var clients atomic.Int32
	factory := func(conjurapi.Config, ...conjurapi.Telemetry) (ConjurClient, error) {
		// The second client built, i.e. the first request after the initialization,
		// is slow.
		if clients.Add(1) == 2 {
			return &slowClient{mockConjurClient: &mockConjurClient{}, entered: slowEntered, release: release, once: &slowOnce}, nil
		}
		return &mockConjurClient{}, nil
	}
	auth := &fakeK8sAuthenticator{}
	p := newK8sTestProvider(t, auth, factory, 5*time.Millisecond, fastBackOff(time.Second))
	requireGetValue(t, p)

	slowDone := make(chan error, 1)
	go func() {
		_, err := p.GetValue("db/password")
		slowDone <- err
	}()
	waitFor(t, slowEntered, "the slow request")

	// Refreshes complete while the slow request is in flight.
	before := auth.calls.Load()
	deadline := time.Now().Add(waitTimeout)
	for auth.calls.Load() < before+2 {
		if time.Now().After(deadline) {
			t.Fatal("no refresh completed while a request was in flight")
		}
		time.Sleep(time.Millisecond)
	}

	// Other requests are served meanwhile.
	value, err := getValueWithin(t, p)
	require.NoError(t, err)
	assert.Equal(t, []byte("s3cr3t"), value)

	select {
	case <-slowDone:
		t.Fatal("the slow request returned before it was released")
	default:
	}
	close(release)
	require.NoError(t, <-slowDone)
	require.NoError(t, p.Close())
}

// slowClient blocks RetrieveSecret until release is closed.
type slowClient struct {
	*mockConjurClient
	entered chan struct{}
	release chan struct{}
	once    *sync.Once
}

func (c *slowClient) RetrieveSecret(variableID string) ([]byte, error) {
	c.once.Do(func() { close(c.entered) })
	<-c.release
	return c.mockConjurClient.RetrieveSecret(variableID)
}
