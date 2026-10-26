package conjur

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff"
	"github.com/cyberark/conjur-api-go/conjurapi"
	"github.com/cyberark/conjur-api-go/conjurapi/authn"
	"github.com/cyberark/conjur-authn-k8s-client/pkg/authenticator"
	authnConfig "github.com/cyberark/conjur-authn-k8s-client/pkg/authenticator/config"
	sbversion "github.com/cyberark/secretless-broker/pkg/secretless"

	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
)

var telemetryData = conjurapi.NewTelemetry("Secretless Broker", "idira-secretsmanager", sbversion.FullVersionName, "Idira", "")

const authenticatorTokenFile = "/run/conjur/access-token"

var supportedAuthentications = []string{"authn-k8s", "authn-jwt"}

// authnMode identifies how the provider authenticates to Conjur. It is
// selected once, by ProviderFactory, from environment variables.
type authnMode string

const (
	// authnModeAPIKey (P1) is selected when CONJUR_AUTHN_LOGIN and
	// CONJUR_AUTHN_API_KEY are both set.
	authnModeAPIKey authnMode = "api-key"
	// authnModeTokenFile (P2) is selected when CONJUR_AUTHN_TOKEN_FILE is set.
	authnModeTokenFile authnMode = "token-file"
	// authnModeK8s (P3) is selected when CONJUR_AUTHN_URL points at an
	// authn-k8s or authn-jwt endpoint.
	authnModeK8s authnMode = "k8s-in-process"
	// authnModeEnvironment (P4) is the fallback when none of the above is set.
	authnModeEnvironment authnMode = "environment"
)

// ConjurClient is the subset of *conjurapi.Client used by the provider.
type ConjurClient interface {
	RetrieveSecret(variableID string) ([]byte, error)
	RefreshToken() error
	Authenticate(loginPair authn.LoginPair) ([]byte, error)
}

// ClientFactory constructs the ConjurClient used in every mode except the
// K8s in-process mode.
type ClientFactory func(conjurapi.Config, ...conjurapi.Telemetry) (ConjurClient, error)

// StorageModeSetter sets the conjurapi package-level default credential
// storage mode.
type StorageModeSetter func(conjurapi.CredentialStorageMode)

// Provider provides data values from the Conjur vault.
type Provider struct {
	// Data related to Provider config
	AuthenticationMutex *sync.Mutex
	Authenticator       authenticator.Authenticator
	AuthenticatorConfig authnConfig.Configuration
	Config              conjurapi.Config
	Conjur              ConjurClient
	Version             string
	Name                string

	// Credentials for API-key based auth
	APIKey   string
	Username string

	// Authn URL for K8s-authenticator based auth
	AuthnURL string

	mode              authnMode
	tokenFile         string
	clientFactory     ClientFactory
	storageModeSetter StorageModeSetter

	// initMu serializes the construction of Conjur on first use.
	initMu sync.Mutex
	// initErr and initFailedAt record the last failed construction of Conjur.
	initErr      error
	initFailedAt time.Time
}

// newClient is the default ClientFactory. It uses the constructor of the
// selected mode rather than NewClientFromEnvironment for every mode, because
// NewClientFromEnvironment prefers other authentication settings (e.g. a token
// file) over the API key.
func (p *Provider) newClient(config conjurapi.Config, telemetry ...conjurapi.Telemetry) (ConjurClient, error) {
	var client *conjurapi.Client
	var err error

	switch p.mode {
	case authnModeAPIKey:
		client, err = conjurapi.NewClientFromKey(config, authn.LoginPair{Login: p.Username, APIKey: p.APIKey}, telemetry...)
	case authnModeTokenFile:
		client, err = conjurapi.NewClientFromTokenFile(config, p.tokenFile, telemetry...)
	default:
		client, err = conjurapi.NewClientFromEnvironment(config, telemetry...)
	}
	if err != nil {
		// Returning client here would wrap a nil *conjurapi.Client in a
		// non-nil ConjurClient.
		return nil, err
	}
	return client, nil
}

