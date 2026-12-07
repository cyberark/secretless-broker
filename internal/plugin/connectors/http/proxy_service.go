package http

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	gohttp "net/http"
	"net/url"
	"os"
	"regexp"
	"sync"

	"github.com/cyberark/secretless-broker/pkg/secretless/plugin/connector/http"
	validation "github.com/go-ozzo/ozzo-validation"

	"github.com/cyberark/secretless-broker/internal"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
	"github.com/cyberark/secretless-broker/pkg/secretless/log"
)

// Subservice handles specific traffic within an HTTP proxy service, using
// traffic filtering rules and a devoted Connector.
type Subservice struct {

	// NOTE: This existence of both "ConnectorID" and "Authenticate" here
	// indicates a deeper problem: The concept of "connector" probably should
	// have included both ID and "connector function" together, as a single
	// entity.  That feels like the right abstraction, though the costs of not
	// having it are minimal so far. This is something we should keep an eye on
	// and refactor if it comes up again.

	Connector                http.Connector
	ConnectorID              string
	RetrieveCredentials      internal.CredentialsRetriever
	AuthenticateURLsMatching []*regexp.Regexp
	// UpstreamURL, when set, pins all credentialed requests to this upstream
	// host. Requests targeting any other host are rejected with HTTP 403 before
	// credentials are fetched or injected. This prevents credential exfiltration
	// to attacker-controlled hosts.
	UpstreamURL *url.URL
	// DisableResponseHeaderRedaction turns off redaction of injected
	// credential values from response headers. The flag is deliberately
	// inverted: the zero value leaves redaction on, so a Subservice built
	// without this field fails safe. The user-facing setting,
	// redactResponseHeaders, is positive and defaults to true.
	DisableResponseHeaderRedaction bool
}

// Matches returns true if any of the patterns in the Subservice's
// AuthenticateURLsMatching match the given url.
func (sub *Subservice) Matches(url string) bool {
	for _, pattern := range sub.AuthenticateURLsMatching {
		if pattern.MatchString(url) {
			return true
		}
	}
	return false
}

// normalizeHost returns "host:port", filling in the scheme's default port if
// the port is absent, so that "api.example.com" and "api.example.com:443"
// compare equal when the scheme is https.
func normalizeHost(host, scheme string) string {
	if _, _, err := net.SplitHostPort(host); err == nil {
		// port already explicit
		return host
	}
	switch scheme {
	case "https":
		return host + ":443"
	case "http":
		return host + ":80"
	default:
		return host
	}
}

// NewProxyService create a new HTTP proxy service.
func NewProxyService(
	subservices []Subservice,
	sharedListener net.Listener,
	logger log.Logger,
) (internal.Service, error) {

	// Parameter validation

	errors := validation.Errors{}
	if len(subservices) == 0 {
		errors["subservices"] = fmt.Errorf("subservices cannot be empty")
	}
	if sharedListener == nil {
		errors["sharedListener"] = fmt.Errorf("sharedListener cannot be nil")
	}
	if logger == nil {
		errors["logger"] = fmt.Errorf("logger cannot be nil")
	}
	if err := errors.Filter(); err != nil {
		return nil, err
	}
	// prevents IDE "possible nil dereference" warnings below -- better way?
	logger = logger.(log.Logger)

	for _, sub := range subservices {
		if sub.DisableResponseHeaderRedaction {
			logger.Warnf(
				"[SECURITY] HTTP connector '%s' has redactResponseHeaders disabled. "+
					"A credential reflected in a response header will reach the client. "+
					"Anyone who can edit this configuration can disable redaction.",
				sub.ConnectorID,
			)
		}
	}

	// Create the http.Transport

	// TODO: Explanation of why we have to do this.  Add ability for user
	//   to override the default pool.
	caCertPool, err := x509.SystemCertPool()
	if err != nil {
		msg := "Error '%s' loading system cert pool; using an empty cert pool"
		logger.Warnf(msg, err)
		caCertPool = x509.NewCertPool()
	}

	if caBundle, ok := os.LookupEnv("SECRETLESS_HTTP_CA_BUNDLE"); ok {
		// Read in the cert file
		certs, err := os.ReadFile(caBundle)
		if err != nil {
			return nil, fmt.Errorf("failed to append SECRETLESS_HTTP_CA_BUNDLE to RootCAs: %v", err)
		}

		// Append our cert to the system pool
		if ok := caCertPool.AppendCertsFromPEM(certs); !ok {
			logger.Warnf("No certs appended, using system certs only")
		}
	}

	transport := &gohttp.Transport{
		TLSClientConfig: &tls.Config{
			RootCAs:    caCertPool,
			MinVersion: tls.VersionTLS12,
		},
	}

	return &proxyService{
		transport:   transport,
		subservices: subservices,
		listener:    sharedListener,
		logger:      logger,
		done:        false,
	}, nil
}

type proxyService struct {
	transport   *gohttp.Transport
	done        bool
	listener    net.Listener
	logger      log.Logger
	subservices []Subservice

	// shortWarned records the connector and credential key pairs already
	// reported as short, so each is reported once. It holds keys only.
	shortWarned sync.Map
}

