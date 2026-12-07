package http

import (
	"bytes"
	"encoding/base64"
	gohttp "net/http"
	"sort"
	"strings"

	"github.com/cyberark/secretless-broker/pkg/secretless/log"
)

const (
	// redactionToken replaces every match. It has a fixed length so the
	// length of the credential value is not revealed.
	redactionToken = "[REDACTED]"

	// shortValueWarnLength is the length below which a credential value is
	// reported as short. It only decides the WARN: every non-empty value is
	// redacted whatever its length.
	shortValueWarnLength = 8

	hexUpper = "0123456789ABCDEF"
	hexLower = "0123456789abcdef"

	// The credential keys the basicauth connector joins as "<user>:<pass>".
	basicAuthUserKey = "username"
	basicAuthPassKey = "password"
)

// RedactionResult describes what Redact changed in a response's headers. It
// never holds a credential value or a fragment of one.
type RedactionResult struct {
	// Count is the number of matches replaced in header values.
	Count int
	// ValueHeaders lists, sorted, the names of the headers whose values were
	// redacted. Those names contain no match, so they are safe to log.
	ValueHeaders []string
	// DroppedHeaders is the number of headers removed because their name
	// contained a match. Their names are never reported: a name that matched
	// contains credential material.
	DroppedHeaders int
}

// headerRedactor redacts credential values from response headers. A
// per-request instance is built from the request's credential values and must
// be zeroized when the request is done.
type headerRedactor interface {
	Redact(h gohttp.Header) RedactionResult
	// ShortKeys names the credential keys whose values are short. It never
	// holds a value.
	ShortKeys() []string
	Zeroize()
}

// framingHeaders are never rewritten or dropped: changing them could break
// message framing.
var framingHeaders = map[string]struct{}{
	"Content-Length":    {},
	"Transfer-Encoding": {},
	"Content-Encoding":  {},
	"Trailer":           {},
	"Connection":        {},
}

// rfc7541StaticNames are the distinct, non-pseudo field names in the HPACK
// static table, RFC 7541 Appendix A, copied as written.
var rfc7541StaticNames = []string{
	"accept", "accept-charset", "accept-encoding", "accept-language",
	"accept-ranges", "access-control-allow-origin", "age", "allow",
	"authorization", "cache-control", "content-disposition",
	"content-encoding", "content-language", "content-length",
	"content-location", "content-range", "content-type", "cookie", "date",
	"etag", "expect", "expires", "from", "host", "if-match",
	"if-modified-since", "if-none-match", "if-range", "if-unmodified-since",
	"last-modified", "link", "location", "max-forwards", "proxy-authenticate",
	"proxy-authorization", "range", "referer", "refresh", "retry-after",
	"server", "set-cookie", "strict-transport-security", "transfer-encoding",
	"user-agent", "vary", "via", "www-authenticate",
}

// standardHeaders holds the canonical form of every name in
// rfc7541StaticNames. A header whose whole name is on this list is never
// dropped for a name match: a backend can only pick from this fixed public
// vocabulary, so such a name carries no credential. Matching is exact, so
// "Content-Type-<secret>" is not protected.
var standardHeaders = func() map[string]struct{} {
	m := make(map[string]struct{}, len(rfc7541StaticNames))
	for _, n := range rfc7541StaticNames {
		m[gohttp.CanonicalHeaderKey(n)] = struct{}{}
	}
	return m
}()

// noopRedactor is used when redaction is disabled. It holds no
// secret-derived buffers.
type noopRedactor struct{}

func (noopRedactor) Redact(gohttp.Header) RedactionResult { return RedactionResult{} }
func (noopRedactor) ShortKeys() []string                  { return nil }
func (noopRedactor) Zeroize()                             {}

// logRedactions warns that a response was redacted. It logs the service, the
// names of headers whose values were redacted, and counts. It never logs a
// value, a fragment, or the name of a dropped header.
func logRedactions(logger log.Logger, service string, res RedactionResult) {
	if res.Count == 0 && res.DroppedHeaders == 0 {
		return
	}
	logger.Warnf(
		"[SECURITY] Redacted injected credential from response headers of "+
			"service '%s': %d value match(es) in headers %v, %d header(s) dropped",
		service, res.Count, res.ValueHeaders, res.DroppedHeaders,
	)
}

