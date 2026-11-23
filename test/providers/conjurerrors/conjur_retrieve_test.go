//go:build integration

// IT-01: against a live Conjur server, the Conjur provider in API key mode (P1)
// returns the exact secret stored in Conjur, and neither the secret nor the API
// key appears in anything the provider logs.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cyberark/conjur-api-go/conjurapi"
	"github.com/cyberark/conjur-api-go/conjurapi/authn"

	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
)

// TestIT01_RetrieveSecretWithAPIKey tests that the provider returns the seeded
// bytes exactly, that a failure in the same provider is reported without
// anything from the SDK, and that no log line contains the secret or the API
// key.
func TestIT01_RetrieveSecretWithAPIKey(t *testing.T) {
	applianceURL := conjurApplianceURL(t)
	// A value no other test or log line could contain by chance, with
	// characters that a trimming or encoding step would change.
	seeded := "it01-" + randomHex(t, 16) + " \té"
	variable := provisionVariable(t, applianceURL, seeded)
	missing := variable + "-missing"

	// Captured before the provider exists, so the logging of its construction
	// is scanned too.
	logs := captureLogs(t)
	useHostIdentity(t, applianceURL)
	provider := newConjurProvider(t)

	t.Run("Returns exactly the seeded secret", func(t *testing.T) {
		values, err := provider.GetValues(variable)

		require.NoError(t, err)
		require.NoError(t, values[variable].Error)
		assert.Equal(t, []byte(seeded), values[variable].Value)
	})

	t.Run("Reports a missing variable without anything from the SDK", func(t *testing.T) {
		sdkErr := sdkRetrieveError(t, applianceURL, missing)

		values, err := provider.GetValues(missing)

		require.NoError(t, err)
		assert.Nil(t, values[missing].Value)
		assertFetchError(t, values[missing].Error, providererrors.ErrCredentialMissing, "secretless.yml", sdkErr)
	})

	t.Run("Logs neither the secret nor the API key", func(t *testing.T) {
		output := logs.String()

		// The provider logs its mode when it is created, and why a fetch failed.
		// Without output the scan below would pass for the wrong reason.
		require.NotEmpty(t, output, "the provider logged nothing, so the scan proves nothing")
		assert.NotContains(t, output, seeded)
		assert.NotContains(t, output, hostAPIKey(t))
		// Also catch the secret in an escaped form, as %q or JSON would print it.
		assert.NotContains(t, output, fmt.Sprintf("%q", seeded))
	})
}

// provisionVariable creates a variable in a branch of its own, named uniquely
// to this test, gives the host read and execute on it, and sets its value. The
// branch is emptied when the test ends. Conjur can't delete a policy branch
// itself, so it stays, without contents.
func provisionVariable(t *testing.T, applianceURL, value string) string {
	t.Helper()

	branch := "it01-" + randomHex(t, 6)
	variable := branch + "/db-password"
	admin := adminClient(t, applianceURL)

	_, err := admin.LoadPolicy(conjurapi.PolicyModePost, "root", strings.NewReader(fmt.Sprintf(`
- !policy
  id: %[1]s
  body:
    - !variable db-password

- !permit
  role: !host secretless
  privileges: [ read, execute ]
  resource: !variable %[2]s
`, branch, variable)))
	require.NoError(t, err)

	t.Cleanup(func() {
		// Delete the variable, and with it the permit on it, and the branch.
		_, err := admin.LoadPolicy(conjurapi.PolicyModePatch, "root", strings.NewReader(fmt.Sprintf(`
- !delete
  record: !variable %[1]s
- !delete
  record: !policy %[2]s
`, variable, branch)))
		require.NoError(t, err, "could not delete policy branch %s", branch)

		// Check that nothing is left, so repeated runs leave no residue.
		resourceID := fmt.Sprintf("%s:variable:%s", account, variable)
		exists, err := admin.ResourceExists(resourceID)
		require.NoError(t, err)
		assert.False(t, exists, "variable %s survived the cleanup", variable)
		permitted, err := admin.PermittedRoles(resourceID, "execute")
		if err == nil {
			assert.Empty(t, permitted, "execute on %s survived the cleanup for %v", variable, permitted)
		}
	})

	require.NoError(t, admin.AddSecret(variable, value))
	return variable
}

func adminClient(t *testing.T, applianceURL string) *conjurapi.Client {
	t.Helper()

	adminAPIKey := os.Getenv("ADMIN_API_KEY")
	require.NotEmpty(t, adminAPIKey, "ADMIN_API_KEY must be set; run ./start")
	client, err := conjurapi.NewClientFromKey(
		sdkConfig(applianceURL),
		authn.LoginPair{Login: "admin", APIKey: adminAPIKey},
	)
	require.NoError(t, err)
	return client
}

// syncBuffer is a bytes.Buffer that is safe for the provider to log to from
// any goroutine while the test reads it.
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

// captureLogs sends everything the standard logger prints to the returned
// buffer, until the test ends. The provider logs through the standard logger,
// at every level, so this sees all of it.
func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()

	logs := &syncBuffer{}
	previous := log.Writer()
	log.SetOutput(io.MultiWriter(logs, previous))
	t.Cleanup(func() { log.SetOutput(previous) })
	return logs
}

func randomHex(t *testing.T, bytes int) string {
	t.Helper()

	b := make([]byte, bytes)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return hex.EncodeToString(b)
}
