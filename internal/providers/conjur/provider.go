package conjur

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff"
	"github.com/cyberark/conjur-api-go/conjurapi"
	"github.com/cyberark/conjur-api-go/conjurapi/authn"
	"github.com/cyberark/conjur-authn-k8s-client/pkg/access_token/file"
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

// authenticatorFactory constructs the Conjur Kubernetes authenticator used in
// the K8s in-process mode.
type authenticatorFactory func(authnConfig.Configuration) (authenticator.Authenticator, error)

// refreshOptions configures how the K8s in-process mode obtains and refreshes
// its access token.
type refreshOptions struct {
	// interval is the wait between successful refreshes.
	interval time.Duration
	// newBackOff returns the backoff of one round of authentication attempts.
	newBackOff func() *backoff.ExponentialBackOff
}

// defaultCloseTimeout bounds how long Close waits for the token refresh to stop.
const defaultCloseTimeout = 2 * time.Second

// newDefaultBackOff returns the backoff of one round of K8s authentication
// attempts.
func newDefaultBackOff() *backoff.ExponentialBackOff {
	expBackoff := backoff.NewExponentialBackOff()
	expBackoff.InitialInterval = 2 * time.Second
	expBackoff.RandomizationFactor = 0.5
	expBackoff.Multiplier = 2
	expBackoff.MaxInterval = 15 * time.Second
	expBackoff.MaxElapsedTime = 2 * time.Minute
	return expBackoff
}

// Provider is closed by the Provider Engine to stop the K8s token refresh.
var _ io.Closer = (*Provider)(nil)

// ConfigLoader loads the Conjur configuration from the .conjurrc file and the
// environment. It is conjurapi.LoadConfig unless a test replaces it.
type ConfigLoader func() (conjurapi.Config, error)

// Provider provides data values from the Conjur vault.
type Provider struct {
	// Data related to Provider config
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

	mode          authnMode
	tokenFile     string
	clientFactory ClientFactory
	// configLoader is nil for the default, conjurapi.LoadConfig.
	configLoader ConfigLoader

	// initMu serializes the construction of Conjur on first use.
	initMu sync.Mutex
	// initErr and initFailedAt record the last failed construction of Conjur.
	initErr      error
	initFailedAt time.Time

	// K8s in-process mode. The broker always opts in to atomic writes of the
	// token file (a temporary file renamed over it), through the default
	// authenticator factory, and there is no fallback to an in-place write.
	// Readers of the file therefore need no lock: requests are never blocked by
	// a refresh, and a refresh never waits for requests. Requests are served
	// from the cached token while a refresh is in progress or hanging. A failed
	// atomic write returns CAKC084 and is retried with backoff. The token
	// directory must be writable and support rename, and a single-file mount
	// (e.g. a subPath) of the token file is unsupported.
	k8sTokenFile     string
	newAuthenticator authenticatorFactory
	refresh          refreshOptions

	// ctx and cancel span the lifetime of the Provider in the K8s in-process
	// mode; Close cancels ctx. lifeMu guards the start of the token refresh
	// against Close, and loopDone is closed when the token refresh returns.
	ctx          context.Context
	cancel       context.CancelFunc
	lifeMu       sync.Mutex
	loopDone     chan struct{}
	closeTimeout time.Duration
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
	case authnModeK8s:
		client, err = conjurapi.NewClientFromTokenFile(config, p.k8sTokenFile, telemetry...)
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
	provider, err := newProvider(options, nil)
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
) (*Provider, error) {
	var err error

	version := os.Getenv("CONJUR_VERSION")
	if len(version) == 0 {
		version = "5"
	}

	provider := &Provider{
		Name:             options.Name,
		Username:         os.Getenv("CONJUR_AUTHN_LOGIN"),
		APIKey:           os.Getenv("CONJUR_AUTHN_API_KEY"),
		AuthnURL:         os.Getenv("CONJUR_AUTHN_URL"),
		Version:          version,
		tokenFile:        os.Getenv("CONJUR_AUTHN_TOKEN_FILE"),
		clientFactory:    clientFactory,
		k8sTokenFile:     authenticatorTokenFile,
		newAuthenticator: newDefaultAuthenticator,
		refresh:          refreshOptions{newBackOff: newDefaultBackOff},
		closeTimeout:     defaultCloseTimeout,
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
		log.Printf("Info: Conjur provider authenticating with endpoint %s", provider.AuthnURL)

		// Load the authenticator config from the environment. This only
		// validates the environment; logging in to Conjur happens on first use.
		if provider.AuthenticatorConfig, err = authnConfig.NewConfigFromEnv(); err != nil {
			return nil, err
		}
		provider.refresh.interval = provider.AuthenticatorConfig.GetTokenTimeout()
		provider.ctx, provider.cancel = context.WithCancel(context.Background())
	case authnModeEnvironment:
		log.Printf("Info: Conjur provider using environment-based authentication, " +
			"including credentials stored by `conjur login`")
	}

	return provider, nil
}