// ProviderFactory constructs a Conjur Provider. The API client is configured from
// environment variables.
// To authenticate with Conjur, you can provide Secretless with:
//   - A Conjur username and API key
//   - A path to a file where a Conjur access token is stored
//   - Config info to use the Conjur k8s authenticator client to retrieve an access token
//     from Conjur (i.e. Conjur version, account, authn url, username, and SSL cert)
//   - None of the above, in which case the client is constructed from the
//     environment and any stored credentials
//
// The mode is selected in the order above. The Conjur configuration is loaded
// and the client constructed on the first GetValue call, so no network calls and
// no credential storage reads are made here.
func ProviderFactory(options plugin_v1.ProviderOptions) (plugin_v1.Provider, error) {
	provider, err := newProvider(options, nil, conjurapi.WithDefaultCredentialStorageMode)
	if err != nil {
		return nil, err
	}
	return provider, nil
}

// newProvider constructs a Provider. A nil clientFactory selects the default,
// Provider.newClient.
func newProvider(
	options plugin_v1.ProviderOptions,
	clientFactory ClientFactory,
	storageModeSetter StorageModeSetter,
) (*Provider, error) {
	var err error

	version := os.Getenv("CONJUR_VERSION")
	if len(version) == 0 {
		version = "5"
	}

	provider := &Provider{
		Name:                options.Name,
		Username:            os.Getenv("CONJUR_AUTHN_LOGIN"),
		APIKey:              os.Getenv("CONJUR_AUTHN_API_KEY"),
		AuthnURL:            os.Getenv("CONJUR_AUTHN_URL"),
		AuthenticationMutex: &sync.Mutex{},
		Version:             version,
		tokenFile:           os.Getenv("CONJUR_AUTHN_TOKEN_FILE"),
		clientFactory:       clientFactory,
		storageModeSetter:   storageModeSetter,
	}
	if provider.clientFactory == nil {
		provider.clientFactory = provider.newClient
	}
	provider.mode = selectAuthnMode(
		provider.Username,
		provider.APIKey,
		provider.tokenFile,
		provider.AuthnURL,
	)

	switch provider.mode {
	case authnModeAPIKey:
		log.Printf("Info: Conjur provider using API key-based authentication")
	case authnModeTokenFile:
		log.Printf("Info: Conjur provider using access token-based authentication")
	case authnModeK8s:
		log.Printf("Info: Conjur provider doing auhtentication to conjur to endpoint %s", provider.AuthnURL)

		// Load the authenticator config from the environment. This only
		// validates the environment; logging in to Conjur happens on first use.
		if provider.AuthenticatorConfig, err = authnConfig.NewConfigFromEnv(); err != nil {
			return nil, err
		}
	case authnModeEnvironment:
		log.Printf("Info: Conjur provider using environment-based authentication, " +
			"including credentials stored by `conjur login`")
	}

	return provider, nil
}

// selectAuthnMode returns the authentication mode of the highest-priority
// signal present: API key, token file, K8s authenticator URL, then the
// environment fallback.
func selectAuthnMode(username, apiKey, tokenFile, authnURL string) authnMode {
	switch {
	case username != "" && apiKey != "":
		if urlSupported(authnURL) {
			log.Printf(
				"WARN: Conjur provider found conflicting authentication settings: "+
					"CONJUR_AUTHN_LOGIN/CONJUR_AUTHN_API_KEY and CONJUR_AUTHN_URL are both set; "+
					"using '%s' authentication mode and ignoring CONJUR_AUTHN_URL",
				authnModeAPIKey,
			)
		}
		return authnModeAPIKey
	case tokenFile != "":
		return authnModeTokenFile
	case urlSupported(authnURL):
		return authnModeK8s
	default:
		if authnURL != "" {
			log.Printf(
				"WARN: Conjur provider ignoring CONJUR_AUTHN_URL '%s': it must point at an "+
					"authn-k8s or authn-jwt endpoint; using '%s' authentication mode",
				authnURL, authnModeEnvironment,
			)
		}
		return authnModeEnvironment
	}
}

// GetName returns the name of the provider
func (p *Provider) GetName() string {
	return p.Name
}

// GetValues takes in variable ids and returns their resolved values. This method is
// needed to the Provider interface
func (p *Provider) GetValues(ids ...string) (map[string]plugin_v1.ProviderResponse, error) {
	return plugin_v1.GetValues(p, ids...)
}

