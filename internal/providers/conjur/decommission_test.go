package conjur

import (
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/cyberark/secretless-broker/internal/plugin"
	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
)

// statelessProvider stands in for providers such as keychain.Provider: it holds
// no goroutine and does not implement io.Closer.
type statelessProvider struct{ name string }

func (s *statelessProvider) GetName() string { return s.name }

func (s *statelessProvider) GetValues(ids ...string) (map[string]plugin_v1.ProviderResponse, error) {
	values := make(map[string]plugin_v1.ProviderResponse, len(ids))
	for _, id := range ids {
		values[id] = plugin_v1.ProviderResponse{Value: []byte("stateless")}
	}
	return values, nil
}

// CNJR-15662: decommissioning the Provider Engine (what proxyServices.Stop does
// on a SIGUSR1 reload or on shutdown) closes the resolver, which stops the K8s
// token refresh goroutine and leaves providers that are not an io.Closer alone.
func TestProviderEngineDecommission(t *testing.T) {
	// setup registers a K8s provider and a stateless one in a real resolver,
	// and starts the K8s refresh loop.
	setup := func(t *testing.T) (io.Closer, *k8sTestProvider, *statelessProvider) {
		t.Helper()
		k8s := newK8sTestProvider(t, &fakeK8sAuthenticator{}, (&mockClientFactory{}).newClient, time.Hour, fastBackOff(time.Second))
		stateless := &statelessProvider{name: "stateless"}
		resolver := plugin.NewResolver(
			map[string]func(plugin_v1.ProviderOptions) (plugin_v1.Provider, error){
				"conjur":    func(plugin_v1.ProviderOptions) (plugin_v1.Provider, error) { return k8s, nil },
				"stateless": func(plugin_v1.ProviderOptions) (plugin_v1.Provider, error) { return stateless, nil },
			},
			nil,
			func(format string, args ...interface{}) { t.Fatalf(format, args...) },
		)

		for _, name := range []string{"conjur", "stateless"} {
			_, err := resolver.Provider(name)
			require.NoError(t, err)
		}
		requireGetValue(t, k8s)
		require.NotNil(t, k8s.loopDoneChan(), "the token refresh loop must be running")
		requireLoopRunning(t, k8s)

		_, isCloser := plugin_v1.Provider(stateless).(io.Closer)
		require.False(t, isCloser, "the stub must not implement io.Closer")

		// As proxyServices.Stop does.
		closer, ok := resolver.(io.Closer)
		require.True(t, ok, "the resolver must implement io.Closer")
		return closer, k8s, stateless
	}

	closeResolver := func(t *testing.T, closer io.Closer) error {
		t.Helper()
		result := make(chan error, 1)
		start := time.Now()
		go func() { result <- closer.Close() }()
		select {
		case err := <-result:
			assert.Less(t, time.Since(start), closeBound, "Close must return within %s", closeBound)
			return err
		case <-time.After(closeBound + time.Second):
			t.Fatalf("Resolver.Close did not return within %s", closeBound)
			return nil
		}
	}

	t.Run("stops the K8s token refresh goroutine", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		closer, k8s, _ := setup(t)

		require.NoError(t, closeResolver(t, closer))
		requireLoopStopped(t, k8s)
	})

	t.Run("leaves a provider that is not an io.Closer unaffected", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		closer, _, stateless := setup(t)

		require.NoError(t, closeResolver(t, closer))

		values, err := stateless.GetValues("x")
		require.NoError(t, err)
		assert.Equal(t, []byte("stateless"), values["x"].Value)
	})

	t.Run("a repeated decommission is safe", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		closer, k8s, _ := setup(t)

		require.NoError(t, closeResolver(t, closer))
		require.NoError(t, closeResolver(t, closer))
		requireLoopStopped(t, k8s)
	})
}

// requireLoopRunning requires that the token refresh loop has not returned.
func requireLoopRunning(t *testing.T, p *k8sTestProvider) {
	t.Helper()
	select {
	case <-p.loopDoneChan():
		t.Fatal("the token refresh loop stopped before the decommission")
	default:
	}
}