// selectAuthnMode returns the authentication mode of the highest-priority
// signal present: API key, token file, K8s authenticator URL, then the
// environment fallback. Every other signal that is present is logged, by name,
// as ignored.
func selectAuthnMode(username, apiKey, tokenFile, authnURL string) authnMode {
	var mode authnMode
	switch {
	case username != "" && apiKey != "":
		mode = authnModeAPIKey
	case tokenFile != "":
		mode = authnModeTokenFile
	case urlSupported(authnURL):
		mode = authnModeK8s
	default:
		mode = authnModeEnvironment
	}

	if ignored := ignoredAuthnSettings(mode, username, apiKey, tokenFile, authnURL); len(ignored) > 0 {
		log.Printf(
			"WARN: Conjur provider using '%s' authentication mode; ignoring %s",
			mode, strings.Join(ignored, ", "),
		)
	}
	if mode == authnModeEnvironment && authnURL != "" {
		log.Printf(
			"WARN: Conjur provider ignoring CONJUR_AUTHN_URL '%s': it must point at an "+
				"authn-k8s or authn-jwt endpoint; using '%s' authentication mode",
			authnURL, mode,
		)
	}
	return mode
}

// ignoredAuthnSettings returns the names of the authentication environment
// variables that are set but not used by mode, in a fixed order. Values are
// never returned, because they may be credentials. In the environment mode an
// unusable CONJUR_AUTHN_URL is not returned, because selectAuthnMode logs it
// separately.
func ignoredAuthnSettings(mode authnMode, username, apiKey, tokenFile, authnURL string) []string {
	var ignored []string
	add := func(name, value string, used bool) {
		if value != "" && !used {
			ignored = append(ignored, name)
		}
	}

	add("CONJUR_AUTHN_LOGIN", username, mode == authnModeAPIKey || mode == authnModeK8s)
	add("CONJUR_AUTHN_API_KEY", apiKey, mode == authnModeAPIKey)
	add("CONJUR_AUTHN_TOKEN_FILE", tokenFile, mode == authnModeTokenFile)
	add("CONJUR_AUTHN_URL", authnURL, mode == authnModeK8s || mode == authnModeEnvironment)
	return ignored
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
				return nil, newAuthenticateError(err)
			}
			return token, nil
		}
		return nil, newAccessTokenUnsupportedError()
	}

	session, err := p.conjurClient()
	if err != nil {
		return nil, err
	}

	variableID := normalizeVariableID(session.config.Account, id)
	if err := p.authenticate(session); err != nil {
		return nil, err
	}
	return p.fetch(session, variableID)
}

// normalizeVariableID expands id to the fully qualified account:kind:path form,
// using the account and the variable kind for the parts it leaves out.
func normalizeVariableID(account, id string) string {
	tokens := strings.SplitN(id, ":", 3)
	switch len(tokens) {
	case 1:
		tokens = []string{account, "variable", tokens[0]}
	case 2:
		tokens = []string{account, tokens[0], tokens[1]}
	}
	return strings.Join(tokens, ":")
}

// authenticate refreshes the access token of the session's client, if it needs
// it, so that a failure to authenticate is told from a failure to retrieve the
// variable by the call that failed, rather than guessed from the status of one
// error. In the stored-session mode a rejection means the session expired or is
// missing, which only `conjur login` fixes, so the client is discarded.
func (p *Provider) authenticate(session conjurSession) error {
	err := session.client.RefreshToken()
	if err == nil {
		return nil
	}
	if usesStoredSession(session.config) && isRefreshRejected(err) {
		return p.rejectSession(session.client, err)
	}
	log.Printf("WARN: Conjur provider could not refresh its access token: %s", err)
	return newRefreshError(p.mode, err)
}

