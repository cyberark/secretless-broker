package conjur

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/cyberark/conjur-api-go/conjurapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
)

const testConjurrcPath = "/home/op/.conjurrc"

// assertConfigInvalid asserts that err is an opaque ErrConfigInvalid whose
// message contains every one of substrings.
func assertConfigInvalid(t *testing.T, err error, substrings ...string) {
	t.Helper()

	require.Error(t, err)
	for _, substring := range substrings {
		assertCredentialFetchError(t, err, providererrors.ErrConfigInvalid, substring)
	}
}

func TestConjurrcPath(t *testing.T) {
	t.Run("CONJURRC wins", func(t *testing.T) {
		t.Setenv("CONJURRC", "/etc/custom/conjurrc")
		assert.Equal(t, "/etc/custom/conjurrc", conjurrcPath())
	})

	t.Run("falls back to ~/.conjurrc", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("CONJURRC", "")
		t.Setenv("HOME", home)
		assert.Equal(t, filepath.Join(home, ".conjurrc"), conjurrcPath())
	})
}

func TestClassifyLoadError(t *testing.T) {
	t.Run("permission error is reported as unreadable", func(t *testing.T) {
		err := classifyLoadError(&fs.PathError{Op: "open", Path: testConjurrcPath, Err: fs.ErrPermission}, testConjurrcPath)

		assertConfigInvalid(t, err, "not readable")
		assertOpaque(t, err)
		assert.Contains(t, err.Error(), testConjurrcPath)
	})

	t.Run("anything else is reported as invalid YAML", func(t *testing.T) {
		err := classifyLoadError(errors.New("yaml: line 3: did not find expected ',' or ']'"), testConjurrcPath)

		assertConfigInvalid(t, err, "not valid YAML")
		assertOpaque(t, err)
		assert.Contains(t, err.Error(), testConjurrcPath)
		assert.NotContains(t, err.Error(), "line 3", "parser positions are logged, not returned")
		assert.NotContains(t, err.Error(), "did not find expected")
	})

	t.Run("the two messages differ", func(t *testing.T) {
		unreadable := classifyLoadError(fs.ErrPermission, testConjurrcPath)
		invalid := classifyLoadError(errors.New("boom"), testConjurrcPath)
		assert.NotEqual(t, unreadable.Error(), invalid.Error())
	})
}

