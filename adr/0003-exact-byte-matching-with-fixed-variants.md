---
status: accepted
---

# Match credentials by exact bytes across a fixed set of variants

The redactor matches each credential value as raw bytes, standard and URL-safe
base64 (padded and unpadded), and percent-encoding, plus the base64 forms of
the Basic `user:pass` pair. Unpadded forms are included because JWTs and URL
parameters conventionally drop the `=` padding. Matching is exact and case-sensitive for header values and
case-insensitive for header names. There is no length floor; short values only
trigger a once-per-key warning.

A backend that reflects a credential in any other encoding (hex, double
encoding, percent-encoded base64 padding such as `%3D`, a derived signature) is
not caught. That is an accepted residual risk:
a wider set costs per-request scan time and raises false positives on short
values, and derived values such as SigV4 signatures are not credentials.

## Considered Options

- Normalise and decode headers before matching: rejected for cost and for the
  false-positive risk.
- Add JSON-escaped forms: rejected, they only occur in bodies, which are out
  of scope (ADR 0001).
