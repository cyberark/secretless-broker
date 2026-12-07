# IT-07 (authn-jwt variant): cached token during an authenticator partition

The same behaviour as [`../conjurk8s`](../conjurk8s), without a Kubernetes
cluster. The Conjur provider runs the same login and token-refresh code for the
authn-jwt and authn-k8s authenticators, so this test uses authn-jwt, which needs
no cluster: docker compose, as for [`../conjurerrors`](../conjurerrors).

What it checks is described in `../conjurk8s/README.md`; only the
authenticator differs.

## How it runs

```sh
./start   # Conjur (OSS, authn-jwt/it07 enabled), Postgres and a TLS front end
./test    # go test -race -tags integration -run TestIT07 in secretless-dev
./stop
```

- The test generates an RSA key, registers the public key (a JWKS) and the
  issuer with the authenticator through the admin API, and signs a JWT for the
  host `jwt-apps/it07` with it. `conjur.yml` holds the authenticator's policy.
- The provider logs in with that JWT (`JWT_TOKEN_PATH`) through the in-process
  proxy that the test blocks later, and writes its access token to
  `/run/conjur/access-token`, a tmpfs of the `test` service.
- Access tokens expire after 5 seconds: `CONJUR_HOST_AUTHORIZATION_TOKEN_TTL`
  in `docker-compose.yml`, which must match `hostTokenTTL` in the test.
  authn-jwt ignores the authenticator's own `token-ttl` variable.
- The host needs an annotation `authn-jwt/it07/sub`, or Conjur rejects the login
  ("Role must have at least one relevant annotation").

Locally on an arm64 machine, `bin/build` builds an amd64 `secretless-dev`. Run
`TEST_IMAGE=<an arm64 secretless-dev image> ./test -l` to use another image,
with the repository mounted.

## Differences from the kind test

- No cluster, no pod identity check: Conjur trusts any JWT signed with the
  registered key. The kind test exercises authn-k8s itself (CSR, certificate
  injection, mutual TLS), this one doesn't.
- Much faster and lighter: seconds, no kind or Helm.
