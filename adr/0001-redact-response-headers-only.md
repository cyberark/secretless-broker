---
status: accepted
---

# Redact response headers only; do not inspect bodies

The HTTP connector redacts injected credential values from response headers and passes bodies through byte-for-byte. The earlier body-scanning design (PR #130) cost 17x on 10 MiB text, changed `Accept-Encoding` and `Content-Length` behavior, truncated silently at its decode cap, and needed a long tail of special cases (Range, 206, SSE, compression, integrity headers). Body reflection, the most common form of T4, is therefore an accepted residual risk, reported to the threat-model owner as "T4 partially mitigated". Trailers are out of scope because the proxy does not forward them to the client.

To reduce body-reflection exposure, **scope** `authenticateURLsMatching` to the endpoints the agent needs (see the "Residual risk" note in `internal/plugin/connectors/http/generic/README.md`). This is hardening for services with a few endpoints, not a full control: it does not stop an allowed endpoint from reflecting a credential, and with no deny list it is impractical for broad APIs.

Follow-up: revisit body redaction (text and JSON content types only, with a size cap, after measuring the cost) or a `denyURLsMatching` setting. The latter is a new config key in v1, v2 and CRD, so it needs a design decision. Reopen sooner if a reflection incident occurs.

## Considered Options

- Scan text-like bodies with a streaming replacer (PR #130): rejected for cost and behavior change.
- Detect and log body reflection without redacting: rejected, it still pays the scan cost.
- Fail closed (502) on a body match: rejected, it kills the agent's call over one reflected value.