// GetValue obtains a value by ID. The recognized IDs are:
//   - "accessToken"
//   - Any Conjur variable ID
func (p *Provider) GetValue(id string) ([]byte, error) {
	if id == "accessToken" {
		if p.Username != "" && p.APIKey != "" {
			session, err := p.conjurClient()
			if err != nil {
				return nil, err
			}
			// TODO: Use a cached access token from the client, once it's exposed
			token, err := session.client.Authenticate(authn.LoginPair{
				Login:  p.Username,
				APIKey: p.APIKey,
			})
			if err != nil {
				log.Printf("WARN: Conjur provider could not authenticate '%s': %s", p.Username, err)
				return nil, newAuthenticateError(p.Username, session.config.ApplianceURL, err)
			}
			return token, nil
		}
		return nil, newAccessTokenUnsupportedError()
	}

	session, err := p.conjurClient()
	if err != nil {
		return nil, err
	}

	tokens := strings.SplitN(id, ":", 3)
	switch len(tokens) {
	case 1:
		tokens = []string{session.config.Account, "variable", tokens[0]}
	case 2:
		tokens = []string{session.config.Account, tokens[0], tokens[1]}
	}

	variableID := strings.Join(tokens, ":")
	secret, err := session.client.RetrieveSecret(variableID)
	if err == nil {
		return secret, nil
	}
	if usesStoredSession(session.config) && (isSessionRejected(err) || p.refreshRejected(session.client, err)) {
		return nil, p.rejectSession(session.client, err)
	}
	log.Printf("WARN: Conjur provider could not retrieve variable '%s': %s", variableID, err)
	return nil, newRetrieveError(variableID, session.config.ApplianceURL, p.mode, err)
}

// refreshRejected reports whether err, from retrieving a secret, is a 400 caused
// by Conjur rejecting the refresh of an expired stored session. RetrieveSecret
// refreshes the access token first and reports a failed refresh like any other
// error, and the 400 can't be told from a bad request by its status. Refreshing
// again attributes it: it fails the same way for an expired session, and
// succeeds, or fails otherwise, for a bad request. It is only done after a 400,
// so a successful request reads the stored session once.
func (p *Provider) refreshRejected(client ConjurClient, err error) bool {
	return isBadRequest(err) && isRefreshRejected(client.RefreshToken())
}

// rejectSession handles a stored session that Conjur rejected after the client
// was constructed, e.g. because it expired. The client is discarded because it
// may hold credentials read when it was constructed, e.g. a stored API key, so
// the next request reads the session stored by the next `conjur login`.
func (p *Provider) rejectSession(client ConjurClient, cause error) error {
	log.Printf("WARN: Conjur provider was rejected by Conjur: %s", cause)
	p.discardClient(client)
	return newSessionError()
}

// discardClient makes the next call to conjurClient construct a new client,
// unless client has already been replaced.
func (p *Provider) discardClient(client ConjurClient) {
	p.initMu.Lock()
	defer p.initMu.Unlock()
	if p.Conjur == client {
		p.Conjur = nil
	}
}

// conjurSession is the Conjur client and the configuration it was constructed
// with. They are read together under initMu, because a discarded client is
// replaced, and the configuration reloaded, while other requests still use them.
type conjurSession struct {
	client ConjurClient
	config conjurapi.Config
}

// conjurClient returns the Conjur client, constructing it on first use. A
// failed construction is retried by calls that start after it failed.
func (p *Provider) conjurClient() (conjurSession, error) {
	requestedAt := time.Now()
	p.initMu.Lock()
	defer p.initMu.Unlock()

	var err error
	switch {
	case p.Conjur == nil && p.initFailedAt.After(requestedAt):
		// Construction failed while this call waited for initMu. Retrying at
		// once would hold initMu for another full attempt (minutes in K8s
		// mode) while every queued request keeps waiting.
		return conjurSession{}, p.initErr
	case p.Conjur == nil:
		var client ConjurClient
		if client, err = p.newConjurClient(); err != nil {
			p.initErr, p.initFailedAt = err, time.Now()
			return conjurSession{}, err
		}
		p.Conjur = client
	case p.mode == authnModeK8s:
		// If using the Conjur Kubernetes authenticator, ensure that the
		// Conjur API is using the current access token
		client, err := conjurapi.NewClientFromTokenFile(p.Config, authenticatorTokenFile, telemetryData)
		if err != nil {
			log.Fatalf("ERROR: Could not create new Conjur provider: %s", err)
		}
		p.Conjur = client
	}

	return conjurSession{client: p.Conjur, config: p.Config}, nil
}

