package plugin

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	"github.com/cyberark/secretless-broker/internal/providers"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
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

// fakeProvider returns a canned ProviderResponse for every requested id, or
// fails the id with the error mapped to it in errs, if any. GetValues itself
// returns getValuesErr.
type fakeProvider struct {
	name         string
	response     plugin_v1.ProviderResponse
	errs         map[string]error
	getValuesErr error
}

func (p *fakeProvider) GetName() string { return p.name }

func (p *fakeProvider) GetValues(ids ...string) (map[string]plugin_v1.ProviderResponse, error) {
	responses := make(map[string]plugin_v1.ProviderResponse, len(ids))
	for _, id := range ids {
		if err, ok := p.errs[id]; ok {
			responses[id] = plugin_v1.ProviderResponse{Error: err}
			continue
		}
		responses[id] = p.response
	}
	return responses, p.getValuesErr
}

func newFakeResolver(providerList ...*fakeProvider) plugin_v1.Resolver {
	factories := make(map[string]func(plugin_v1.ProviderOptions) (plugin_v1.Provider, error))
	for _, p := range providerList {
		factories[p.name] = func(plugin_v1.ProviderOptions) (plugin_v1.Provider, error) {
			return p, nil
		}
	}
	return NewResolver(factories, nil, func(format string, args ...interface{}) {
		panic(fmt.Errorf(format, args...))
	})
}

func TestResolver_CredentialFetchError(t *testing.T) {
	t.Run("preserves *CredentialFetchError as a typed value", func(t *testing.T) {
		cfe := &providererrors.CredentialFetchError{
			Code:     providererrors.ErrRetrieveFailed,
			Provider: "conjur",
			Message:  "variable 'db/password' could not be retrieved",
		}
		resolver := newFakeResolver(&fakeProvider{
			name:     "conjur",
			response: plugin_v1.ProviderResponse{Error: cfe},
		})

		values, err := resolver.Resolve([]*config_v2.Credential{
			{Name: "password", From: "conjur", Get: "db/password"},
		})

		assert.Empty(t, values)
		var got *providererrors.CredentialFetchError
		require.True(t, errors.As(err, &got), "errors.As should locate *CredentialFetchError")
		assert.NotSame(t, cfe, got, "the Resolver should return a copy")
		assert.Equal(t, *cfe, *got)
		assert.Equal(t, providererrors.ErrRetrieveFailed, got.Code)
		assert.Equal(t, "conjur", got.Provider)
		assert.Contains(t, err.Error(),
			"ERROR: Resolving credentials from provider 'conjur' failed: ")
		assert.Contains(t, err.Error(), cfe.Error())
	})

	t.Run("each *CredentialFetchError stays reachable across providers", func(t *testing.T) {
		conjurErr := &providererrors.CredentialFetchError{
			Code: providererrors.ErrAuthFailed, Provider: "conjur", Message: "auth failed",
		}
		keychainErr := &providererrors.CredentialFetchError{
			Code: providererrors.ErrCredentialMissing, Provider: "keychain", Message: "missing",
		}
		resolver := newFakeResolver(
			&fakeProvider{name: "conjur", response: plugin_v1.ProviderResponse{Error: conjurErr}},
			&fakeProvider{name: "keychain", response: plugin_v1.ProviderResponse{Error: keychainErr}},
		)

		_, err := resolver.Resolve([]*config_v2.Credential{
			{Name: "a", From: "conjur", Get: "a"},
			{Name: "b", From: "keychain", Get: "b"},
		})

		require.Error(t, err)
		assert.ElementsMatch(t,
			[]providererrors.CredentialFetchError{*conjurErr, *keychainErr},
			credentialFetchErrors(err))
	})

	t.Run("message is deterministic regardless of map iteration order", func(t *testing.T) {
		resolver := newFakeResolver(
			&fakeProvider{name: "b-provider", response: plugin_v1.ProviderResponse{Error: errors.New("b failed")}},
			&fakeProvider{name: "a-provider", response: plugin_v1.ProviderResponse{Error: errors.New("a failed")}},
		)
		credentials := []*config_v2.Credential{
			{Name: "b", From: "b-provider", Get: "b"},
			{Name: "a", From: "a-provider", Get: "a"},
		}
		expected := "ERROR: Resolving credentials from provider 'a-provider' failed: a failed\n" +
			"ERROR: Resolving credentials from provider 'b-provider' failed: b failed"

		for i := 0; i < 20; i++ {
			_, err := resolver.Resolve(credentials)
			assert.EqualError(t, err, expected)
		}
	})

	t.Run("errors.As finds the same error first regardless of map iteration order", func(t *testing.T) {
		// One provider, two failures with different codes. Callers such as the
		// HTTP connector map the first match to a status code, so it must be stable.
		authErr := &providererrors.CredentialFetchError{
			Code: providererrors.ErrAuthFailed, Provider: "conjur", Message: "a",
		}
		missingErr := &providererrors.CredentialFetchError{
			Code: providererrors.ErrCredentialMissing, Provider: "conjur", Message: "b",
		}
		resolver := newFakeResolver(&fakeProvider{
			name: "conjur",
			errs: map[string]error{"b": missingErr, "a": authErr},
		})
		credentials := []*config_v2.Credential{
			{Name: "b", From: "conjur", Get: "b"},
			{Name: "a", From: "conjur", Get: "a"},
		}

		for i := 0; i < 50; i++ {
			_, err := resolver.Resolve(credentials)
			var got *providererrors.CredentialFetchError
			require.True(t, errors.As(err, &got))
			assert.Equal(t, *authErr, *got)
		}
	})

	t.Run("treats a typed-nil *CredentialFetchError as no error", func(t *testing.T) {
		// A provider helper that returns *CredentialFetchError and `return nil`
		// on success yields a non-nil error interface holding a nil pointer.
		// Calling Error() on it panics, so the Resolver must drop it.
		var typedNil *providererrors.CredentialFetchError
		credentials := []*config_v2.Credential{
			{Name: "a", From: "conjur", Get: "a"},
			{Name: "b", From: "conjur", Get: "b"},
		}

		for name, provider := range map[string]*fakeProvider{
			"single response": {
				name:     "conjur",
				response: plugin_v1.ProviderResponse{Value: []byte("ok")},
				errs:     map[string]error{"a": typedNil},
			},
			// Two errors exercise the sort, which calls Error() on each.
			"multiple responses": {
				name: "conjur",
				errs: map[string]error{"a": typedNil, "b": typedNil},
			},
			"GetValues error": {
				name:         "conjur",
				response:     plugin_v1.ProviderResponse{Value: []byte("ok")},
				getValuesErr: typedNil,
			},
		} {
			t.Run(name, func(t *testing.T) {
				resolver := newFakeResolver(provider)

				var values map[string][]byte
				var err error
				require.NotPanics(t, func() {
					values, err = resolver.Resolve(credentials)
				})
				assert.NoError(t, err)
				assert.Contains(t, values, "a")
				assert.Contains(t, values, "b")
			})
		}
	})

	t.Run("returns a fresh copy of a shared *CredentialFetchError", func(t *testing.T) {
		// Providers are cached across services, and a provider may return the
		// same instance on every call (e.g. a stored init error).
		shared := &providererrors.CredentialFetchError{
			Code: providererrors.ErrAuthFailed, Provider: "conjur", Message: "auth failed",
		}
		resolver := newFakeResolver(&fakeProvider{
			name:     "conjur",
			response: plugin_v1.ProviderResponse{Error: shared},
		})
		credentials := []*config_v2.Credential{{Name: "a", From: "conjur", Get: "a"}}

		_, err1 := resolver.Resolve(credentials)
		_, err2 := resolver.Resolve(credentials)

		var got1, got2 *providererrors.CredentialFetchError
		require.True(t, errors.As(err1, &got1))
		require.True(t, errors.As(err2, &got2))
		assert.NotSame(t, shared, got1)
		assert.NotSame(t, got1, got2)
		got1.ServiceName = "service-a"
		assert.Empty(t, shared.ServiceName)
		assert.Empty(t, got2.ServiceName)
	})
}

