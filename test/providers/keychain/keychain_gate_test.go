//go:build darwin

package main

// IT-08 and IT-09: the real cgo SecItemCopyMatching path against the real
// Security.framework. There is no macOS CI runner, so this is a manual
// pre-release gate.

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/keybase/go-keychain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	"github.com/cyberark/secretless-broker/internal/providers"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
)

// A keychain access prompt blocks SecItemCopyMatching, so a lookup that takes
// this long means the test binary was not trusted to read the item.
const lookupTimeout = 10 * time.Second

// uniqueItem returns a name no other run, or an item left by a crashed run, can share.
func uniqueItem(name string) (svc, acct string) {
	suffix := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	return "secretless-" + name + "-svc-" + suffix, "secretless-" + name + "-acct-" + suffix
}

// registerCleanup is called before seeding so that a failed add is still cleaned up.
func registerCleanup(t *testing.T, svc, acct string) {
	t.Helper()
	t.Cleanup(func() {
		err := keychain.DeleteItem(keychain.NewGenericPassword(svc, acct, "", nil, ""))
		if err != nil && !errors.Is(err, keychain.ErrorItemNotFound) {
			t.Errorf("could not delete keychain item %s#%s: %v", svc, acct, err)
		}
	})
}

// seed writes from the test process. The keychain trusts the process that writes
// an item, and `security add-generic-password -w` cannot carry a NUL byte.
func seed(t *testing.T, svc, acct string, value []byte) {
	t.Helper()
	registerCleanup(t, svc, acct)
	require.NoError(t, keychain.AddItem(keychain.NewGenericPassword(svc, acct, "", value, "")))
}

func getValues(t *testing.T, id string) plugin_v1.ProviderResponse {
	t.Helper()

	provider, err := providers.ProviderFactories["keychain"](plugin_v1.ProviderOptions{Name: "keychain"})
	require.NoError(t, err)

	type result struct {
		responses map[string]plugin_v1.ProviderResponse
		err       error
	}
	done := make(chan result, 1)
	go func() {
		responses, err := provider.GetValues(id)
		done <- result{responses, err}
	}()

	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.Contains(t, got.responses, id)
		return got.responses[id]
	case <-time.After(lookupTimeout):
		t.Fatalf("lookup of %q did not return within %s: keychain access prompt suspected", id, lookupTimeout)
		return plugin_v1.ProviderResponse{}
	}
}

func TestIT08_BinarySafeRetrieval(t *testing.T) {
	cases := []struct {
		name  string
		value []byte
	}{
		{"embedded NUL", []byte("pw\x00null")},
		{"several embedded NULs", []byte("pw\x00with\x00nulls")},
		{"trailing NUL", []byte("pw\x00")},
		{"leading NUL", []byte("\x00pw")},
		{"non-UTF-8 bytes", []byte("\xff\x80\x00\xfe")},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, acct := uniqueItem(fmt.Sprintf("it08-%d", i))
			seed(t, svc, acct, tc.value)

			response := getValues(t, svc+"#"+acct)

			assert.NoError(t, response.Error)
			assert.Equal(t, tc.value, response.Value, "value must match byte-for-byte")
		})
	}
}

func TestIT09_MissingItem(t *testing.T) {
	svc, acct := uniqueItem("it09")
	// Nothing is seeded; this still removes an item that appeared by other means.
	registerCleanup(t, svc, acct)

	response := getValues(t, svc+"#"+acct)

	assert.Nil(t, response.Value)
	var cfe *providererrors.CredentialFetchError
	require.True(t, errors.As(response.Error, &cfe), "error must be a *CredentialFetchError, got %T", response.Error)
	assert.Equal(t, providererrors.ErrCredentialMissing, cfe.Code)
	assert.Equal(t, "keychain", cfe.Provider)
	assert.Contains(t, cfe.Message,
		fmt.Sprintf("security add-generic-password -s '%s' -a '%s' -w", svc, acct))
}
