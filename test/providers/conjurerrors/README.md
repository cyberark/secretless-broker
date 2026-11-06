# Conjur provider error tests

IT-03 to IT-06: the Conjur provider, authenticating with an API key as the host
`secretless`, against a Conjur OSS server. Each error test checks the
`CredentialFetchError` code and that its message contains the remediation hint
and nothing of the error the SDK returns for the same request.

The policy, `conjur.yml`, defines a `granted` and a `denied` policy branch, each
with a `db-password` variable. The host may fetch `granted/db-password`, but
only has `read` on `denied/db-password`.

## TestIT03_ConjurUnreachable

The TLS front end of Conjur (`conjur-tls`) is also attached, as `conjur2`, to the
`blocked` network, which the test service isn't attached to. `./start` checks
that Conjur works at `https://conjur2` on that network, so the provider, pointed at it, fails only
because of the network rule: Docker's DNS has no record of the name on the test
service's network. The provider reports `retrieve_failed`, telling the operator
to check the URL and network or VPN connectivity. A service using another
provider resolves from the same resolver, and the same variable is provided
from the endpoint that isn't blocked.

## TLS

The Conjur provider only talks to an `https://` appliance URL, and Conjur OSS
serves plain HTTP. `./start` generates a throwaway certificate in
`conjur-tls-certs/` (git-ignored, removed by `./stop`) that names `conjur-tls`,
`localhost` and `conjur2`, and starts an nginx service, `conjur-tls`, that
terminates TLS in front of Conjur. The tests trust the certificate through
`CONJUR_CERT_FILE`.

## TestIT04_VariableNotFound

`missing/db-password` doesn't exist: `credential_missing`, telling the operator
to check the variable path.

## TestIT05_AccessDenied

`denied/db-password` without the `execute` privilege: `retrieve_failed`, telling
the operator to fix Conjur policy. `granted/db-password`, requested together
with it, is provided.

## TestIT06_TokenExpiry

Conjur issues host access tokens that live for 5 seconds
(`CONJUR_HOST_AUTHORIZATION_TOKEN_TTL`). The test lets the provider's token
expire, checks that Conjur rejects a token issued after it, and checks that the
provider still provides, as the SDK logs in again with the API key.

## Running

```sh
./start      # start Conjur and write .env
./test       # run the tests in the secretless-dev container
./test -l    # ... with the local repository mounted
./stop
```

The tests are tagged `integration`. To run them from the host instead, after
`./start`:

```sh
go test -race -tags integration -v ./test/providers/conjurerrors -run "TestIT0[3-6]"
go test -race -tags integration -v ./test/providers/conjurerrors -run "TestIT1[23]"
```

IT-12 and IT-13 (`conjur_relay_test.go`) run the broker in-process against the
same Conjur. IT-12 checks that a fetched value appears in no log output, plain or
URL-, path-, or base64-encoded. IT-13 cuts a TCP proxy between the broker and Conjur after startup,
and checks that the HTTP client gets a structured 502 rather than a reset.