// patternRedactor holds the pattern set for one request.
type patternRedactor struct {
	// patterns holds every byte sequence to redact, longest first so that
	// the longest match wins at any position.
	patterns []pattern

	shortKeys []string
}

// pattern is one byte sequence to redact. Keeping the raw and lowercase forms
// together means they cannot fall out of step, and Zeroize clears both.
type pattern struct {
	raw []byte
	// lower is a lowercase copy of raw, for matching header names
	// case-insensitively.
	lower []byte
}

func (p pattern) zeroize() {
	zeroBytes(p.raw)
	zeroBytes(p.lower)
}

// newHeaderRedactor builds a redactor whose pattern set is every non-empty
// credential value and its variants, plus the Basic pair. Callers must call
// Zeroize when finished.
func newHeaderRedactor(creds map[string][]byte) headerRedactor {
	keys := make([]string, 0, len(creds))
	for k := range creds {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	r := &patternRedactor{}
	for _, k := range keys {
		if len(creds[k]) == 0 {
			continue
		}
		if len(creds[k]) < shortValueWarnLength {
			r.shortKeys = append(r.shortKeys, k)
		}
		r.add(variants(creds[k]))
	}

	// basicauth is the only connector that combines two credentials, so the
	// pair is built from the keys "username" and "password" only.
	r.addBasicPair(creds[basicAuthUserKey], creds[basicAuthPassKey])

	sort.SliceStable(r.patterns, func(i, j int) bool {
		return len(r.patterns[i].raw) > len(r.patterns[j].raw)
	})
	for i := range r.patterns {
		r.patterns[i].lower = bytes.ToLower(r.patterns[i].raw)
	}
	return r
}

// ShortKeys returns the sorted names of the credentials whose values are
// short. It is safe to log: it holds keys, never values.
func (r *patternRedactor) ShortKeys() []string { return r.shortKeys }

// addBasicPair adds the base64 forms of "<user>:<pass>". The joined buffer is
// zeroized before returning.
func (r *patternRedactor) addBasicPair(user, pass []byte) {
	if len(user) == 0 || len(pass) == 0 {
		return
	}
	pair := make([]byte, 0, len(user)+1+len(pass))
	pair = append(pair, user...)
	pair = append(pair, ':')
	pair = append(pair, pass...)
	r.add(base64Variants(pair))
	zeroBytes(pair)
}

// add takes ownership of the given slices, dropping duplicates.
func (r *patternRedactor) add(vs [][]byte) {
	for _, v := range vs {
		duplicate := len(v) == 0
		for _, p := range r.patterns {
			if bytes.Equal(p.raw, v) {
				duplicate = true
				break
			}
		}
		if duplicate {
			zeroBytes(v)
			continue
		}
		r.patterns = append(r.patterns, pattern{raw: v})
	}
}

// Zeroize overwrites every pattern so credential material does not linger.
func (r *patternRedactor) Zeroize() {
	for _, p := range r.patterns {
		p.zeroize()
	}
}

// Redact replaces matches in header values in place and removes any header
// whose name contains a match. Framing headers are never touched. A header
// whose whole name is a standard field name is never dropped, but its values
// are still redacted.
func (r *patternRedactor) Redact(h gohttp.Header) RedactionResult {
	var res RedactionResult
	for name, values := range h {
		canon := gohttp.CanonicalHeaderKey(name)
		if _, framing := framingHeaders[canon]; framing {
			continue
		}
		_, standard := standardHeaders[canon]
		if !standard && r.nameMatches(name) {
			delete(h, name)
			res.DroppedHeaders++
			continue
		}
		hit := false
		for i, v := range values {
			out, n := r.redactString(v)
			if n == 0 {
				continue
			}
			values[i] = out
			res.Count += n
			hit = true
		}
		if hit {
			res.ValueHeaders = append(res.ValueHeaders, name)
		}
	}
	sort.Strings(res.ValueHeaders)
	return res
}

// nameMatches reports whether a header name contains any pattern, ignoring
// case. It lowercases into a scratch buffer that is zeroized before return,
// because a matching name holds credential material.
func (r *patternRedactor) nameMatches(name string) bool {
	if len(r.patterns) == 0 {
		return false
	}
	lower := []byte(strings.ToLower(name))
	defer zeroBytes(lower)
	for _, p := range r.patterns {
		if bytes.Contains(lower, p.lower) {
			return true
		}
	}
	return false
}

// matchAt returns the length of the longest pattern that starts at s[i], or 0.
func (r *patternRedactor) matchAt(s string, i int) int {
	for _, p := range r.patterns {
		if len(p.raw) <= len(s)-i && hasBytesAt(s, i, p.raw) {
			return len(p.raw)
		}
	}
	return 0
}

func hasBytesAt(s string, i int, p []byte) bool {
	for k := range p {
		if s[i+k] != p[k] {
			return false
		}
	}
	return true
}

// redactString returns s with every match replaced by the redaction token and
// the number of matches. A match region is the union of the match at i and
// every match that starts inside it and runs past its end, so a short value
// that ends where a longer one begins cannot leave the longer one's tail
// behind. Matches that only touch are separate regions.
func (r *patternRedactor) redactString(s string) (string, int) {
	var b strings.Builder
	count, start := 0, 0
	for i := 0; i < len(s); {
		m := r.matchAt(s, i)
		if m == 0 {
			i++
			continue
		}
		end := i + m
		for j := i + 1; j < end; j++ {
			if mj := r.matchAt(s, j); j+mj > end {
				end = j + mj
			}
		}
		b.WriteString(s[start:i])
		b.WriteString(redactionToken)
		i, start = end, end
		count++
	}
	if count == 0 {
		return s, 0
	}
	b.WriteString(s[start:])
	return b.String(), count
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// variants returns fresh copies of v in each form a backend is likely to
// reflect it: as-is, standard and URL-safe base64 (padded and unpadded), and
// percent-encoded.
func variants(v []byte) [][]byte {
	out := [][]byte{append([]byte(nil), v...)}
	out = append(out, base64Variants(v)...)
	out = append(out, percentVariants(v)...)
	return out
}

// base64Variants returns v in standard and URL-safe base64, padded and
// unpadded. JWTs and URL parameters conventionally drop the "=" padding, so a
// backend can reflect either form. When len(v) is a multiple of 3 the padded and
// unpadded forms are identical and add() drops the duplicates.
func base64Variants(v []byte) [][]byte {
	encodings := []*base64.Encoding{
		base64.StdEncoding, base64.URLEncoding,
		base64.RawStdEncoding, base64.RawURLEncoding,
	}
	out := make([][]byte, 0, len(encodings))
	for _, enc := range encodings {
		dst := make([]byte, enc.EncodedLen(len(v)))
		enc.Encode(dst, v)
		out = append(out, dst)
	}
	return out
}

// percentSafeSets lists the characters, beyond the RFC 3986 unreserved set,
// that common encoders leave unescaped: the strict form (Go's QueryEscape),
// JavaScript's encodeURIComponent, and a URL path segment (Go's PathEscape).
var percentSafeSets = []string{
	"",
	"!'()*",
	"!$&'()*+,;=:@",
}

// percentVariants percent-encodes v the ways common encoders do, in upper and
// lower case hex, and with a space as "+" (form encoding) or "%20".
func percentVariants(v []byte) [][]byte {
	encode := func(safe, hex string, spaceAsPlus bool) []byte {
		out := make([]byte, 0, len(v)*3)
		for _, c := range v {
			switch {
			case isUnreserved(c) || strings.IndexByte(safe, c) >= 0:
				out = append(out, c)
			case c == ' ' && spaceAsPlus:
				out = append(out, '+')
			default:
				out = append(out, '%', hex[c>>4], hex[c&0x0f])
			}
		}
		return out
	}

	var out [][]byte
	for _, safe := range percentSafeSets {
		for _, hex := range []string{hexUpper, hexLower} {
			out = append(out, encode(safe, hex, false), encode(safe, hex, true))
		}
	}
	return out
}

func isUnreserved(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '-' || c == '.' || c == '_' || c == '~'
}
