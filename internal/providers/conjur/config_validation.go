package conjur

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/cyberark/conjur-api-go/conjurapi"
)

// conjurrcPath returns the path of the .conjurrc file that conjurapi.LoadConfig
// reads: the file named by CONJURRC, else ~/.conjurrc. It is empty if neither
// can be determined.
func conjurrcPath() string {
	if path := os.Getenv("CONJURRC"); path != "" {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".conjurrc")
}

// conjurrcExists reports whether the .conjurrc file at path exists. A file that
// exists but cannot be read is reported by classifyLoadError, not here.
func conjurrcExists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// classifyLoadError turns an error from conjurapi.LoadConfig into the
// CredentialFetchError that tells the operator what to fix. LoadConfig ignores
// a missing .conjurrc, so the error is either a file that cannot be read or
// content that cannot be parsed. The error itself is classified rather than the
// file being read again, so there is no gap between the check and the read.
func classifyLoadError(err error, path string) error {
	if errors.Is(err, fs.ErrPermission) {
		return newConfigUnreadableError(path)
	}
	return newConfigYAMLError(path)
}

// validateConfig reports every problem in a loaded configuration that would
// stop the provider from reaching Conjur: a missing appliance URL or account,
// and an appliance URL whose scheme is not https (see usesHTTPS). fileExists says
// whether a .conjurrc was found, because without one the operator has to be
// told where it was looked for. A missing .conjurrc is not an error by itself,
// since the configuration may come entirely from the environment.
func validateConfig(config conjurapi.Config, path string, fileExists bool) error {
	var problems []string

	if config.ApplianceURL == "" {
		problems = append(problems, "missing appliance URL (appliance_url in "+displayPath(path)+" or CONJUR_APPLIANCE_URL)")
	} else if !usesHTTPS(config) {
		problems = append(problems, "appliance URL must use https:// "+
			"(include the scheme in appliance_url or CONJUR_APPLIANCE_URL, "+
			"or set CONJUR_SSL_CERTIFICATE or CONJUR_CERT_FILE)")
	}
	if config.Account == "" {
		problems = append(problems, "missing account (account in "+displayPath(path)+" or CONJUR_ACCOUNT)")
	}

	if len(problems) == 0 {
		return nil
	}
	return newConfigProblemsError(path, fileExists, problems)
}

// usesHTTPS reports whether requests to the appliance URL will use https. The
// scheme is read from the raw URL, because that is what conjurapi sends
// requests to. Config.BaseURL() is not used: it matches "http" case-sensitively,
// so "HTTP://host" with a certificate set becomes "https://HTTP://host" and
// would look like https while the request goes out over http. A URL without a
// scheme is https only if a certificate is configured.
func usesHTTPS(config conjurapi.Config) bool {
	if scheme, _, found := strings.Cut(config.ApplianceURL, "://"); found {
		return strings.EqualFold(scheme, "https")
	}
	return config.IsHttps()
}

// validateAuthnURL reports a CONJUR_AUTHN_URL that is not https://. It is only
// meaningful in the Kubernetes authenticator mode, the one that uses the URL.
func validateAuthnURL(authnURL string) error {
	if !strings.HasPrefix(strings.ToLower(authnURL), "https://") {
		return newAuthnURLError()
	}
	return nil
}

// displayPath is the .conjurrc path as shown to the operator.
func displayPath(path string) string {
	if path == "" {
		return "~/.conjurrc"
	}
	return path
}
