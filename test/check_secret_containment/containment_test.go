package containment_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptPath returns the absolute path to bin/check-secret-containment, resolved
// relative to this test file regardless of where `go test` is invoked from.
func scriptPath(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller failed")
	script := filepath.Join(filepath.Dir(file), "..", "..", "bin", "check-secret-containment")
	_, err := os.Stat(script)
	require.NoError(t, err, "bin/check-secret-containment not found at %s", script)
	return script
}

func writeGoFile(t *testing.T, dir, relPath, content string) {
	t.Helper()
	full := filepath.Join(dir, relPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
}

// run executes the check script in dir with optional extra environment
// variables and returns its combined output and the exit error (nil on exit 0).
func run(t *testing.T, dir string, env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", scriptPath(t))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// repoWith returns a temp repo holding a compliant Conjur provider plus the
// given extra files (path => content).
func repoWith(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	writeGoFile(t, dir, "internal/providers/conjur/provider.go", conjurProviderFile)
	for path, content := range files {
		writeGoFile(t, dir, path, content)
	}
	return dir
}

// conjurProviderFile imports conjurapi inside the adapter, co-locates
// WithDefaultCredentialStorageMode with LoadConfig, and logs nothing.
const conjurProviderFile = `package conjur

import "github.com/cyberark/conjur-api-go/conjurapi"

func loadCfg(setter func(conjurapi.CredentialStorageMode)) (conjurapi.Config, error) {
	setter(conjurapi.CredentialStorageModeReadOnly)
	return conjurapi.LoadConfig()
}

func WithDefaultCredentialStorageMode(m conjurapi.CredentialStorageMode) {}
`

// providerWithCall wraps a single statement in a provider function that has a
// secret variable in scope.
func providerWithCall(stmt string) string {
	return `package x

import (
	"fmt"
	"io"
	"log"
	"os"
)

var _ = os.Stderr

func f(secret []byte, id string, w io.Writer) {
	` + stmt + `
}
`
}

func TestCleanCode_Passes(t *testing.T) {
	out, err := run(t, repoWith(t, nil))
	assert.NoError(t, err, "expected clean codebase to pass; output:\n%s", out)
	assert.Contains(t, out, "OK: all secret-containment checks passed.")
}

func TestEmptyRepo_Passes(t *testing.T) {
	out, err := run(t, t.TempDir())
	assert.NoError(t, err, "a repo without internal/, pkg/ or cmd/ must pass; output:\n%s", out)
	assert.Contains(t, out, "OK: all secret-containment checks passed.")
}

// A grep that rejects --include (as BusyBox grep does) must fail the script
// rather than look like a scan with no matches.
func TestGrepError_FailsClosed(t *testing.T) {
	realGrep, err := exec.LookPath("grep")
	require.NoError(t, err)
	binDir := t.TempDir()
	writeGoFile(t, binDir, "grep", `#!/bin/sh
for arg in "$@"; do
	case "$arg" in --include*) echo "grep: unrecognized option: $arg" >&2; exit 2 ;; esac
done
exec `+realGrep+` "$@"
`)
	require.NoError(t, os.Chmod(filepath.Join(binDir, "grep"), 0o755))

	out, err := run(t, repoWith(t, nil), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.Error(t, err, "expected exit non-zero when grep fails; output:\n%s", out)
	assert.Contains(t, out, "failed with exit code 2")
	assert.NotContains(t, out, "OK: all secret-containment checks passed.")
}

func TestOI3Boundary_ImportOutsideAdapter_Fails(t *testing.T) {
	for name, tc := range map[string]struct{ path, src string }{
		"internal": {"internal/other/bad.go", `package other

import "github.com/cyberark/conjur-api-go/conjurapi"

var _ conjurapi.Config
`},
		"pkg": {"pkg/client/client.go", `package client

import "github.com/cyberark/conjur-api-go/conjurapi"

var _ conjurapi.Config
`},
		"cmd": {"cmd/secretless-broker/main.go", `package main

import "github.com/cyberark/conjur-api-go/conjurapi"

var _ conjurapi.Config
`},
		"repo root": {"main.go", `package main

import "github.com/cyberark/conjur-api-go/conjurapi"

var _ conjurapi.Config
`},
		"examples": {"examples/demo/main.go", `package main

import "github.com/cyberark/conjur-api-go/conjurapi"

var _ conjurapi.Config
`},
		"third_party": {"third_party/lib/lib.go", `package lib

import "github.com/cyberark/conjur-api-go/conjurapi"

var _ conjurapi.Config
`},
		"test file outside test/": {"internal/other/other_test.go", `package other

import "github.com/cyberark/conjur-api-go/conjurapi"

var _ conjurapi.Config
`},
		"aliased import": {"internal/other/bad.go", `package other

import capi "github.com/cyberark/conjur-api-go/conjurapi"

var _ capi.Config
`},
		"subpackage import": {"internal/other/bad.go", `package other

import "github.com/cyberark/conjur-api-go/conjurapi/response"

var _ *response.ConjurError
`},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := run(t, repoWith(t, map[string]string{tc.path: tc.src}))
			require.Error(t, err, "expected exit non-zero; output:\n%s", out)
			assert.Contains(t, out, "FAIL: conjur-api-go imported outside internal/providers/conjur/")
			assert.Contains(t, out, tc.path)
		})
	}
}

func TestOI3Boundary_TestDirExcluded_Passes(t *testing.T) {
	out, err := run(t, repoWith(t, map[string]string{"test/providers/conjur/fixture_test.go": `package conjur

import "github.com/cyberark/conjur-api-go/conjurapi"

var _ conjurapi.Config
`}))
	assert.NoError(t, err, "test/ is exempt from the OI-3 boundary; output:\n%s", out)
}

func TestOI3Boundary_NameInCommentOnly_Passes(t *testing.T) {
	out, err := run(t, repoWith(t, map[string]string{"internal/other/doc.go": `package other

// Errors are opaque here; see conjurapi.Config in the Conjur provider.
`}))
	assert.NoError(t, err, "a comment naming conjurapi is not an import; output:\n%s", out)
}

func TestStorageModeColocation_LoadConfigWithoutSetter_Fails(t *testing.T) {
	out, err := run(t, repoWith(t, map[string]string{"internal/providers/conjur/extra.go": `package conjur

import "github.com/cyberark/conjur-api-go/conjurapi"

func loadRaw() (conjurapi.Config, error) {
	return conjurapi.LoadConfig()
}
`}))
	require.Error(t, err, "expected exit non-zero for missing setter; output:\n%s", out)
	assert.Contains(t, out, "internal/providers/conjur/extra.go calls conjurapi.LoadConfig() without WithDefaultCredentialStorageMode")
}

func TestStorageModeColocation_TestFilesExcluded_Passes(t *testing.T) {
	out, err := run(t, repoWith(t, map[string]string{"internal/providers/conjur/provider_test.go": `package conjur

import "github.com/cyberark/conjur-api-go/conjurapi"

func init() {
	_, _ = conjurapi.LoadConfig()
}
`}))
	assert.NoError(t, err, "test files must be excluded from check 2; output:\n%s", out)
}

func TestSecretLogging_SecretPassedToCall_Fails(t *testing.T) {
	for _, stmt := range []string{
		`log.Printf("got secret: %s", secret)`,
		`log.Println(secret)`,
		`log.Fatal(secret)`,
		`log.Fatalf("retrieved: %s", secret)`,
		`_ = fmt.Sprintf("value=%s", secret)`,
		`_ = fmt.Sprint(secret)`,
		`fmt.Fprintf(os.Stderr, "%s", secret)`,
		`fmt.Fprintln(w, secret)`,
		`log.Printf("%s", string(secret))`,
	} {
		t.Run(stmt, func(t *testing.T) {
			out, err := run(t, repoWith(t, map[string]string{"internal/providers/x/bad.go": providerWithCall(stmt)}))
			require.Error(t, err, "expected exit non-zero; output:\n%s", out)
			assert.Contains(t, out, "FAIL: secret variable found in log/fmt call")
		})
	}
}

func TestSecretLogging_NoSecretValueLogged_Passes(t *testing.T) {
	for _, stmt := range []string{
		`log.Printf("retrieved variable %s", "db/password")`,
		`log.Printf("retrieving secret %s", id)`,
		`log.Printf("a \"secret\" value for %s", id)`,
		"log.Printf(`raw secret for %s`, id)",
		`log.Printf("retrieving %s", id) // never log the secret`,
		`log.Printf("%s", secretName(id))`,
	} {
		t.Run(stmt, func(t *testing.T) {
			out, err := run(t, repoWith(t, map[string]string{"internal/providers/x/ok.go": providerWithCall(stmt)}))
			assert.NoError(t, err, "expected no secret-logging violation; output:\n%s", out)
		})
	}
}

func TestSecretLogging_TestFilesExcluded_Passes(t *testing.T) {
	out, err := run(t, repoWith(t, map[string]string{
		"internal/providers/x/provider_test.go": providerWithCall(`log.Printf("test secret: %s", secret)`),
	}))
	assert.NoError(t, err, "test files must be excluded from check 3; output:\n%s", out)
}

func TestSecretLogging_OutsideProviders_Passes(t *testing.T) {
	out, err := run(t, repoWith(t, map[string]string{
		"internal/other/svc.go": providerWithCall(`log.Printf("debug value: %s", secret)`),
	}))
	assert.NoError(t, err, "check 3 is scoped to internal/providers/; output:\n%s", out)
}

func TestMultipleViolations_AllReported(t *testing.T) {
	out, err := run(t, repoWith(t, map[string]string{
		"internal/other/bad.go": `package other

import "github.com/cyberark/conjur-api-go/conjurapi"

var _ conjurapi.Config
`,
		"internal/providers/y/bad.go": providerWithCall(`log.Println(secret)`),
	}))
	require.Error(t, err, "expected exit non-zero for multiple violations; output:\n%s", out)
	assert.Contains(t, out, "conjur-api-go imported outside")
	assert.Contains(t, out, "secret variable found in log/fmt call")
	assert.Contains(t, out, "2 secret-containment check(s) failed")
}
