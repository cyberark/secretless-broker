package plugin

import (
	"errors"
	"fmt"
	"io"
	"log"
	"sort"
	"strings"
	"sync"

	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
	config_v2 "github.com/cyberark/secretless-broker/pkg/secretless/config/v2"
)

// Resolver is used to instantiate providers and resolve credentials
type Resolver struct {
	EventNotifier     plugin_v1.EventNotifier
	ProviderFactories map[string]func(plugin_v1.ProviderOptions) (plugin_v1.Provider, error)
	Providers         map[string]plugin_v1.Provider
	LogFatalf         func(string, ...interface{})
	mu                sync.Mutex
}

// NewResolver instantiates providers based on the name and ProviderOptions
func NewResolver(
	providerFactories map[string]func(plugin_v1.ProviderOptions) (plugin_v1.Provider, error),
	eventNotifier plugin_v1.EventNotifier,
	LogFatalFunc func(string, ...interface{}),
) plugin_v1.Resolver {

	if LogFatalFunc == nil {
		LogFatalFunc = log.Fatalf
	}

	return &Resolver{
		EventNotifier:     eventNotifier,
		LogFatalf:         LogFatalFunc,
		ProviderFactories: providerFactories,
		Providers:         make(map[string]plugin_v1.Provider),
	}
}

// Provider finds or creates a named provider.
func (resolver *Resolver) Provider(name string) (provider plugin_v1.Provider, err error) {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()

	if provider = resolver.Providers[name]; provider != nil {
		return
	}

	// If we don't know what this provider is, it's a critical error
	if _, ok := resolver.ProviderFactories[name]; !ok {
		resolver.LogFatalf("ERROR: Provider '%s' cannot be found", name)
	}

	providerOptions := plugin_v1.ProviderOptions{
		Name: name,
	}

	providerFactory := resolver.ProviderFactories[name]

	log.Printf("Instantiating provider '%s'", name)
	provider, err = providerFactory(providerOptions)
	if err != nil {
		return nil, err
	}

	resolver.Providers[name] = provider

	return
}

// Close closes every instantiated provider that implements io.Closer, e.g. to
// stop its background goroutines on shutdown or configuration reload. A
// provider that fails to close doesn't keep the others from being closed; all
// the errors are returned, joined.
func (resolver *Resolver) Close() error {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()

	var closeErrs []error
	for name, provider := range resolver.Providers {
		closer, ok := provider.(io.Closer)
		if !ok {
			continue
		}
		if err := closer.Close(); err != nil {
			closeErrs = append(closeErrs, fmt.Errorf("closing provider '%s': %w", name, err))
		}
	}
	// Sorted, as map iteration order is random.
	sortErrorsByMessage(closeErrs)
	return errors.Join(closeErrs...)
}

// providerError aggregates the errors produced while resolving credentials
// from a single provider. The message is built lazily so that fields mutated
// after Resolve returns (e.g. CredentialFetchError.ServiceName, injected by
// the proxy service) are reflected in the text. Unwrap() []error keeps typed
// errors such as *CredentialFetchError reachable via errors.As.
//
// errs is sorted by message on construction (see newProviderError), so both
// the message and the order in which errors.As finds matches are deterministic.
type providerError struct {
	providerName string
	errs         []error
}

// newProviderError sorts errs by message, as they are collected from a map
// whose iteration order is random.
func newProviderError(providerName string, errs []error) *providerError {
	sortErrorsByMessage(errs)
	return &providerError{providerName: providerName, errs: errs}
}

func (e *providerError) Error() string {
	errStrings := make([]string, len(e.errs))
	for i, err := range e.errs {
		errStrings[i] = err.Error()
	}

	return fmt.Sprintf(
		"ERROR: Resolving credentials from provider '%s' failed: %v",
		e.providerName,
		strings.Join(errStrings, ", "),
	)
}

func (e *providerError) Unwrap() []error {
	return e.errs
}