// newConjurClient loads the Conjur configuration and constructs the client of
// the selected mode.
func (p *Provider) newConjurClient() (ConjurClient, error) {
	if err := p.loadConfig(); err != nil {
		return nil, err
	}
	if p.mode == authnModeK8s {
		return p.newK8sClient()
	}

	client, err := p.clientFactory(p.Config, telemetryData)
	if err != nil {
		if usesStoredSession(p.Config) {
			log.Printf("WARN: Conjur provider could not create a client from the stored session: %s", err)
			return nil, newSessionError()
		}
		// Validation has passed and these constructors make no network call, so
		// a failure that isn't a stored session is a configuration problem,
		// such as an unreadable certificate.
		log.Printf("ERROR: Conjur provider could not create a client: %s", err)
		return nil, newClientConfigError()
	}
	return client, nil
}

// loadConfig loads the Conjur configuration with read-only credential storage,
// so that the provider can read credentials stored by `conjur login` but never
// stores credentials or tokens. The SDK may still try to refresh an expired
// stored session; the result is not stored. The storage mode is set before the
// configuration is loaded because LoadConfig resolves it. Credential storage is
// disabled unless a stored session is read, i.e. in the environment mode with no
// token, certificate or JWT authentication set, because the SDK creates an
// empty ~/.netrc whenever it opens file storage, read-only or not.
func (p *Provider) loadConfig() error {
	config, err := p.setStorageModeAndLoadConfig()
	if err != nil {
		log.Printf("ERROR: Conjur provider could not load configuration: %s", err)
		return newConfigError()
	}
	// The setter above only sets the SDK's default, which the environment can
	// override. The mode set here on the loaded configuration is the one the
	// client uses, so ReadOnly holds whatever CONJUR_CREDENTIAL_STORAGE_MODE
	// says. Where there is no storage to read, CredentialStorage below turns it
	// off altogether.
	config.CredentialStorageMode = conjurapi.CredentialStorageModeReadOnly
	if p.mode != authnModeEnvironment || !readsStoredCredentials(config) {
		config.CredentialStorage = conjurapi.CredentialStorageNone
	}
	// LoadConfig doesn't fail for a missing ~/.conjurrc, so an incomplete
	// configuration (e.g. no appliance URL) would otherwise fail in the
	// client constructor, which validates it, and be reported as a missing
	// session (environment mode) or as an SDK error. A copy is validated, because Validate
	// changes the configuration it is called on.
	validated := config
	if err := validated.Validate(); err != nil {
		log.Printf("ERROR: Conjur provider configuration is invalid: %s", err)
		return newClientConfigError()
	}
	p.Config = config
	return nil
}

// readsStoredCredentials reports whether, in the environment mode, the SDK
// falls back to credentials stored by `conjur login`. It mirrors
// NewClientFromEnvironment: a token, certificate or JWT authentication set in
// the environment is used instead, and never reads storage. The API key and
// token file, which the SDK checks too, select other modes. The IAM, Azure and
// GCP authenticators authenticate with the cloud identity, and the SDK only
// consults storage for a cached token, which a read-only provider can't keep.
func readsStoredCredentials(config conjurapi.Config) bool {
	switch config.AuthnType {
	case "cert", "iam", "azure", "gcp":
		return false
	}
	return os.Getenv("CONJUR_AUTHN_TOKEN") == "" &&
		config.JWTFilePath == "" &&
		os.Getenv("CONJUR_AUTHN_JWT_SERVICE_ID") == ""
}

// usesStoredSession reports whether a client built with config reads a session
// stored by `conjur login`, which is what `conjur login` can fix.
func usesStoredSession(config conjurapi.Config) bool {
	return config.CredentialStorage != conjurapi.CredentialStorageNone
}

