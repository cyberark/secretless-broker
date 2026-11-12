package conjur

// These tests use ProviderFactory's default authenticator factory, with no
// wrapping of the token, against the same stubbed Conjur as sdk_wiring_test.go.
// They pin that the broker always replaces the token file atomically, whatever
// CONJUR_TOKEN_ATOMIC_WRITE says.

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
)

const atomicWriteEnv = "CONJUR_TOKEN_ATOMIC_WRITE"

// setAtomicWriteEnv sets CONJUR_TOKEN_ATOMIC_WRITE to value, or unsets it when
// set is false. The original value is restored when the test ends.
func setAtomicWriteEnv(t *testing.T, set bool, value string) {
	t.Helper()
	t.Setenv(atomicWriteEnv, "")
	if set {
		require.NoError(t, os.Setenv(atomicWriteEnv, value))
		return
	}
	require.NoError(t, os.Unsetenv(atomicWriteEnv))
}

// TestSDKAtomic_DefaultFactory_ReplacesTokenFile checks that refreshes replace
// the token file (new inode) and never truncate or rewrite the old one in
// place. The test holds the old file open, so its inode cannot be reused.
func TestSDKAtomic_DefaultFactory_ReplacesTokenFile(t *testing.T) {
	cases := []struct {
		name string
		set  bool
		val  string
	}{
		{name: "env unset", set: false},
		{name: "env false", set: true, val: "false"},
		{name: "env true", set: true, val: "true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireNoLeaks(t)
			setAtomicWriteEnv(t, tc.set, tc.val)
			stub := newConjurStub(t)
			p := newSDKProvider(t, stub, 30*time.Millisecond, nil)

			getSecret(t, p)
			held, err := os.Open(p.k8sTokenFile)
			require.NoError(t, err)
			t.Cleanup(func() { _ = held.Close() })
			heldInfo, err := held.Stat()
			require.NoError(t, err)
			original := readTokenFile(t, p)

			require.Eventually(t, func() bool { return readTokenFile(t, p) != original }, waitTimeout, 5*time.Millisecond,
				"a refresh must update the token file")

			current, err := os.Stat(p.k8sTokenFile)
			require.NoError(t, err)
			assert.False(t, os.SameFile(heldInfo, current),
				"the token file must be replaced (new inode), not rewritten in place")

			// The old file is not truncated or rewritten: its content is intact.
			_, err = held.Seek(0, io.SeekStart)
			require.NoError(t, err)
			oldContent, err := io.ReadAll(held)
			require.NoError(t, err)
			assert.Equal(t, original, string(oldContent), "the replaced file must keep its content")

			getSecret(t, p)
			stub.mu.Lock()
			defer stub.mu.Unlock()
			assert.Empty(t, stub.violations)
		})
	}
}

// TestSDKAtomic_DefaultFactory_NonWritableTokenDir checks that a token
// directory the broker cannot write to fails the login with ErrAuthFailed and
// surfaces the SDK's CAKC084 error in the log. The token file is pre-created and writable by its
// owner, so an in-place write would succeed. An atomic rename needs directory
// write permission, so it fails, and the original content must survive. If the
// default factory dropped WithAtomicWrite, this test would fail.
func TestSDKAtomic_DefaultFactory_NonWritableTokenDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	requireNoLeaks(t)
	setAtomicWriteEnv(t, false, "")
	logs := captureLog(t)
	stub := newConjurStub(t)
	p := newSDKProvider(t, stub, time.Hour, nil)

	const preexisting = "pre-existing-token"
	dir := filepath.Dir(p.k8sTokenFile)
	require.NoError(t, os.WriteFile(p.k8sTokenFile, []byte(preexisting), 0600))
	require.NoError(t, os.Chmod(dir, 0500))
	// Registered after the provider's close cleanup, so it runs first (LIFO) and
	// the directory is writable again before t.TempDir removal.
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })

	_, err := p.GetValue("db/password")

	var cfe *providererrors.CredentialFetchError
	require.ErrorAs(t, err, &cfe)
	assert.Equal(t, providererrors.ErrAuthFailed, cfe.Code)
	assert.Contains(t, logs.String(), "CAKC084")
	assert.Contains(t, logs.String(), "writable")
	assert.Contains(t, logs.String(), "single-file")
	assert.Equal(t, preexisting, readTokenFile(t, p), "a failed atomic write must not touch the token file")
}
