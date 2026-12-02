---
status: accepted
---

# Redact response headers only; do not inspect bodies

The HTTP connector redacts injected credential values from response headers and passes bodies through byte-for-byte. The earlier body-scanning design (PR #130) cost 17x on 10 MiB text, changed `Accept-Encoding` and `Content-Length` behavior, truncated silently at its decode cap, and needed a long tail of special cases (Range, 206, SSE, compression, integrity headers). Body reflection, the most common form of T4, is therefore an accepted residual risk, reported to the threat-model owner as "T4 partially mitigated". Trailers are out of scope because the proxy does not forward them to the client.

## Considered Options

- Scan text-like bodies with a streaming replacer (PR #130): rejected for cost and behavior change.
- Detect and log body reflection without redacting: rejected, it still pays the scan cost.
- Fail closed (502) on a body match: rejected, it kills the agent's call over one reflected value.
