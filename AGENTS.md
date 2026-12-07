# go.mod — Restore CyberArk `latest` Replace Directives After `go mod tidy`

`go mod tidy` replaces `latest` pseudo-version tokens with a resolved semver in
`replace` directives. Any `github.com/cyberark/…` module with a `replace`
directive carries a `// DO NOT EDIT` comment — the automated release pipeline
reads the `latest` token and resolves it at release time. **Never leave a
pinned version in these lines**, including any new CyberArk module added in the
future.

## Rule — every `go mod tidy` invocation

Immediately after running `go mod tidy`, run the restore one-liner, then verify
before proceeding:

```sh
sed -i '' -E \
  's|(replace github\.com/cyberark/[^ ]+ => github\.com/cyberark/[^ ]+) v[^ ]+|\1 latest|' \
  go.mod
```

```sh
# Verify — every line must end with `latest`
grep 'cyberark' go.mod | grep '^replace'
```

## What not to do

- Do **not** commit `go.mod` with a pinned version on any CyberArk replace line.
- Do **not** skip this step even if `go mod tidy` reports no changes — tidy
  silently rewrites `latest` to the resolved version without printing a diff.

# HTTP connector — response header redaction (threat T4)

The HTTP connector redacts injected credential values from **response
headers only** (`internal/plugin/connectors/http/header_redactor.go`; decision
record `adr/0001-redact-response-headers-only.md`; see also ADRs 0002 and
0003 in `adr/`). Response bodies are never inspected: body reflection is an
accepted residual risk, so T4 is *partially* mitigated. Do not describe it as
fully mitigated.

Invariants to keep when editing this code:

- Wherever the docs say bodies are not redacted (README, ADR 0001,
  CHANGELOG), keep this sentence: to reduce body-reflection exposure,
  **scope** `authenticateURLsMatching` to the endpoints the agent needs.

- Never log a credential value, a fragment of one, or the name of a dropped
  header. A header name that matched contains credential material.
- Never rewrite or drop a framing header (`Content-Length`,
  `Transfer-Encoding`, `Content-Encoding`, `Trailer`, `Connection`).
- Build the redactor per request and `Zeroize()` it in the same defer scope as
  `ZeroizeCredentials`. Do not cache pattern sets across requests.
- Do not touch the body, `Content-Length`, `Accept-Encoding` or `Range`. The
  body path is a plain `io.Copy`.
- A connector that combines credentials the way `basicauth` does needs its
  combined form added as an extra pattern, as the Basic pair is.
- Use dummy, low-entropy values in tests. Never a real secret.
