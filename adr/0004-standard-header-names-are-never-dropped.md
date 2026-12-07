---
status: accepted
---

# Never drop a header whose whole name is a standard field name

The redactor drops a response header whose name contains a credential match.
A short or word-like credential value such as `type` or `cookie` would
therefore delete `Content-Type` or `Set-Cookie` from every response.

A header whose whole name is one of the standard field names in the HPACK
static table (RFC 7541 Appendix A, 47 names once the pseudo-headers are left
out) is never dropped for a name match. A backend can only choose among this
fixed, public vocabulary, so such a name carries no credential. The values of
these headers are still redacted. The five framing headers keep their separate,
stronger exemption: they are neither dropped nor rewritten.

Matching is by exact equality on the canonical header name. A name that merely
contains or starts with a standard name, such as `Content-Type-<secret>`, is
not protected and is still dropped.

The list is not exhaustive. A standard name missing from it falls back to the
previous behaviour, so an incomplete list fails safe.

ADR 0003 is unchanged: there is still no length floor on matching.

## Considered Options

- Gate dropping on the length of the credential value: rejected. It needs a
  threshold, and it still lets a long value match an unrelated header name.
- Substring or prefix match against standard names: rejected. It would let
  `Content-Type-<secret>` through, which is the exfiltration this prevents.
- Let operators configure the protected names: rejected. It adds config
  surface in the v1, v2 and CRD formats for little benefit.
- Take the list from the standard library or `x/net`: not possible, the
  closest tables (`textproto.commonHeader`, `hpack.staticTable`) are
  unexported. The IANA registry has no Go package, so using it would need a
  new dependency.
