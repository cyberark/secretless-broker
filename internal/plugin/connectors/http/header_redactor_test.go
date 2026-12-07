package http

import (
	"encoding/base64"
	gohttp "net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestRedactor(creds map[string]string) headerRedactor {
	in := make(map[string][]byte, len(creds))
	for k, v := range creds {
		in[k] = []byte(v)
	}
	return newHeaderRedactor(in)
}

func TestHeaderRedactor_Variants(t *testing.T) {
	// The credential length must not be a multiple of 3, or the padded and
	// unpadded base64 forms are identical and the unpadded cases prove nothing.
	cred := dummyCredential
	require.NotZero(t, len(cred)%3)
	forms := map[string]string{
		"raw":                      cred,
		"std base64":               base64.StdEncoding.EncodeToString([]byte(cred)),
		"url-safe base64":          base64.URLEncoding.EncodeToString([]byte(cred)),
		"std base64 unpadded":      base64.RawStdEncoding.EncodeToString([]byte(cred)),
		"url-safe base64 unpadded": base64.RawURLEncoding.EncodeToString([]byte(cred)),
		"percent upper":            url.QueryEscape(cred),
		"percent %20":              url.PathEscape(cred),
	}
	for name, form := range forms {
		t.Run(name, func(t *testing.T) {
			r := newTestRedactor(map[string]string{"token": cred})
			defer r.Zeroize()
			h := gohttp.Header{"X-A": {"a" + form + "b"}}

			res := r.Redact(h)

			assert.Equal(t, "a[REDACTED]b", h.Get("X-A"))
			assert.Equal(t, 1, res.Count)
			assert.Equal(t, []string{"X-A"}, res.ValueHeaders)
		})
	}
}

func TestHeaderRedactor_NoJSONForms(t *testing.T) {
	r := newTestRedactor(map[string]string{"token": `a"b`})
	defer r.Zeroize()
	h := gohttp.Header{"X-A": {`a\"b`}}

	r.Redact(h)

	assert.Equal(t, `a\"b`, h.Get("X-A"))
}

func TestHeaderRedactor_AllValuesOfMultiValueHeader(t *testing.T) {
	r := newTestRedactor(map[string]string{"token": "dummy-one"})
	defer r.Zeroize()
	h := gohttp.Header{"Set-Cookie": {"a=dummy-one", "b=ok", "c=dummy-one; Path=/"}}

	res := r.Redact(h)

	assert.Equal(t, []string{"a=[REDACTED]", "b=ok", "c=[REDACTED]; Path=/"}, h["Set-Cookie"])
	assert.Equal(t, 2, res.Count)
}

func TestHeaderRedactor_LocationIsRedacted(t *testing.T) {
	r := newTestRedactor(map[string]string{"token": "dummy-one"})
	defer r.Zeroize()
	h := gohttp.Header{"Location": {"https://x.example/?k=dummy-one"}}

	r.Redact(h)

	assert.Equal(t, "https://x.example/?k=[REDACTED]", h.Get("Location"))
}

func TestHeaderRedactor_AdjacentMatchesAreEachReplaced(t *testing.T) {
	r := newTestRedactor(map[string]string{"token": "dummy-one"})
	defer r.Zeroize()
	h := gohttp.Header{"X-A": {"dummy-onedummy-one"}}

	res := r.Redact(h)

	assert.Equal(t, "[REDACTED][REDACTED]", h.Get("X-A"))
	assert.Equal(t, 2, res.Count)
}

func TestHeaderRedactor_NoMatchLeavesHeadersUntouched(t *testing.T) {
	r := newTestRedactor(map[string]string{"token": "dummy-one"})
	defer r.Zeroize()
	h := gohttp.Header{"X-A": {"nothing here"}}

	res := r.Redact(h)

	assert.Equal(t, "nothing here", h.Get("X-A"))
	assert.Zero(t, res.Count)
	assert.Empty(t, res.ValueHeaders)
}

