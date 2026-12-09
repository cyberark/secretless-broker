// Package conjurtest has helpers shared by the integration tests of the Conjur
// provider (test/providers/conjur*).
package conjurtest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// SyncBuffer is a strings.Builder that is safe to write from the provider's
// goroutines while the test reads it.
type SyncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *SyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *SyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// CaptureLogs sends the standard logger, which the Conjur provider writes to,
// to the returned buffer as well as to the test output, and restores it after
// the test.
func CaptureLogs(t *testing.T) *SyncBuffer {
	t.Helper()

	buf := &SyncBuffer{}
	prevWriter := log.Writer()
	log.SetOutput(io.MultiWriter(buf, prevWriter))
	t.Cleanup(func() {
		log.SetOutput(prevWriter)
	})
	return buf
}

// AccessTokenFile is where the provider's refresh loop writes the access token
// it logs in with, in both authn-k8s and authn-jwt modes.
const AccessTokenFile = "/run/conjur/access-token"

// TokenExpiry returns the expiry (the exp claim) of the Conjur access token in
// the file at path. It is the token's own expiry, as Conjur checks it, which
// does not depend on when the test logged in or how long that took.
func TokenExpiry(t *testing.T, path string) time.Time {
	t.Helper()

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var token struct {
		Payload string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(raw, &token), "%s is not a Conjur access token", path)
	// Conjur encodes the payload as base64, standard or URL alphabet, with or
	// without padding.
	encoded := strings.TrimRight(token.Payload, "=")
	payload, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		payload, err = base64.RawURLEncoding.DecodeString(encoded)
	}
	require.NoError(t, err)
	var claims struct {
		Exp int64 `json:"exp"`
	}
	require.NoError(t, json.Unmarshal(payload, &claims))
	require.NotZero(t, claims.Exp, "the access token in %s has no exp claim", path)
	return time.Unix(claims.Exp, 0)
}

// BlockableProxy forwards TCP connections on localhost to Conjur until it is
// blocked, after which nothing is listening and open connections are closed.
// It forwards raw TCP, so a TLS session, including mutual TLS, between the
// client and Conjur is unchanged.
type BlockableProxy struct {
	listener net.Listener
	target   string
	mu       sync.Mutex
	blocked  bool
	conns    []net.Conn
}

// NewBlockableProxy starts a proxy to the Conjur at applianceURL. It is blocked
// when the test ends.
func NewBlockableProxy(t *testing.T, applianceURL string) *BlockableProxy {
	t.Helper()

	u, err := url.Parse(applianceURL)
	require.NoError(t, err)
	target := u.Host
	if u.Port() == "" {
		target = net.JoinHostPort(u.Hostname(), "443")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &BlockableProxy{listener: listener, target: target}
	go p.serve()
	t.Cleanup(p.Block)
	return p
}

// URL is the https URL that goes through the proxy. Conjur's certificate must
// name localhost.
func (p *BlockableProxy) URL() string {
	return fmt.Sprintf("https://localhost:%d", p.listener.Addr().(*net.TCPAddr).Port)
}

func (p *BlockableProxy) serve() {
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
func (p *BlockableProxy) Block() {
	_ = p.listener.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocked = true
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}
