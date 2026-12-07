# Generic HTTP Authentication

Secretless comes with built-in HTTP connectors that let you to connect to
services like AWS, or any service that uses Basic authentication.  But what if
you want to connect to a service that Secretless has no connector for?

The Generic HTTP connector can help you.  

It can inject any credential you want directly into any HTTP header.  You
define the header name and the credential you want injected.  You can even
concatenate credentials together, or encode them in base64.

## End User Documentation

Using the Generic HTTP connector is just a matter of configuring your
`secretless.yml`.

It's easiest to learn how this works by example.

### Example Configurations

We'll start with two example configurations, and then explain each of the
relevant details.

#### Header with single credential

Here's an simple example configuration for a fictional "Example Service" that
requires an single API key credential in a header called `X-ApiKey`.

```yaml
version: 2
services:
  my_example_service:
    connector: generic_http
    listenOn: tcp://localhost:8080
    credentials:
      apikey:
        from: conjur
        get: my-services-api-key  # the id of your API key within conjur
    config:
      credentialValidations:
        apikey: '^[A-Z0-9]+$'     # valid API keys consist of uppercase letters
      headers:                    # and digits only
        "X-ApiKey": "{{ .apikey }}"
      forceSSL: true
      upstreamURL: "https://api.example.com"  # pin the upstream destination
      authenticateURLsMatching:
        - ^http                   # apply this connector to all requests
```

#### Reimplementing Basic Authentication

Of course, if you needed Basic Authentication in a real application, you'd use
the built-in `basic_auth` connector.  But the Generic HTTP connector is
powerful enough to provide the same functionality, and it's instructive to see
how it _could_ be done:

```yaml
version: 2
services:
  service_requiring_basic_auth:
    connector: generic_http
    listenOn: tcp://localhost:8080
    credentials:
      username:
        from: conjur
        get: someuser
      password:
        from: conjur
        get: somepassword
      address:
        from: conjur
        get: address
    config:
      credentialValidations:
        username: '[^:]+'    # username cannot contain a colon
      headers:
        Authorization: "Basic {{ printf \"%s:%s\" .username .password | base64 }}"
      queryParams:
        location: "{{ .address }}"
      forceSSL: true
      authenticateURLsMatching:
        - ^http
```

### How It Works

The two important features to note are the `headers` and
`credentialValidations` sections of the `config`:

#### `headers`

This is the key section.

The _names_ of the headers are defined by the yaml keys.  In the examples
above, these header names are `X-ApiKey` and `Authorization`, respectively.