func TestValidateConfig(t *testing.T) {
	complete := conjurapi.Config{ApplianceURL: "https://conjur.example.com", Account: "dev"}

	testCases := []struct {
		description string
		config      conjurapi.Config
		fileExists  bool
		wantContain []string
		wantAbsent  []string
	}{
		{
			description: "complete https config with a file is valid",
			config:      complete,
			fileExists:  true,
		},
		{
			description: "complete https config without a file is valid (env-only setup)",
			config:      complete,
		},
		{
			description: "no file and nothing configured names the path and the env alternatives",
			config:      conjurapi.Config{},
			wantContain: []string{
				"no .conjurrc found at " + testConjurrcPath,
				"appliance_url", "CONJUR_APPLIANCE_URL",
				"account", "CONJUR_ACCOUNT",
			},
		},
		{
			description: "file present but account missing names only the account",
			config:      conjurapi.Config{ApplianceURL: "https://conjur.example.com"},
			fileExists:  true,
			wantContain: []string{"account", "CONJUR_ACCOUNT", testConjurrcPath},
			wantAbsent:  []string{"CONJUR_APPLIANCE_URL", "no .conjurrc found"},
		},
		{
			description: "file present but appliance URL missing names only the URL",
			config:      conjurapi.Config{Account: "dev"},
			fileExists:  true,
			wantContain: []string{"appliance_url", "CONJUR_APPLIANCE_URL", testConjurrcPath},
			wantAbsent:  []string{"CONJUR_ACCOUNT", "no .conjurrc found"},
		},
		{
			description: "http appliance URL must use https",
			config:      conjurapi.Config{ApplianceURL: "http://conjur.example.com", Account: "dev"},
			fileExists:  true,
			wantContain: []string{"must use https://"},
			wantAbsent:  []string{"conjur.example.com"},
		},
		{
			description: "scheme-less URL without a certificate would use http",
			config:      conjurapi.Config{ApplianceURL: "conjur.example.com", Account: "dev"},
			fileExists:  true,
			wantContain: []string{"must use https://", "CONJUR_SSL_CERTIFICATE"},
			wantAbsent:  []string{"conjur.example.com"},
		},
		{
			description: "scheme-less URL with a certificate resolves to https",
			config:      conjurapi.Config{ApplianceURL: "conjur.example.com", Account: "dev", SSLCert: "pem"},
			fileExists:  true,
		},
		{
			description: "uppercase http scheme with an inline certificate is rejected",
			config:      conjurapi.Config{ApplianceURL: "HTTP://conjur.example.com", Account: "dev", SSLCert: "pem"},
			fileExists:  true,
			wantContain: []string{"must use https://"},
			wantAbsent:  []string{"conjur.example.com"},
		},
		{
			description: "mixed-case http scheme with a certificate file is rejected",
			config:      conjurapi.Config{ApplianceURL: "Http://conjur.example.com", Account: "dev", SSLCertPath: "/x"},
			fileExists:  true,
			wantContain: []string{"must use https://"},
			wantAbsent:  []string{"conjur.example.com"},
		},
		{
			description: "mixed-case http scheme without a certificate is rejected",
			config:      conjurapi.Config{ApplianceURL: "hTTp://conjur.example.com", Account: "dev"},
			fileExists:  true,
			wantContain: []string{"must use https://"},
		},
		{
			description: "non-http scheme with a certificate is rejected",
			config:      conjurapi.Config{ApplianceURL: "ftp://conjur.example.com", Account: "dev", SSLCert: "pem"},
			fileExists:  true,
			wantContain: []string{"must use https://"},
		},
		{
			description: "uppercase https scheme is valid",
			config:      conjurapi.Config{ApplianceURL: "HTTPS://conjur.example.com", Account: "dev"},
			fileExists:  true,
		},
		{
			description: "scheme-less host:port with a certificate resolves to https",
			config:      conjurapi.Config{ApplianceURL: "conjur.example.com:8443", Account: "dev", SSLCert: "pem"},
			fileExists:  true,
		},
		{
			description: "scheme-less host:port without a certificate would use http",
			config:      conjurapi.Config{ApplianceURL: "conjur.example.com:8443", Account: "dev"},
			fileExists:  true,
			wantContain: []string{"must use https://"},
		},
		{
			description: "every problem is listed in one message",
			config:      conjurapi.Config{ApplianceURL: "http://conjur.example.com"},
			fileExists:  true,
			wantContain: []string{"CONJUR_ACCOUNT", "must use https://"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			err := validateConfig(tc.config, testConjurrcPath, tc.fileExists)

			if len(tc.wantContain) == 0 {
				require.NoError(t, err)
				return
			}
			assertConfigInvalid(t, err, tc.wantContain...)
			assertOpaque(t, err)
			for _, absent := range tc.wantAbsent {
				assert.NotContains(t, err.Error(), absent)
			}
		})
	}
}

func TestValidateAuthnURL(t *testing.T) {
	t.Run("uppercase https is accepted", func(t *testing.T) {
		assert.NoError(t, validateAuthnURL("HTTPS://conjur.example.com/authn-k8s/prod"))
	})

	t.Run("https is accepted", func(t *testing.T) {
		assert.NoError(t, validateAuthnURL("https://conjur.example.com/authn-k8s/prod"))
	})

	t.Run("http is rejected without echoing the URL", func(t *testing.T) {
		err := validateAuthnURL("http://conjur.example.com/authn-k8s/prod")

		assertConfigInvalid(t, err, "CONJUR_AUTHN_URL", "must use https://")
		assertOpaque(t, err)
		assert.NotContains(t, err.Error(), "conjur.example.com")
	})
}

func TestConjurrcExists(t *testing.T) {
	dir := t.TempDir()
	present := filepath.Join(dir, "conjurrc")
	require.NoError(t, os.WriteFile(present, []byte("account: dev\n"), 0600))

	assert.True(t, conjurrcExists(present))
	assert.False(t, conjurrcExists(filepath.Join(dir, "absent")))
}