func TestHeaderRedactor_EmptyCredentialsMatchNothing(t *testing.T) {
	r := newTestRedactor(map[string]string{"token": ""})
	defer r.Zeroize()
	h := gohttp.Header{"X-A": {"anything"}}

	res := r.Redact(h)

	assert.Equal(t, "anything", h.Get("X-A"))
	assert.Zero(t, res.Count)
}

func TestHeaderRedactor_BasicPair(t *testing.T) {
	r := newTestRedactor(map[string]string{"username": "dummyuser", "password": "dummypass"})
	defer r.Zeroize()
	pair := base64.StdEncoding.EncodeToString([]byte("dummyuser:dummypass"))
	h := gohttp.Header{"X-A": {"Basic " + pair}}

	r.Redact(h)

	assert.Equal(t, "Basic [REDACTED]", h.Get("X-A"))
}

func TestHeaderRedactor_BasicPairUnpadded(t *testing.T) {
	user, pass := "dummyuser", "dummypass"
	pair := []byte(user + ":" + pass)
	require.NotZero(t, len(pair)%3)
	forms := map[string]string{
		"std":      base64.RawStdEncoding.EncodeToString(pair),
		"url-safe": base64.RawURLEncoding.EncodeToString(pair),
	}
	for name, form := range forms {
		t.Run(name, func(t *testing.T) {
			r := newTestRedactor(map[string]string{"username": user, "password": pass})
			defer r.Zeroize()
			h := gohttp.Header{"X-A": {"Basic " + form}}

			r.Redact(h)

			assert.Equal(t, "Basic [REDACTED]", h.Get("X-A"))
		})
	}
}

// The padded form must still win over its unpadded prefix, or a stray "="
// would be left behind after the redaction token.
func TestHeaderRedactor_PaddedFormLeavesNoPaddingBehind(t *testing.T) {
	cred := dummyCredential
	padded := base64.StdEncoding.EncodeToString([]byte(cred))
	require.True(t, strings.HasSuffix(padded, "="))
	r := newTestRedactor(map[string]string{"token": cred})
	defer r.Zeroize()
	h := gohttp.Header{"X-A": {"a" + padded + "b"}}

	res := r.Redact(h)

	assert.Equal(t, "a[REDACTED]b", h.Get("X-A"))
	assert.Equal(t, 1, res.Count)
}

func TestHeaderRedactor_RawPairIsCoveredByPerValuePatterns(t *testing.T) {
	r := newTestRedactor(map[string]string{"username": "dummyuser", "password": "dummypass"})
	defer r.Zeroize()
	h := gohttp.Header{"X-A": {"dummyuser:dummypass"}, "X-B": {"dummyuser%3Adummypass"}}

	r.Redact(h)

	assert.Equal(t, "[REDACTED]:[REDACTED]", h.Get("X-A"))
	assert.Equal(t, "[REDACTED]%3A[REDACTED]", h.Get("X-B"))
}

func TestHeaderRedactor_OverlappingMatchesMergeIntoOneRegion(t *testing.T) {
	r := newTestRedactor(map[string]string{"a": "dummy-one", "b": "one-dummy"})
	defer r.Zeroize()
	// "dummy-one" and "one-dummy" overlap on "one"; no fragment may survive.
	h := gohttp.Header{"X-A": {"dummy-one-dummy"}}

	res := r.Redact(h)

	assert.Equal(t, "[REDACTED]", h.Get("X-A"))
	assert.Equal(t, 1, res.Count)
}

func TestHeaderRedactor_NoPairForOtherKeys(t *testing.T) {
	r := newTestRedactor(map[string]string{"a": "dummyaa", "b": "dummybbb"})
	defer r.Zeroize()
	pair := base64.StdEncoding.EncodeToString([]byte("dummyaa:dummybbb"))
	h := gohttp.Header{"X-A": {pair}}

	r.Redact(h)

	assert.Equal(t, pair, h.Get("X-A"))
}

