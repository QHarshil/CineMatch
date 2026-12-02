package middleware

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

// SecurityHeaders adds standard security headers to every API response.
func SecurityHeaders() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("Cache-Control", "no-store")
			next.ServeHTTP(w, r)
		})
	}
}

// RequireJSONContentType rejects POST/PUT/PATCH requests that don't send
// application/json. This prevents content-type confusion attacks.
func RequireJSONContentType() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch {
				ct := r.Header.Get("Content-Type")
				if !strings.HasPrefix(ct, "application/json") {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnsupportedMediaType)
					w.Write([]byte(`{"error":"Content-Type must be application/json"}`)) //nolint:errcheck
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// PublicCache lets browsers and the edge Worker cache a successful response
// to a public GET whose body does not depend on the caller. The Worker reads
// s-maxage as its TTL. Only a 200 is marked cacheable, so errors keep the
// no-store that SecurityHeaders sets, and a handler serving a degraded
// fallback calls SkipPublicCache to keep it out of caches too.
func PublicCache(maxAge, sharedMaxAge time.Duration) func(http.Handler) http.Handler {
	value := fmt.Sprintf("public, max-age=%d, s-maxage=%d", int(maxAge.Seconds()), int(sharedMaxAge.Seconds()))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				next.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(&publicCacheWriter{ResponseWriter: w, value: value}, r)
		})
	}
}

// SkipPublicCache keeps the response from being marked cacheable by an
// enclosing PublicCache. It must be called before the status is written.
func SkipPublicCache(w http.ResponseWriter) {
	for {
		if pw, ok := w.(*publicCacheWriter); ok {
			pw.skip = true
			return
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = unwrapper.Unwrap()
	}
}

type publicCacheWriter struct {
	http.ResponseWriter
	value       string
	skip        bool
	wroteHeader bool
}

func (w *publicCacheWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		if code == http.StatusOK && !w.skip {
			w.Header().Set("Cache-Control", w.value)
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *publicCacheWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *publicCacheWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
