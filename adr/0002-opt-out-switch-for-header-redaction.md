---
status: accepted
---

# Header redaction is on by default, with an operator opt-out

Redaction is on unless `redactResponseHeaders: false` is set (v2, v1 and CRD
configs). Turning it off logs a `[SECURITY]` startup warning and swaps in a
no-op redactor, so no secret-derived buffers are built. The Go field is
inverted (`DisableResponseHeaderRedaction`) so that a service built without it
still redacts.

The opt-out exists because redaction can break a backend that legitimately
echoes a header value, and a public config key is hard to remove later. It is
not a defense: anyone who can edit the configuration can set it, until
configuration integrity controls land.

## Considered Options

- No opt-out: rejected, it leaves operators no way out of a false positive.
- Opt-in redaction: rejected, an unprotected default is the worse failure.
