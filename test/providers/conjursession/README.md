# Conjur provider stored session tests

IT-02: the Conjur provider in the environment mode (P4), with no Conjur
authentication settings in the environment, uses an active OIDC session stored
by `conjur login`, against a Conjur OSS server.

Conjur runs with the `authn-oidc/idp` authenticator enabled, against a Keycloak
server (the `keycloak` service), configured as in Conjur's own OIDC tests.
`./start` defines the client `conjurClient` and the user `alice` in it, with
`keycloak/setup`, which is modelled on `ci/oauth/keycloak` in the Conjur
repository. The image is the one Conjur's tests use, from the internal registry.

## TestConjur_Provider_OIDCLogin

The session comes from a real OIDC login: the test asks Conjur for the
authorization URL, signs in as `alice` on Keycloak's login page to get an
authorization code, and has Conjur exchange it for a Conjur access token, which
it stores in `~/.netrc` as `conjur login` does. The test reaches Keycloak as
`keycloak:8080`, the name Conjur knows it by, even from the host (`OIDC_IDP_URL`
says where it is published), because Keycloak puts the host of a request in the
ID tokens it issues and Conjur checks that. This version of Keycloak doesn't
support PKCE, so the test leaves the code challenge out of the authorization
URL, as Conjur's tests do. The test checks that the provider:

1. Reports `auth_failed`, telling the operator to run `conjur login`, while no
   session is stored.
2. Provides a secret once a session is stored, without a restart.
3. Leaves the stored session in `~/.netrc` unchanged.
4. Reports `auth_failed`, telling the operator to run `conjur login`, when the
   session expires while the provider is running, and provides again once the
   operator has logged in again, without a restart. The login for this step
   gets a Conjur access token that lives for 5 seconds (the authenticator's
   `token-ttl`), so the session really expires. The SDK then tries to refresh
   it, replaying the empty authorization code it has stored, and Conjur
   answers 400 (`CONJ00009E`). That can't be told from a bad request by its
   status, so the provider treats a failed refresh of the token as a rejected
   session. The provider never writes the session, also when it fails.

## TestConjur_Provider_StoredOIDCSession

The same checks with a session made from an API key instead of an OIDC login,
and an expiry made by changing the token's issue time.

Neither test makes the provider refresh a session: it can't, since the refresh
needs an authorization code that is single-use, and the provider only reads
what `conjur login` stored.

## TLS

The Conjur provider only talks to an `https://` appliance URL, and Conjur OSS
serves plain HTTP. `./start` generates a throwaway certificate in
`conjur-tls-certs/` (git-ignored, removed by `./stop`) and starts an nginx
service, `conjur-tls`, that terminates TLS in front of Conjur. The tests reach
Conjur at `CONJUR_APPLIANCE_URL` (`https://conjur-tls`) and trust the
certificate through `CONJUR_CERT_FILE`.

## Running

```sh
./start      # start Conjur and write .env
./test       # run the test in the secretless-dev container
./test -l    # ... with the local repository mounted
./stop
```

The tests are tagged `integration`. To run them from the host instead, after
`./start`:

```sh
go test -tags integration -v ./test/providers/conjursession
```