// credentialFetchErrors returns, by value, every *CredentialFetchError in
// err's tree.
func credentialFetchErrors(err error) []providererrors.CredentialFetchError {
	switch e := err.(type) {
	case *providererrors.CredentialFetchError:
		return []providererrors.CredentialFetchError{*e}
	case interface{ Unwrap() []error }:
		var all []providererrors.CredentialFetchError
		for _, inner := range e.Unwrap() {
			all = append(all, credentialFetchErrors(inner)...)
		}
		return all
	case interface{ Unwrap() error }:
		return credentialFetchErrors(e.Unwrap())
	}
	return nil
}

// closingProvider is a provider that records being closed and fails to close
// with closeErr.
type closingProvider struct {
	fakeProvider
	closed   int
	closeErr error
}

func (p *closingProvider) Close() error {
	p.closed++
	return p.closeErr
}

func TestResolver_Close(t *testing.T) {
	t.Run("closes only the providers that implement io.Closer", func(t *testing.T) {
		closer := &closingProvider{fakeProvider: fakeProvider{name: "closer"}}
		plain := &fakeProvider{name: "plain"}
		resolver := &Resolver{Providers: map[string]plugin_v1.Provider{
			"closer": closer,
			"plain":  plain,
		}}

		require.NoError(t, resolver.Close())
		assert.Equal(t, 1, closer.closed)
	})

	t.Run("closes every provider and returns all the errors", func(t *testing.T) {
		errA, errB := errors.New("a did not stop"), errors.New("b did not stop")
		failingA := &closingProvider{fakeProvider: fakeProvider{name: "a"}, closeErr: errA}
		failingB := &closingProvider{fakeProvider: fakeProvider{name: "b"}, closeErr: errB}
		ok := &closingProvider{fakeProvider: fakeProvider{name: "ok"}}
		resolver := &Resolver{Providers: map[string]plugin_v1.Provider{
			"a":  failingA,
			"b":  failingB,
			"ok": ok,
		}}

		err := resolver.Close()

		require.Error(t, err)
		assert.ErrorIs(t, err, errA)
		assert.ErrorIs(t, err, errB)
		assert.Equal(t, "closing provider 'a': a did not stop\nclosing provider 'b': b did not stop", err.Error())
		assert.Equal(t, 1, failingA.closed)
		assert.Equal(t, 1, failingB.closed)
		assert.Equal(t, 1, ok.closed)
	})

	t.Run("closes the providers it instantiated", func(t *testing.T) {
		closer := &closingProvider{fakeProvider: fakeProvider{name: "closer"}}
		resolver := NewResolver(map[string]func(plugin_v1.ProviderOptions) (plugin_v1.Provider, error){
			"closer": func(plugin_v1.ProviderOptions) (plugin_v1.Provider, error) { return closer, nil },
		}, nil, nil)
		_, err := resolver.Provider("closer")
		require.NoError(t, err)

		require.NoError(t, resolver.(io.Closer).Close())
		assert.Equal(t, 1, closer.closed)
	})

	t.Run("no providers", func(t *testing.T) {
		assert.NoError(t, (&Resolver{Providers: map[string]plugin_v1.Provider{}}).Close())
	})
}
