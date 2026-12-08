# keychain_provider tests

The OS X Keychain Provider is meant for interactive use by a user. In production,
it will open a confirmation dialog at least once to request access to the
keychain for Secretless.

The tests are captured in [keychain_provider_test.go](keychain_provider_test.go).

To run the test locally if you are working on a Mac, just run

```
./test
```

from this directory. The `test` script both prepares your local environment by
adding secrets to your OSX Keyring and runs the tests against the Keyring. It's
necessary for the Secrets to be added in the same process where the tests are
run because the keychain automatically trusts (to read a secret) the process
that writes a secret. Without this a user would need to confirm a keychain
prompt at least once before a secret read is permitted.

To independently clean up any test fixtures you can run `./stop`.

## Pre-release gate (IT-08, IT-09)

There is no macOS CI runner, so these run by hand on Mac hardware before a
release is cut:

```
go test -v -count=1 ./test/providers/keychain/... -run 'TestIT0[89]'
```

- `TestIT08_BinarySafeRetrieval` checks that items containing NUL bytes come
  back byte-for-byte.
- `TestIT09_MissingItem` checks that a missing item is reported as
  `ErrCredentialMissing` with a `security add-generic-password` hint.

The tests write temporary items to your login keychain and delete them when
they finish, even on failure. A lookup that hangs for 10 seconds fails the test:
it means macOS is asking for keychain access.

Record pass or fail, the macOS version and `arm64` or `amd64` in the release
checklist.
