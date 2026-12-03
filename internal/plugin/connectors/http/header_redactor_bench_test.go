package http

import (
	"fmt"
	gohttp "net/http"
	"testing"
)

// benchHeaders returns a response header set typical of an API reply, with
// no credential in it, which is the common case the redactor must keep cheap.
func benchHeaders() gohttp.Header {
	return gohttp.Header{
		"Content-Type":              {"application/json; charset=utf-8"},
		"Content-Length":            {"1234"},
		"Cache-Control":             {"no-cache, no-store, must-revalidate"},
		"Date":                      {"Wed, 02 Dec 2026 20:00:00 GMT"},
		"Server":                    {"nginx"},
		"Set-Cookie":                {"session=abcdef0123456789; Path=/; HttpOnly"},
		"Strict-Transport-Security": {"max-age=31536000; includeSubDomains"},
		"X-Request-Id":              {"0f8fad5b-d9cb-469f-a165-70867728950e"},
		"Location":                  {"https://example.com/resource/42?page=2"},
	}
}

func benchCreds(n int) map[string][]byte {
	creds := make(map[string][]byte, n)
	for i := 0; i < n; i++ {
		creds[fmt.Sprintf("key%d", i)] = []byte(fmt.Sprintf("dummy-value-%02d", i))
	}
	return creds
}

// BenchmarkRedactPerRequest measures the full per-request cost: building the
// redactor, redacting a header set and zeroizing.
func BenchmarkRedactPerRequest(b *testing.B) {
	for _, n := range []int{1, 3, 10} {
		creds := benchCreds(n)
		b.Run(fmt.Sprintf("creds=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				r := newHeaderRedactor(creds)
				r.Redact(benchHeaders())
				r.Zeroize()
			}
		})
	}
}
