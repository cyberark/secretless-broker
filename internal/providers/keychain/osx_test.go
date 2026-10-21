//go:build darwin
// +build darwin

package keychain

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
)

// Looks up an item that does not exist in the real keychain. This is a
// read-only query, so it is safe to run on a developer machine.
func TestKeychainGetValues_ItemNotFound(t *testing.T) {
	provider, err := ProviderFactory(plugin_v1.ProviderOptions{Name: "keychain"})
	require.NoError(t, err)

	id := "secretless-test-nonexistent-service#secretless-test-nonexistent-account"
	responses, err := provider.GetValues(id)

	require.NoError(t, err)
	response := responses[id]
	assert.Nil(t, response.Value)
	var cfe *providererrors.CredentialFetchError
	require.True(t, errors.As(response.Error, &cfe))
	assert.Equal(t, providererrors.ErrCredentialMissing, cfe.Code)
	assert.Equal(t, "keychain", cfe.Provider)
	assert.Contains(t, cfe.Message, "security add-generic-password")
}
