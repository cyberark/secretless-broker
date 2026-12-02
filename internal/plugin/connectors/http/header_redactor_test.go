package http

import (
	"encoding/base64"
	gohttp "net/http"
	"net/url"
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
	cred := dummyCredential
	forms := map[string]string{
		"raw":             cred,
		"std base64":      base64.StdEncoding.EncodeToString([]byte(cred)),
		"url-safe base64": base64.URLEncoding.EncodeToString([]byte(cred)),
		"percent upper":   url.QueryEscape(cred),
		"percent %20":     url.PathEscape(cred),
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
	buffers = append(buffers, pr.patterns...)

	r.Zeroize()

	for _, b := range buffers {
		for _, c := range b {
			require.Zero(t, c)
		}
	}
}