func (resolver *Resolver) resolveForProvider(
	providerID string,
	credentials []*config_v2.Credential,
) (plugin_v1.Provider, map[string]plugin_v1.ProviderResponse, error) {
	provider, err := resolver.Provider(providerID)
	if err != nil {
		resolver.LogFatalf("ERROR: Provider '%s' could not be used! %v", providerID, err)
	}

	// Create secretIds slice and credentialBySecretId map
	secretIds := make([]string, len(credentials))
	for idx, cred := range credentials {
		secretIds[idx] = cred.Get
	}

	// Resolves all credentials for current provider
	var providerErrs []error
	providerResponses, err := provider.GetValues(secretIds...)
	if err = normalizeProviderError(err); err != nil {
		providerErrs = append(providerErrs, err)
	}

	// Collect errors from provider responses
	for _, providerResponse := range providerResponses {
		if err := normalizeProviderError(providerResponse.Error); err != nil {
			providerErrs = append(providerErrs, err)
		}
	}
	if len(providerErrs) > 0 {
		return nil, nil, newProviderError(provider.GetName(), providerErrs)
	}

	return provider, providerResponses, nil
}

// normalizeProviderError returns nil for a typed-nil *CredentialFetchError,
// which compares non-nil as an error but panics on Error(). It typically comes
// from a provider helper that returns *CredentialFetchError and `return nil` on
// success, so it is treated as no error.
//
// Any other *CredentialFetchError is copied, so each Resolve call owns its
// errors. Providers are cached and shared across services and connections,
// and proxyservice.credsRetriever sets ServiceName in place: a shared
// instance would race and carry one service's name into another.
func normalizeProviderError(err error) error {
	if cfe, ok := err.(*providererrors.CredentialFetchError); ok {
		if cfe == nil {
			return nil
		}
		cfeCopy := *cfe
		return &cfeCopy
	}
	return err
}

// Resolve accepts n list of Providers and a list of Credentials and
// attempts to obtain the value of each Credential from the appropriate Provider.
//
// Errors are combined with errors.Join rather than flattened to strings, so
// typed errors returned by providers (e.g. *CredentialFetchError) remain
// reachable by callers via errors.As.
func (resolver *Resolver) Resolve(credentials []*config_v2.Credential) (map[string][]byte, error) {
	if len(credentials) == 0 {
		resolver.LogFatalf("ERROR! Credentials not defined in Resolve call!")
	}

	result := make(map[string][]byte)
	providerErrs := make([]error, 0, len(credentials))

	// Group credentials by provider
	credentialsByProvider := groupCredentialsByProvider(credentials)

	// Resolve credentials by provider
	for providerID, credentialsForProvider := range credentialsByProvider {
		provider, providerResponses, err := resolver.resolveForProvider(
			providerID,
			credentialsForProvider,
		)
		if err != nil {
			log.Println(err)

			providerErrs = append(providerErrs, err)
			continue
		}

		// Set provider responses on result map before returning
		for _, credential := range credentialsForProvider {
			credentialName := credential.Name
			secretValue := providerResponses[credential.Get].Value

			result[credentialName] = secretValue

			if resolver.EventNotifier != nil {
				resolver.EventNotifier.ResolveCredential(
					provider,
					credentialName,
					secretValue,
				)
			}
		}
	}

	// Sort by message to provide deterministic output, as map iteration order
	// is random. The messages embed the provider name, so this orders by provider.
	sortErrorsByMessage(providerErrs)

	return result, errors.Join(providerErrs...)
}

// sortErrorsByMessage sorts errs in place by their Error() text.
func sortErrorsByMessage(errs []error) {
	sort.SliceStable(errs, func(i, j int) bool {
		return errs[i].Error() < errs[j].Error()
	})
}

func groupCredentialsByProvider(
	credentials []*config_v2.Credential,
) map[string][]*config_v2.Credential {
	credentialsByProvider := make(map[string][]*config_v2.Credential)
	for _, credential := range credentials {
		credentialsByProvider[credential.From] = append(
			credentialsByProvider[credential.From],
			credential,
		)
	}

	return credentialsByProvider
}