func TestHeaderRedactor_Zeroize(t *testing.T) {
	r := newTestRedactor(map[string]string{"username": "dummyuser", "password": "dummypass"})
	pr, ok := r.(*patternRedactor)
	require.True(t, ok)
	require.NotEmpty(t, pr.patterns)
	// Keep references to the backing arrays to inspect them after Zeroize.
	var buffers [][]byte
	for _, p := range pr.patterns {
		buffers = append(buffers, p.raw, p.lower)
	}

	r.Zeroize()

	for _, b := range buffers {
		for _, c := range b {
			require.Zero(t, c)
		}
	}
}

func TestHeaderRedactor_FramingHeadersAreNeverRewritten(t *testing.T) {
	r := newTestRedactor(map[string]string{"token": "120"})
	defer r.Zeroize()
	h := gohttp.Header{
		"Content-Length":    {"120"},
		"Transfer-Encoding": {"chunked120"},
		"Content-Encoding":  {"gzip120"},
		"Trailer":           {"X-120"},
		"Connection":        {"close120"},
		"X-Other":           {"120"},
	}

	res := r.Redact(h)

	assert.Equal(t, "120", h.Get("Content-Length"))
	assert.Equal(t, "chunked120", h.Get("Transfer-Encoding"))
	assert.Equal(t, "gzip120", h.Get("Content-Encoding"))
	assert.Equal(t, "X-120", h.Get("Trailer"))
	assert.Equal(t, "close120", h.Get("Connection"))
	assert.Equal(t, "[REDACTED]", h.Get("X-Other"))
	assert.Equal(t, []string{"X-Other"}, res.ValueHeaders)
}

func TestHeaderRedactor_HeaderNameContainingMatchIsDropped(t *testing.T) {
	r := newTestRedactor(map[string]string{"token": "dummy-one"})
	defer r.Zeroize()
	h := gohttp.Header{
		"X-Dummy-One-Echo": {"v"},
		"X-Keep":           {"v"},
	}

	res := r.Redact(h)

	assert.NotContains(t, h, "X-Dummy-One-Echo")
	assert.Equal(t, "v", h.Get("X-Keep"))
	assert.Equal(t, 1, res.DroppedHeaders)
	assert.Empty(t, res.ValueHeaders)
}

func TestHeaderRedactor_NameMatchIsCaseInsensitive(t *testing.T) {
	r := newTestRedactor(map[string]string{"token": "DummyOne"})
	defer r.Zeroize()
	h := gohttp.Header{"X-Dummyone": {"v"}}

	res := r.Redact(h)

	assert.Empty(t, h)
	assert.Equal(t, 1, res.DroppedHeaders)
}

func TestHeaderRedactor_FramingHeaderNameIsNeverDropped(t *testing.T) {
	r := newTestRedactor(map[string]string{"token": "length"})
	defer r.Zeroize()
	h := gohttp.Header{"Content-Length": {"5"}}

	res := r.Redact(h)

	assert.Equal(t, "5", h.Get("Content-Length"))
	assert.Zero(t, res.DroppedHeaders)
}

func TestHeaderRedactor_ShortKeys(t *testing.T) {
	r := newTestRedactor(map[string]string{
		"username": "admin", "password": "long-enough-value", "empty": "",
	})
	defer r.Zeroize()

	assert.Equal(t, []string{"username"}, r.ShortKeys())
}

func TestHeaderRedactor_ShortValueIsStillRedacted(t *testing.T) {
	r := newTestRedactor(map[string]string{"username": "ab"})
	defer r.Zeroize()
	h := gohttp.Header{"X-A": {"xaby"}}

	r.Redact(h)

	assert.Equal(t, "x[REDACTED]y", h.Get("X-A"))
}

