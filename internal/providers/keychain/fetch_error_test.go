package keychain

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
)

// errSecInteractionNotAllowed is returned when the keychain is locked and the
// user cannot be prompted.
const errSecInteractionNotAllowed = -25308

func TestKeychainNewFetchError(t *testing.T) {
	t.Run("item not found maps to ErrCredentialMissing with a remediation hint", func(t *testing.T) {
		err := newFetchError("my-svc", "my-acct", errSecItemNotFound)

		var cfe *providererrors.CredentialFetchError
		require.True(t, errors.As(err, &cfe))
		assert.Equal(t, providererrors.ErrCredentialMissing, cfe.Code)
		assert.Equal(t, "keychain", cfe.Provider)
		assert.Contains(t, cfe.Message, "security add-generic-password -s 'my-svc' -a 'my-acct' -w")
		assert.Empty(t, cfe.ServiceName, "ServiceName is injected later by the proxy service")
	})

	t.Run("remediation command quotes names containing a single quote", func(t *testing.T) {
		err := newFetchError("bob's-svc", "acct", errSecItemNotFound)

		var cfe *providererrors.CredentialFetchError
		require.True(t, errors.As(err, &cfe))
		assert.Contains(t, cfe.Message, `security add-generic-password -s 'bob'\''s-svc' -a 'acct' -w`)
	})

	t.Run("any other OS status maps to ErrRetrieveFailed", func(t *testing.T) {
		err := newFetchError("my-svc", "my-acct", errSecInteractionNotAllowed)

		var cfe *providererrors.CredentialFetchError
		require.True(t, errors.As(err, &cfe))
		assert.Equal(t, providererrors.ErrRetrieveFailed, cfe.Code)
		assert.Equal(t, "keychain", cfe.Provider)
		assert.Contains(t, cfe.Message, "my-svc")
		assert.Contains(t, cfe.Message, "my-acct")
		assert.Contains(t, cfe.Message, "unlocked")
	})

	t.Run("message does not expose the OS error code", func(t *testing.T) {
		err := newFetchError("svc", "acct", errSecInteractionNotAllowed)

		assert.NotContains(t, err.Error(), "25308")
	})

	t.Run("error is opaque", func(t *testing.T) {
		err := newFetchError("svc", "acct", errSecItemNotFound)

		assert.NoError(t, errors.Unwrap(err))
	})

	t.Run("returns a new instance on every call", func(t *testing.T) {
		// The proxy service sets ServiceName in place.
		first := newFetchError("svc", "acct", errSecItemNotFound)
		second := newFetchError("svc", "acct", errSecItemNotFound)

		assert.NotSame(t, first, second)
	})
}
