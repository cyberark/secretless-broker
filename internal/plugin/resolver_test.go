package plugin

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"

	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	"github.com/cyberark/secretless-broker/internal/providers"
	config_v2 "github.com/cyberark/secretless-broker/pkg/secretless/config/v2"
)

var fatalErrors []string

func newInstance() plugin_v1.Resolver {
	fatalErrors = []string{}
	logFatalf := func(format string, args ...interface{}) {
		fatalErrors = append(fatalErrors, fmt.Sprintf(format, args...))
		panic(fmt.Errorf(format, args...))
	}

	return NewResolver(providers.ProviderFactories, nil, logFatalf)
}

func Test_Resolver(t *testing.T) {
	t.Run("Exits if credential resolution array is empty", func(t *testing.T) {
		resolver := newInstance()
		credentials := make([]*config_v2.Credential, 0)
		resolveVarFunc := func() { resolver.Resolve(credentials) }

		assert.Panics(t, resolveVarFunc)
		assert.Len(t, fatalErrors, 1)
	})

	t.Run("Exits if even single provider cannot be found", func(t *testing.T) {
		resolver := newInstance()
		credentials := []*config_v2.Credential{
			{Name: "foo", From: "env", Get: "bar"},
			{Name: "foo", From: "nope-not-found", Get: "bar"},
			{Name: "baz", From: "also-not-found", Get: "bar"},
		}
		resolveVarFunc := func() { resolver.Resolve(credentials) }

		assert.Panics(t, resolveVarFunc)
		assert.Len(t, fatalErrors, 1)
	})

	t.Run("Returns an error if credential can't be resolved", func(t *testing.T) {
		resolver := newInstance()
		credentials := []*config_v2.Credential{
			{Name: "path", From: "env", Get: "PATH"},
			{Name: "foo", From: "env", Get: "something-not-in-env"},
			{Name: "bar", From: "env", Get: "something-also-not-in-env"},
			{Name: "baz", From: "file", Get: "something-not-on-file"},
		}
		credentialValues, err := resolver.Resolve(credentials)

		assert.Len(t, credentialValues, 0)
		assert.Error(t, err)
		assert.EqualError(t, err, "ERROR: Resolving credentials from provider 'env' failed: "+
			"env cannot find environment variable 'something-also-not-in-env', "+
			"env cannot find environment variable 'something-not-in-env'\n"+
			"ERROR: Resolving credentials from provider 'file' failed: "+
			"open something-not-on-file: no such file or directory")
	})

	t.Run("Can resolve credential", func(t *testing.T) {
		resolver := newInstance()
		credentials := []*config_v2.Credential{
			{Name: "foo", From: "env", Get: "PATH"},
			{Name: "bar", From: "literal", Get: "bar"},
		}
		values, err := resolver.Resolve(credentials)

		assert.NoError(t, err)
		assert.Len(t, values, 2)
		assert.Equal(t, os.Getenv("PATH"), string(values["foo"]))
		assert.Equal(t, "bar", string(values["bar"]))
	})
}

// TestResolverConcurrentProvider verifies that Resolver.Provider() serialises
// concurrent first-calls correctly: only one ProviderFactory invocation occurs
// even when many goroutines race to construct the provider simultaneously, and
// all callers receive the same non-nil instance with no data-race.
//
// Run with: go test -race -count=3 ./internal/plugin/... -run TestResolverConcurrentProvider
func TestResolverConcurrentProvider(t *testing.T) {
	const providerName = "concurrent-test-provider"
	const goroutines = 8

	// factoryCallCount is incremented atomically on each ProviderFactory
	// invocation.  Correct serialisation means it must equal 1 after all
	// goroutines have obtained their provider.
	var factoryCallCount int64

	var constructedProvider plugin_v1.Provider

	factory := func(opts plugin_v1.ProviderOptions) (plugin_v1.Provider, error) {
		atomic.AddInt64(&factoryCallCount, 1)
		p := &struct {
			plugin_v1.Provider
		}{}
		constructedProvider = p
		return p, nil
	}

	logFatalf := func(format string, args ...interface{}) {
		t.Fatalf(format, args...)
	}

	factories := map[string]func(plugin_v1.ProviderOptions) (plugin_v1.Provider, error){
		providerName: factory,
	}
	resolver := NewResolver(factories, nil, logFatalf)

	// startGate is used to make all goroutines call Provider() as
	// simultaneously as possible, maximising the chance of a race.
	var startGate sync.WaitGroup
	startGate.Add(1)

	var wg sync.WaitGroup
	results := make([]plugin_v1.Provider, goroutines)
	errs := make([]error, goroutines)

	for i := 0; i < goroutines; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			startGate.Wait() // block until all goroutines are ready
			results[i], errs[i] = resolver.Provider(providerName)
		}()
	}

	startGate.Done() // release all goroutines at once
	wg.Wait()

	// Exactly one factory invocation must have occurred.
	assert.EqualValues(t, 1, atomic.LoadInt64(&factoryCallCount),
		"ProviderFactory must be called exactly once regardless of concurrent callers")

	// Every goroutine must have received the same non-nil provider.
	for i, p := range results {
		assert.NoError(t, errs[i], "goroutine %d got an unexpected error", i)
		assert.NotNil(t, p, "goroutine %d got a nil provider", i)
		assert.Same(t, constructedProvider, p,
			"goroutine %d got a different provider instance", i)
	}
}