func TestHeaderRedactor_ZeroizeClearsNamePatterns(t *testing.T) {
	r := newTestRedactor(map[string]string{"token": "dummy-one"})
	pr := r.(*patternRedactor)
	require.NotEmpty(t, pr.patterns)
	var buffers [][]byte
	for _, p := range pr.patterns {
		buffers = append(buffers, p.lower)
	}

	r.Zeroize()

	for _, b := range buffers {
		for _, c := range b {
			require.Zero(t, c)
		}
	}
}

func TestNoopRedactor_ChangesNothing(t *testing.T) {
	var r headerRedactor = noopRedactor{}
	h := gohttp.Header{"X-A": {"dummy-one"}}

	res := r.Redact(h)

	assert.Equal(t, "dummy-one", h.Get("X-A"))
	assert.Equal(t, RedactionResult{}, res)
	assert.Nil(t, r.ShortKeys())
	r.Zeroize()
}

func TestLogRedactions(t *testing.T) {
	logger, buf := newLogCapture()

	logRedactions(logger, "svc-a", RedactionResult{
		Count: 3, ValueHeaders: []string{"X-A", "Location"}, DroppedHeaders: 2,
	})
	logRedactions(logger, "svc-a", RedactionResult{})

	out := buf.String()
	assert.Contains(t, out, "svc-a")
	assert.Contains(t, out, "X-A")
	assert.Contains(t, out, "Location")
	assert.Contains(t, out, "[WARN]")
	assert.Equal(t, 1, strings.Count(out, "[WARN]"), "no log when nothing was redacted")
}

func TestHeaderRedactor_StandardHeaderNameIsNeverDropped(t *testing.T) {
	cases := []struct{ cred, header string }{
		{"type", "Content-Type"},
		{"cookie", "Set-Cookie"},
		{"location", "Location"},
		{"on", "Location"},
		{"control", "Cache-Control"},
	}
	for _, tc := range cases {
		t.Run(tc.cred+"/"+tc.header, func(t *testing.T) {
			r := newTestRedactor(map[string]string{"token": tc.cred})
			defer r.Zeroize()
			h := gohttp.Header{tc.header: {"v"}}

			res := r.Redact(h)

			assert.Equal(t, "v", h.Get(tc.header))
			assert.Zero(t, res.DroppedHeaders)
		})
	}
}

func TestHeaderRedactor_StandardHeaderValueIsStillRedacted(t *testing.T) {
	r := newTestRedactor(map[string]string{"token": "type"})
	defer r.Zeroize()
	h := gohttp.Header{"Content-Type": {"text/type"}}

	res := r.Redact(h)

	assert.Equal(t, "text/[REDACTED]", h.Get("Content-Type"))
	assert.Equal(t, []string{"Content-Type"}, res.ValueHeaders)
	assert.Zero(t, res.DroppedHeaders)
}

func TestHeaderRedactor_NonStandardNameWithStandardNameInsideIsDropped(t *testing.T) {
	r := newTestRedactor(map[string]string{"token": "dummy-one"})
	defer r.Zeroize()
	h := gohttp.Header{
		"Content-Type-Dummy-One":   {"v"},
		"X-Content-Type-Dummy-One": {"v"},
		"Content-Type":             {"text/plain"},
	}

	res := r.Redact(h)

	assert.NotContains(t, h, "Content-Type-Dummy-One")
	assert.NotContains(t, h, "X-Content-Type-Dummy-One")
	assert.Equal(t, "text/plain", h.Get("Content-Type"))
	assert.Equal(t, 2, res.DroppedHeaders)
}

func TestHeaderRedactor_StandardHeadersMatchRFC7541(t *testing.T) {
	// RFC 7541 Appendix A has 61 entries. Dropping the pseudo-header entries
	// and the repeated names leaves 47 distinct field names.
	assert.Len(t, standardHeaders, 47)
	for name := range standardHeaders {
		assert.Equal(t, gohttp.CanonicalHeaderKey(name), name)
	}
	assert.Contains(t, standardHeaders, "Content-Type")
	assert.Contains(t, standardHeaders, "Www-Authenticate")
}
