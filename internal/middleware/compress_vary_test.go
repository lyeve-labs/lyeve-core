package middleware_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apimw "github.com/lyeve-labs/lyeve-core/internal/middleware"
)

// varyCount counts the Vary entries naming field, across every Vary line.
func varyCount(h http.Header, field string) int {
	n := 0
	for _, line := range h.Values("Vary") {
		for _, v := range strings.Split(line, ",") {
			if strings.EqualFold(strings.TrimSpace(v), field) {
				n++
			}
		}
	}
	return n
}

// A compressed response names Accept-Encoding in Vary once, whether the
// handler left Vary alone, added to it or replaced it.
func TestCompress_VaryNamesAcceptEncodingOnce(t *testing.T) {
	for name, vary := range map[string]func(http.Header){
		"untouched": func(http.Header) {},
		"added":     func(h http.Header) { h.Add("Vary", "Accept-Language") },
		"replaced":  func(h http.Header) { h.Set("Vary", "Accept-Language") },
	} {
		t.Run(name, func(t *testing.T) {
			handler := apimw.CompressWithLevelFunc(apimw.ContentTypeLevelFunc)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				vary(w.Header())
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(bytes.Repeat([]byte(`{"msg":"hello world"}`), 50))
			}))
			req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			resp := rec.Result()
			if enc := resp.Header.Get("Content-Encoding"); enc != "gzip" {
				t.Fatalf("Content-Encoding = %q, want gzip", enc)
			}
			if n := varyCount(resp.Header, "Accept-Encoding"); n != 1 {
				t.Errorf("Vary names Accept-Encoding %d times: %q", n, resp.Header.Values("Vary"))
			}
		})
	}
}