// storageModeMu serializes setting the SDK's default credential storage mode
// and loading the configuration that reads it. The setter writes package-level
// variables that LoadConfig reads, without a lock of its own, so Providers,
// whose initMu is per Provider, must not interleave them.
var storageModeMu sync.Mutex

func (p *Provider) setStorageModeAndLoadConfig() (conjurapi.Config, error) {
	storageModeMu.Lock()
	defer storageModeMu.Unlock()
	p.storageModeSetter(conjurapi.CredentialStorageModeReadOnly)
	return conjurapi.LoadConfig()
}

// newK8sClient logs in to Conjur with the Kubernetes authenticator, creates a
// client from the resulting token file and starts the token refresh loop.
func (p *Provider) newK8sClient() (ConjurClient, error) {
	conjurAuthenticator, err := authenticator.NewAuthenticator(p.AuthenticatorConfig)
	if err != nil {
		log.Printf("ERROR: Conjur provider could not retrieve access token using the authenticator client: %s", err)
		return nil, newK8sAuthenticateError()
	}
	p.Authenticator = conjurAuthenticator

	if err = p.fetchAccessToken(); err != nil {
		log.Printf("ERROR: %s", err)
		return nil, newK8sAuthenticateError()
	}

	// Once the token file has been loaded, create a new instance of the Conjur client
	client, err := conjurapi.NewClientFromTokenFile(p.Config, authenticatorTokenFile, telemetryData)
	if err != nil {
		log.Printf("ERROR: Could not create new Conjur provider: %s", err)
		return nil, newClientConfigError()
	}

	// Started only once the client exists, so a failed construction that is
	// retried never leaves a second refresh loop running.
	go func() {
		// Sleep until token needs refresh
		time.Sleep(p.AuthenticatorConfig.GetTokenTimeout())

		// Authenticate in a loop
		err := p.fetchAccessTokenLoop()

		// On repeated errors in getting the token, we need to exit the
		// broker since the provider cannot be used.
		if err != nil {
			log.Fatal(err)
		}
	}()

	return client, nil
}

// fetchAccessToken uses the Conjur Kubernetes authenticator
// to authenticate with Conjur and retrieve a new time-limited
// access token.
// fetchAccessToken carries out retry with exponential backoff
func (p *Provider) fetchAccessToken() error {
	// Configure exponential backoff
	expBackoff := backoff.NewExponentialBackOff()
	expBackoff.InitialInterval = 2 * time.Second
	expBackoff.RandomizationFactor = 0.5
	expBackoff.Multiplier = 2
	expBackoff.MaxInterval = 15 * time.Second
	expBackoff.MaxElapsedTime = 2 * time.Minute

	// Authenticate with retries on failure with exponential backoff
	err := backoff.Retry(func() error {
		// Lock the authenticatorMutex
		p.AuthenticationMutex.Lock()
		defer p.AuthenticationMutex.Unlock()

		log.Printf("Info: Conjur provider is authenticating ...")
		if err := p.Authenticator.Authenticate(); err != nil {
			log.Printf("Info: Conjur provider received an error on authenticate: %s", err.Error())
			return err
		}

		return nil
	}, expBackoff)

	if err != nil {
		return fmt.Errorf("Error: Conjur provider unable to authenticate; backoff exhausted: %s", err.Error())
	}

	return nil
}

// fetchAccessTokenLoop runs authenticate in an infinite loop
// punctuated by by sleeps of duration TokenRefreshTimeout
func (p *Provider) fetchAccessTokenLoop() error {
	if p.Authenticator == nil {
		return errors.New("Error: Conjur Kubernetes authenticator must be instantiated before access token may be refreshed")
	}

	// Fetch the access token in a loop
	for {
		err := p.fetchAccessToken()
		if err != nil {
			return err
		}

		// sleep until token needs refresh
		time.Sleep(p.AuthenticatorConfig.GetTokenTimeout())
	}
}

func urlSupported(url string) bool {
	if url == "" {
		return false
	}

	for _, authnStrategy := range supportedAuthentications {
		if strings.Contains(url, authnStrategy) {
			return true
		}
	}

	return false
}