func (proxy *proxyService) matchingSubservices(r *gohttp.Request) []Subservice {
	var matchingSubs []Subservice
	for _, sub := range proxy.subservices {
		if sub.Matches(r.URL.String()) {
			matchingSubs = append(matchingSubs, sub)
		}
	}
	return matchingSubs
}

// selectSubservice finds a subservice matching the request, and issues warnings
// when there are no matches or more than one match.
func (proxy *proxyService) selectSubservice(r *gohttp.Request) *Subservice {
	matchingSubs := proxy.matchingSubservices(r)

	// No match: Warn!
	if len(matchingSubs) == 0 {
		msg := "No subservices matched request '%s'"
		proxy.logger.Warnf(msg, r.URL.Host)
		return nil
	}

	// Multiple matches: Warn!
	if len(matchingSubs) > 1 {
		msg := "Multiple subservices matched request '%s': %v\n"
		proxy.logger.Warnf(msg, r.URL.Host, matchingSubs)
	}

	// Select first (or only) match
	subservice := matchingSubs[0]
	msg := "Using connector '%s' for request %s"
	proxy.logger.Debugf(msg, subservice.ConnectorID, r.URL.Host)
	return &subservice
}

// ServeHTTP exists to implement the go_http.Handler interface
func (proxy *proxyService) ServeHTTP(w gohttp.ResponseWriter, r *gohttp.Request) {
	logger := proxy.logger

	// Log request
	logMsg := "Got request %q %q %q %q"
	logger.Debugf(logMsg, r.URL.Path, r.Host, r.Method, r.URL.Hostname())

	// Validate request

	if !proxy.validateProxyServerRules(w, r) {
		return
	}

	// Remove headers intended only for proxy server.

	r.Header.Del("Proxy-Connection")
	r.Header.Del("Proxy-Authenticate")
	r.Header.Del("Proxy-Authorization")

	// Select a subservice

	subservice := proxy.selectSubservice(r)

	// No match: reject the request. Previously unmatched requests were forwarded
	// as an unauthenticated open proxy, enabling SSRF pivots into backend networks.
	if subservice == nil {
		gohttp.Error(w, "forbidden: no configured service matches this request", 403)
		return
	}

	// Validate upstream destination: if upstreamURL is configured, reject
	// requests targeting any other host. This prevents credential exfiltration
	// by ensuring credentials are never injected into requests destined for
	// untrusted hosts.
	if subservice.UpstreamURL != nil {
		if r.URL.Scheme != subservice.UpstreamURL.Scheme {
			logger.Warnf(
				"Blocked request to '%s://%s': upstreamURL only allows scheme '%s'",
				r.URL.Scheme,
				r.URL.Host,
				subservice.UpstreamURL.Scheme,
			)
			gohttp.Error(w, "forbidden: request scheme does not match configured upstream", 403)
			return
		}
		if normalizeHost(r.URL.Host, r.URL.Scheme) != normalizeHost(subservice.UpstreamURL.Host, subservice.UpstreamURL.Scheme) {
			logger.Warnf(
				"Blocked request to '%s://%s': upstreamURL only allows host '%s'",
				r.URL.Scheme,
				r.URL.Host,
				subservice.UpstreamURL.Host,
			)
			gohttp.Error(w, "forbidden: request host does not match configured upstream", 403)
			return
		}
	}

	// Get current credential values

	creds, err := subservice.RetrieveCredentials()
	defer internal.ZeroizeCredentials(creds)

	if err != nil {
		var cfe *providererrors.CredentialFetchError
		if errors.As(err, &cfe) {
			if cfe == nil {
				// A typed-nil error panics in Error(), which would drop the connection.
				gohttp.Error(w, credentialFetchFailedMessage, 500)
				return
			}
			proxy.writeCredentialFetchError(w, cfe)
			return
		}
		logger.Errorf("Credential retrieval failed: %q", err)
		gohttp.Error(w, credentialFetchFailedMessage, 500)
		return
	}

	// Authenticate request

	err = subservice.Connector.Connect(r, creds)
	if err != nil {
		logger.Errorf("Failed to prepare upstream request: %q", err)
		gohttp.Error(w, prepareRequestFailedMessage, 500)
		return
	}

	// Build the redactor from the credential values. It is zeroized in the
	// same defer scope as the credentials.

	var redactor headerRedactor = noopRedactor{}
	if !subservice.DisableResponseHeaderRedaction {
		redactor = newHeaderRedactor(creds)
	}
	defer redactor.Zeroize()
	proxy.warnShortKeys(subservice.ConnectorID, redactor.ShortKeys())

	// Send request to target service

	proxy.handleRequest(w, r, subservice.ConnectorID, redactor)
}

