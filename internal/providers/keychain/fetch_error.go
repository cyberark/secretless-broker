package keychain

import (
	"fmt"
	"strings"

	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
)

// errSecItemNotFound is the OSStatus returned by SecItemCopyMatching when no
// keychain item matches the query (Security/SecBase.h). It is hardcoded rather
// than taken from cgo so that the mapping below builds, and is tested, on every
// platform. A compile-time guard in osx.go fails the darwin build if this value
// drifts from Security.framework.
const errSecItemNotFound = -25300

// newFetchError maps the OSStatus of a failed SecItemCopyMatching lookup to a
// *CredentialFetchError. Neither the OSStatus nor the OS description is put in
// the message, so no OS error codes or raw OS strings cross the provider
// boundary. A new error is returned on every call.
func newFetchError(service, account string, status int) error {
	if status == errSecItemNotFound {
		return &providererrors.CredentialFetchError{
			Code:     providererrors.ErrCredentialMissing,
			Provider: "keychain",
			Message: fmt.Sprintf(
				"keychain item with service '%s' and account '%s' was not found; "+
					"add it with: security add-generic-password -s %s -a %s -w",
				service, account, shellQuote(service), shellQuote(account),
			),
		}
	}

	return &providererrors.CredentialFetchError{
		Code:     providererrors.ErrRetrieveFailed,
		Provider: "keychain",
		Message: fmt.Sprintf(
			"keychain lookup for service '%s' and account '%s' failed; "+
				"check that the keychain is unlocked and that "+
				"secretless-broker is allowed to access the item",
			service, account,
		),
	}
}

// shellQuote single-quotes s so the remediation command can be pasted into a
// shell as-is, even when s contains a single quote.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