// fetch retrieves the variable with the access token authenticate refreshed. A
// 401 here means that token was rejected after it was issued, e.g. it was revoked.
// It takes no lock: the SDK re-reads the token file whenever it has changed, and
// the broker always writes that file atomically (see newDefaultAuthenticator), so
// the read never sees a partial write. A request is never blocked by a refresh,
// and a refresh never waits for a request.
func (p *Provider) fetch(session conjurSession, variableID string) ([]byte, error) {
	secret, err := session.client.RetrieveSecret(variableID)
	if err == nil {
		return secret, nil
	}
	if usesStoredSession(session.config) && isSessionRejected(err) {
		return nil, p.rejectSession(session.client, err)
	}
	log.Printf("WARN: Conjur provider could not retrieve variable '%s': %s", variableID, err)
	return nil, newRetrieveError(p.mode, err)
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
		client, err := p.newK8sTokenClient()
		if err != nil {
			return conjurSession{}, err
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
		if err := validateAuthnURL(p.AuthnURL); err != nil {
			log.Printf("ERROR: Conjur provider CONJUR_AUTHN_URL is not https://")
			return nil, err
		}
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
// stored session; the result is not stored. Credential storage is
// disabled unless a stored session is read, i.e. in the environment mode with no
// token, certificate or JWT authentication set, because the SDK creates an
// empty ~/.netrc whenever it opens file storage, read-only or not.
func (p *Provider) loadConfig() error {
	path := conjurrcPath()
	config, err := p.loadConfigFromSources()
	if err != nil {
		log.Printf("ERROR: Conjur provider could not load configuration: %s", err)
		return classifyLoadError(err, path)
	}
	// The mode set here on the loaded configuration is the one the client
	// uses, so ReadOnly holds regardless of what CONJUR_CREDENTIAL_STORAGE_MODE
	// says. Where there is no storage to read, CredentialStorage below turns it
	// off altogether.
	config.CredentialStorageMode = conjurapi.CredentialStorageModeReadOnly
	if p.mode != authnModeEnvironment || !readsStoredCredentials(config) {
		config.CredentialStorage = conjurapi.CredentialStorageNone
	}
	// LoadConfig doesn't fail for a missing ~/.conjurrc, so an incomplete
	// configuration (e.g. no appliance URL) would otherwise fail in the
	// client constructor, which validates it, and be reported as a missing
	// session (environment mode) or as an SDK error. The checks below name the
	// setting to fix; the SDK's own validation is the catch-all for the rest.
	if err := validateConfig(config, path, conjurrcExists(path)); err != nil {
		log.Printf("ERROR: Conjur provider configuration is invalid: %s", err)
		return err
	}
	// A copy is validated, because Validate changes the configuration it is
	// called on.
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

// loadConfigFromSources loads the configuration with configLoader, which is
// conjurapi.LoadConfig unless a test replaces it.
func (p *Provider) loadConfigFromSources() (conjurapi.Config, error) {
	if p.configLoader != nil {
		return p.configLoader()
	}
	return conjurapi.LoadConfig()
}

// newDefaultAuthenticator is the default authenticatorFactory. The broker always
// opts in to atomic writes of the token file, independently of
// CONJUR_TOKEN_ATOMIC_WRITE. There is no fallback to an in-place write: a failed
// atomic write returns CAKC084 and is retried with backoff.
func newDefaultAuthenticator(conf authnConfig.Configuration) (authenticator.Authenticator, error) {
	token, err := file.NewAccessToken(conf.GetTokenFilePath(), file.WithAtomicWrite())
	if err != nil {
		return nil, err
	}
	return authenticator.NewAuthenticatorWithAccessToken(conf, token)
}

// newK8sClient logs in to Conjur with the Kubernetes authenticator, creates a
// client from the resulting token file and starts the token refresh loop. The
// authenticator writes the token file atomically (the broker always opts in,
// see newDefaultAuthenticator). The token directory must be writable and
// support rename, and the token file must not be a single-file mount.
func (p *Provider) newK8sClient() (ConjurClient, error) {
	conjurAuthenticator, err := p.newAuthenticator(p.AuthenticatorConfig)
	if err != nil {
		log.Printf("ERROR: Conjur provider could not retrieve access token using the authenticator client: %s", err)
		return nil, newK8sAuthenticateError()
	}
	p.Authenticator = conjurAuthenticator

	// The provider's context lets Close cut short an authentication that is
	// still being retried.
	if err = authenticateWithBackoff(p.ctx, p.Authenticator, p.refresh.newBackOff()); err != nil {
		log.Printf("ERROR: Conjur provider unable to authenticate; backoff exhausted: %s", err)
		return nil, newK8sAuthenticateError()
	}

	// Once the token file has been loaded, create a new instance of the Conjur client
	client, err := p.newK8sTokenClient()
	if err != nil {
		return nil, err
	}

	// Started only once the client exists, so a failed construction that is
	// retried never leaves a second refresh loop running.
	if err = p.startTokenRefresh(); err != nil {
		return nil, err
	}
	return client, nil
}

// newK8sTokenClient constructs a client from the K8s token file and loads the
// token into memory. It takes no lock: the broker always writes the token file
// atomically, so the file is never read half written. The client reads the file
// again during a request if it has changed, likewise without a lock.
func (p *Provider) newK8sTokenClient() (ConjurClient, error) {
	client, err := p.clientFactory(p.Config, telemetryData)
	if err != nil {
		log.Printf("ERROR: Conjur provider could not create a client from the access token file '%s': %s", p.k8sTokenFile, err)
		return nil, newClientConfigError()
	}
	if err = client.RefreshToken(); err != nil {
		log.Printf("ERROR: Conjur provider could not load the access token from '%s': %s", p.k8sTokenFile, err)
		return nil, newK8sAuthenticateError()
	}
	return client, nil
}

// startTokenRefresh starts the token refresh loop, unless the provider has been
// closed. It is called under initMu, once per successful construction.
func (p *Provider) startTokenRefresh() error {
	p.lifeMu.Lock()
	defer p.lifeMu.Unlock()

	if p.ctx.Err() != nil {
		log.Printf("WARN: Conjur provider was closed during authentication; not starting the access token refresh")
		return newK8sAuthenticateError()
	}

	ctx, cancel := context.WithCancel(p.ctx)
	done := make(chan struct{})
	p.loopDone = done
	conjurAuthenticator, tokenFile, opts := p.Authenticator, p.k8sTokenFile, p.refresh
	go func() {
		defer close(done)
		defer cancel()
		fetchAccessTokenLoop(ctx, conjurAuthenticator, tokenFile, opts)
	}()
	return nil
}

// Close stops the K8s token refresh loop and waits, for at most closeTimeout,
// until it has returned. No refresh loop is started after Close. Close is
// idempotent and does nothing in the other modes.
func (p *Provider) Close() error {
	p.lifeMu.Lock()
	if p.cancel == nil {
		p.lifeMu.Unlock()
		return nil
	}
	p.cancel()
	done := p.loopDone
	p.lifeMu.Unlock()

	if done == nil {
		return nil
	}
	timer := time.NewTimer(p.closeTimeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		log.Printf("WARN: Conjur provider access token refresh did not stop within %s", p.closeTimeout)
		return fmt.Errorf("conjur provider: access token refresh did not stop within %s", p.closeTimeout)
	}
}

// authenticateWithBackoff runs authentication attempts until one succeeds, the
// backoff stops or ctx is cancelled. No lock is held during an attempt or a
// backoff wait, and the authenticator writes the token file atomically.
func authenticateWithBackoff(
	ctx context.Context,
	conjurAuthenticator authenticator.Authenticator,
	expBackoff *backoff.ExponentialBackOff,
) error {
	return backoff.RetryNotify(
		func() error {
			// Close may have been called during the previous backoff wait.
			if err := ctx.Err(); err != nil {
				return err
			}
			log.Printf("Info: Conjur provider is authenticating ...")
			return conjurAuthenticator.AuthenticateWithContext(ctx)
		},
		backoff.WithContext(expBackoff, ctx),
		func(err error, next time.Duration) {
			log.Printf("WARN: Conjur provider could not authenticate, retrying in %s: %s", next, err)
		},
	)
}

// fetchAccessTokenLoop refreshes the access token in tokenFile with
// conjurAuthenticator every opts.interval, starting one interval from now. A
// failed or hanging refresh is retried with backoff, round after round, while
// requests keep using the last token written; it holds no lock, because the
// authenticator writes the token file atomically (requests never wait for a
// refresh and a refresh never waits for requests), and it never ends the
// loop. It returns only when ctx is cancelled.
func fetchAccessTokenLoop(
	ctx context.Context,
	conjurAuthenticator authenticator.Authenticator,
	tokenFile string,
	opts refreshOptions,
) {
	if conjurAuthenticator == nil {
		log.Printf("ERROR: Conjur provider cannot refresh the access token in '%s' without a Kubernetes authenticator", tokenFile)
		return
	}

	timer := time.NewTimer(opts.interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		for {
			err := authenticateWithBackoff(ctx, conjurAuthenticator, opts.newBackOff())
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				break
			}
			log.Printf("WARN: Conjur provider could not refresh the access token in '%s'; "+
				"backoff exhausted, retrying: %s", tokenFile, err)
		}
		timer.Reset(opts.interval)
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