The header _values_ are defined using a [Go text
template](https://golang.org/pkg/text/template/), as defined in the
`text/template` package.

You can refer to your credentials in this template using the credential name
preceded by a `.` (eg, `.username` and `.password` refer to the credentials
`username` and `password`). At runtime, Secretless will replace these
credential references with your real credentials.

As you can see in the Basic auth example, the `text/template` package has
powerful transformation features.  You can use `printf` for formatting and
compose functions using pipes `|`.  See the text template package docs linked
above for detailed information on these and other features.

### `queryParams`

Like `headers`, this is another key section. The `queryParams` section
is used to generate a query string, which is appended to your existing URL
without replacing any existing query parameters.

The _keys_ of the queryParams are defined by the yaml keys.  In the examples
above, the query parameter key is `location`.

The query parameter _values_ are defined using a [Go text
template](https://golang.org/pkg/text/template/), as defined in the
`text/template` package.

In the above example, let us say that your request URL looks like the following,

```http
http://anything.com/foo?fruit=apple
```

After proxying through secretless, your request URL would look like the following,

```http
http://anything.com/foo?location=valueofaddress&fruit=apple
```

You can refer to your credentials in this template using the credential name
preceded by a `.` (eg, `.address` will refer to the credential
`address`). At runtime, Secretless will replace these
credential references with your real credentials.

As you can see in the Basic auth example, the `text/template` package has
powerful transformation features.  You can use `printf` for formatting and
you can compose functions using pipes `|`.  See the text template package docs linked
above for detailed information on these and other features.

### `oauth1`

Like `headers` this is another key section. The `oauth1` section is used to generate
an OAuth1 `Authorization` header.

**Note: Declaring an `Authorization` header in the `config`
 while `oauth1` is present will throw an error:
 `authorization header already exists, cannot override header`**

There are four required _keys_ for the `oauth1` section which are as follows:

1. `consumer_key` - A value used by the consumer to identify itself to
   the service provider.
1. `consumer_secret` - A secret used by the consumer to establish ownership
   of the consumer key.
1. `token` - A value used by the consumer to gain access to the protected
   resources on behalf of the user, instead of using the user’s service
   provider credentials.
1. `token_secret` - A secret used by the consumer to establish ownership of
   a given token.

The oauth1 _values_ are defined using a [Go text
template](https://golang.org/pkg/text/template/), as defined in the
`text/template` package.

You can refer to your credentials in this template using the credential name
preceded by a `.` (e.g. `.consumer_key` and `.token` refer to the credentials
`consumer_key` and `token`). At runtime, Secretless will replace these
credential references with your real credentials.

For instance:

```yaml

version: 2
services:
  oauth1-service:
    connector: generic_http
    listenOn: tcp://localhost:8080
    credentials:
      consumer_key:
        from: conjur
        get: somekey
      consumer_secret:
        from: conjur
        get: someconsumersecret
      token:
        from: conjur
        get: sometoken
      token_secret:
        from: conjur
        get: sometokensecret
    config:
      oauth1:
        consumer_key: "{{ .consumer_key }}"
        consumer_secret: "{{ .consumer_secret }}"
        token: "{{ .token }}"
        token_secret: "{{ .token_secret }}"
      forceSSL: true
      authenticateURLsMatching:
        - ^http
```

#### `credentialValidations`

This section lets you use regular expressions to define validations for the
header values.  

For example, in the first example above, the line:

```yaml
apikey: '^[A-Z0-9]+$'
```

tells us that we expect the `apikey` to consist solely of uppercase letters and
digits.  If this rule is violated at runtime, Secretless will log an
appropriate error.

### `authenticateURLsMatching`

Each HTTP connector service defines one or more regular expressions that
identify which request URLs the service should handle. A request is only
processed when at least one pattern on a configured service matches somewhere
in its full URL string. Patterns are unanchored, so use `^` and `$` to pin
them.

**Requests that match no configured pattern are rejected with HTTP 403** and
are not forwarded.

Regular expressions used with this setting should be **as specific as possible**
in order to avoid forwarding requests to unintended backends.

### `upstreamURL` (**Strongly Recommended**)

`upstreamURL` is a security control that pins the destination of all
credentialed requests to a single, operator-configured upstream host. When set,
Secretless validates the scheme and host of every incoming request against the
configured upstream **before** retrieving credentials. Requests where either the
scheme or host does not match are rejected with HTTP 403 — no credentials are
fetched, injected, or forwarded.

**Without this control**, a client that can reach the Secretless listener can
set an attacker-controlled host in the request URL. Secretless will inject
credentials into that request and forward it, delivering the backend
credential verbatim to the attacker. This is possible even when
`authenticateURLsMatching` is configured, because many regex patterns can be
bypassed via subdomain suffix or anchor omission.

A startup warning is emitted when an HTTP connector is configured without
`upstreamURL`. This option will be **required** in a future release.

```yaml
config:
  upstreamURL: "https://api.example.com"
  authenticateURLsMatching:
    - ^http
```

**Format:** A full URL string including scheme and host, e.g.
`https://api.stripe.com` or `https://api.example.com:8443`. The scheme is
required. Configs with a missing scheme or host are rejected at
startup.

### `forceSSL` (defaults to `true`)

`forceSSL` enforces TLS on the broker → upstream connection. When enabled,
Secretless upgrades the request scheme to `https` before
injecting credentials, so the injected `Authorization` header is only ever transmitted over an encrypted connection.
If the upstream does not support TLS, the connection fails and the request is
rejected.

> **Breaking change:** `forceSSL` now defaults to `true`. Previously it defaulted
> to `false`, which allowed the backend credential to be sent to the upstream
> over plaintext `http`, where any passive observer on the broker → upstream
> network path could capture it.

If you intentionally need to talk to a plaintext `http` upstream, you must now
explicitly opt out:

```yaml
config:
  forceSSL: false
```

When `forceSSL: false` is set, Secretless emits a `[SECURITY]` startup warning
so that intentional cleartext credential transmission is visible in logs.

`forceSSL` is also supported on HTTP handlers in v1 file configs and Kubernetes
CRD (`kind: Configuration`) resources, so those deployments have the same
opt-out (`forceSSL: false`) as v2 file configs.

`forceSSL` is also supported on HTTP handlers in v1 file configs and Kubernetes
CRD (`kind: Configuration`) resources, so those deployments have the same
opt-out (`forceSSL: false`) as v2 file configs.

### `redactResponseHeaders` (defaults to `true`)

A backend, or an intermediary such as a proxy or load balancer, can reflect an
injected credential value back in its response. With `redactResponseHeaders`
enabled, Secretless removes the credential from the **response headers** before
they reach the client, so the AI tool and its LLM provider never see it.

- Every match of a credential value is replaced with `[REDACTED]` in every
  value of every header, including `Set-Cookie` and `Location`. A match is the
  raw value, its standard or URL-safe base64 (padded or unpadded), or its
  percent-encoding. For
  Basic authentication the base64 form of the `username:password` pair is
  matched too. Overlapping matches are replaced by a single `[REDACTED]`.
- A header whose *name* contains a match is dropped, unless its whole name is
  a standard HTTP field name (the RFC 7541 Appendix A names, such as
  `Content-Type`, `Set-Cookie` and `Location`). Those headers are kept, but
  their values are still redacted. The match is exact, so `Content-Type-<value>`
  is still dropped.
- `Content-Length`, `Transfer-Encoding`, `Content-Encoding`, `Trailer` and
  `Connection` are never rewritten or dropped, so message framing cannot break.
- Only headers are redacted. A credential reflected in the response body is
  delivered unredacted; **scope**
  [`authenticateURLsMatching`](#authenticateurlsmatching) to reduce the
  exposure. Trailers are not forwarded to the client.
- Secretless logs a `WARN` for each redacted response, naming the service, the
  headers whose values were redacted and a count. It never logs a value, a
  fragment of one, or the name of a dropped header.
- A credential value shorter than eight bytes is still redacted, but is likely
  to match ordinary header text, so Secretless warns once per service and
  credential key.

```yaml
config:
  redactResponseHeaders: false   # opt out; logs a [SECURITY] startup warning
```

`redactResponseHeaders` is also supported on HTTP handlers in v1 file configs
and Kubernetes CRD resources. A value that is not a boolean is a configuration
error.

> **Residual risk: response bodies are not inspected.** A credential value
> reflected in a response *body* reaches the client unredacted. Bodies, and
> headers such as `Content-Length`, `Content-Encoding` and `Range`, pass through
> exactly as without redaction. Treat threat T4 as partially mitigated. See
> `adr/0001-redact-response-headers-only.md`.
>
> To reduce body-reflection exposure, **scope**
> [`authenticateURLsMatching`](#authenticateurlsmatching) to the endpoints the
> agent needs. A request that matches no pattern is rejected with a 403 and is
> not forwarded. Anchor each pattern with `^` (patterns are unanchored, so
> without it a pattern can match anywhere in the URL), and set
> [`upstreamURL`](#upstreamurl-strongly-recommended).
>
> This is hardening for services with a few endpoints, not a full control. It
> does not stop an allowed endpoint from reflecting a credential (for example in
> an error body), and there is no deny list, so it is impractical for broad
> APIs.

> **Note:** anyone who can edit the Secretless configuration can set
> `redactResponseHeaders: false`. Until configuration integrity controls land,
> this is a switch for the operator and not a defense against a same-user
> attacker.

### Limitations

Some HTTP APIs require more involved authentication.  For example, they might
require you to read the HTTP body content and create a hashed signature of it
using a secret key.

For now, the Generic HTTP connector does not support use cases like these,
though it may in the future.

Currently, it can do the following:

- Create a header with any name
- Populate that header with any credential
- Populate that header any combination of credentials and literal strings
- Populate that header any supported transformation of any combination of
  credentials and fixed strings

Basically, you are limited only by what's possible in the Go `text/template`
package, and by the additional functions Secretless makes available.

Currently, the only additonal function beyond the defaults of `text/template`
is `base64`, but we plan to add more and can do so easily.  If there's one
you'd like to see, please create an issue or pull request.

## Developer Documentation

For developers, the `generic` package makes writing new HTTP connectors easy.
You can create a new connector with just a bit of boilerplate and a single
declarative struct to define the Authorization headers.

### Defining your connector

You'll define your generic connector using the `ConfigYAML` type.  Essentially,
`ConfigYAML` lets you use Go code to write the same configuration that
end-users write in `secretless.yml`.  

Let's take a look at the Basic auth connector to see how this works:

```go
// Taken from:
// internal/plugin/connectors/http/basicauth/plugin.go
//
// Also note:
// "NewConnectorConstructor" and "ConfigYAML" are defined in:
// /internal/plugin/connectors/http/generic/external_api.go

newConnector, err := generichttp.NewConnectorConstructor(
  &generichttp.ConfigYAML{
    CredentialValidations: map[string]string{
      "username": "[^:]+",
    },
    Headers: map[string]string{
      "Authorization": "Basic {{ printf \"%s:%s\" .username .password | base64 }}",
    },
  },
)
```

Note how this code exactly mirrors the yaml from the end-user example.  Please
refer to those docs above for an explanation of the `CredentialValidations` and
`Headers` formats.

`ConfigYAML`, then, defines your connector, and `NewConnectorConstructor` is a
convenience function to transform that definition into an `http.Plugin`.

### Adding your connector

While the heart of creating a connector is the `ConfigYAML` definition
described above, it also requires a few pieces of boilerplate.

Refer to the Basic auth connector
(`internal/plugin/connectors/http/basicauth/plugin.go`) as an example when
working through the steps below.

Here are the steps, in detail:

1. Create a new directory for your connector under `/internal/plugin/connectors/http`.
2. Create a `plugin.go` file with an appropriate package name.
3. Write your `PluginInfo()` and `GetHTTPPlugin()` functions.
4. Create a new directory under `/test/connector/http` for your integration tests.
5. Write the integration tests themselves.  Please refer to [our docs for adding new integration tests](
   https://github.com/cyberark/secretless-broker/blob/master/CONTRIBUTING.md#adding-new-integration-tests)