// warnShortKeys warns, once per connector and key, that a credential value is
// short and so likely to redact ordinary response text. It logs the key name
// only, never the value.
func (proxy *proxyService) warnShortKeys(connectorID string, keys []string) {
	for _, key := range keys {
		if _, seen := proxy.shortWarned.LoadOrStore(connectorID+"\x00"+key, struct{}{}); seen {
			continue
		}
		proxy.logger.Warnf(
			"[SECURITY] HTTP connector '%s' credential '%s' is short; response "+
				"header text that contains it will be redacted",
			connectorID, key,
		)
	}
}

// validateProxyServerRules ensures that the request being made is a valid
// request for a proxy server.
func (proxy *proxyService) validateProxyServerRules(
	w gohttp.ResponseWriter, r *gohttp.Request,
) bool {

	if r.Method == "CONNECT" {
		gohttp.Error(w, "CONNECT is not supported.", 405)
		return false
	}

	if !r.URL.IsAbs() {
		errMsg := "This is a proxy server. Non-proxy requests aren't allowed."
		gohttp.Error(w, errMsg, 500)
		return false
	}

	return true
}

// Generic messages returned to clients in place of backend, provider or
// internal error text. The original errors are logged at ERROR.
const (
	credentialFetchFailedMessage    = "credential fetch failed"
	prepareRequestFailedMessage     = "failed to prepare upstream request"
	upstreamConnectionFailedMessage = "upstream connection failed"
)

// credentialFetchErrorBody pins the JSON contract returned to callers, so
// fields added to CredentialFetchError later are not exposed by accident.
type credentialFetchErrorBody struct {
	Provider    string                             `json:"provider"`
	ServiceName string                             `json:"serviceName"`
	Code        providererrors.CredentialFetchCode `json:"code"`
	Message     string                             `json:"message"`
}

func credentialFetchStatus(code providererrors.CredentialFetchCode) int {
	switch code {
	case providererrors.ErrRetrieveFailed, providererrors.ErrAuthFailed:
		return gohttp.StatusBadGateway
	case providererrors.ErrCredentialMissing:
		return gohttp.StatusNotFound
	case providererrors.ErrConfigInvalid:
		return gohttp.StatusServiceUnavailable
	default:
		return gohttp.StatusInternalServerError
	}
}

// writeCredentialFetchError replies with a structured error so the caller can
// diagnose the failure without access to broker logs.
func (proxy *proxyService) writeCredentialFetchError(
	w gohttp.ResponseWriter, cfe *providererrors.CredentialFetchError,
) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(credentialFetchStatus(cfe.Code))

	err := json.NewEncoder(w).Encode(credentialFetchErrorBody{
		Provider:    cfe.Provider,
		ServiceName: cfe.ServiceName,
		Code:        cfe.Code,
		Message:     cfe.Message,
	})
	if err != nil {
		proxy.logger.Debugf("Can't write credential fetch error response: %s\n", err)
	}
}

// handleRequest sends the request to the target service and writes the response
// back to the client.
func (proxy *proxyService) handleRequest(
	w gohttp.ResponseWriter,
	r *gohttp.Request,
	connectorID string,
	redactor headerRedactor,
) {
	logger := proxy.logger

	// Per the stdlib docs, "It is an error to set this field in an HTTP client
	// request". Therefore, we ensure it is empty in case the client set it.
	r.RequestURI = ""

	// Send request to target service

	resp, err := proxy.transport.RoundTrip(r)
	if err != nil {
		logger.Errorf("Upstream request failed: %q", err)
		gohttp.Error(w, upstreamConnectionFailedMessage, 503)
		return
	}

	// Send response to client (everything below)

	logger.Debugf("Received response status: %s\n", resp.Status)

	logRedactions(logger, connectorID, redactor.Redact(resp.Header))

	copyHeaders(w.Header(), resp.Header)

	w.WriteHeader(resp.StatusCode)

	_, err = io.Copy(w, resp.Body)
	if err != nil {
		logger.Errorf("Can't write response to body: %s\n", err)
	}

	err = resp.Body.Close()
	if err != nil {
		logger.Debugf("Can't close response body %v\n", err)
	}
}

// Start initiates the net.Listener to listen for incoming connections
func (proxy *proxyService) Start() error {
	logger := proxy.logger

	logger.Infof("Starting service")

	if proxy.done {
		return fmt.Errorf("cannot call Start on stopped ProxyService")
	}

	// We need a Go routine here because http.Serve() is blocking, but this
	// Start() method shouldn't be.
	go func() {
		err := gohttp.Serve(proxy.listener, proxy)
		if err != nil && !proxy.done {
			logger.Errorf("proxy service failed on server: %s", err)
			return
		}
	}()

	return nil
}

// Stop terminates proxyService by closing the listening net.Listener
func (proxy *proxyService) Stop() error {
	proxy.logger.Infof("Stopping service")
	proxy.done = true
	return proxy.listener.Close()
}

// Attribution: https://github.com/elazarl/goproxy/blob/de25c6ed252fdc01e23dae49d6a86742bd790b12/proxy.go#L74
func copyHeaders(dst, src gohttp.Header) {
	for k := range dst {
		dst.Del(k)
	}
	for k, vs := range src {
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}
