package middleware

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type contextKey string

const (
	contextKeyUserID contextKey = "userID"
	contextKeyGuest  contextKey = "guest"
)

// identity is what a verified token says about the caller.
type identity struct {
	userID string
	guest  bool // Supabase anonymous sign-in; gets a smaller assistant quota
}

// jwksCache holds the parsed JWKS keys fetched from Supabase. Keys are
// refetched after an hour, or sooner for an unknown kid, but at most once a
// minute, so tokens with made-up kids cannot turn every request into a fetch.
type jwksCache struct {
	mu        sync.RWMutex
	keys      map[string]*ecdsa.PublicKey
	fetched   time.Time
	attempted time.Time
	jwksURL   string
	// inflight is closed when the fetch in progress finishes. Requests that
	// need keys meanwhile wait on it; without it they saw an empty key set and
	// rejected valid tokens.
	inflight chan struct{}
}

// tokenRules are the checks every access token must pass besides its
// signature. Supabase access tokens always carry this audience and an expiry.
var tokenRules = []jwt.ParserOption{jwt.WithAudience("authenticated"), jwt.WithExpirationRequired()}

// SupabaseJWKSURL returns the JWKS endpoint of a Supabase project, or "" when
// the project URL is unset.
func SupabaseJWKSURL(projectURL string) string {
	if projectURL == "" {
		return ""
	}
	return strings.TrimRight(projectURL, "/") + "/auth/v1/.well-known/jwks.json"
}

// RequireAuth returns a middleware that verifies Supabase JWTs and injects the user UUID
// into the request context. Tokens are checked against the ES256 keys at jwksURL
// (current Supabase signing) and then against jwtSecret with HS256 (legacy
// signing). An empty jwksURL accepts HS256 only.
func RequireAuth(jwtSecret, jwksURL string) func(http.Handler) http.Handler {
	var jwks *jwksCache
	if jwksURL != "" {
		jwks = &jwksCache{jwksURL: jwksURL}
		// Fetch the keys now so the first signed-in request after a cold
		// start does not wait for Supabase. A failure is retried on demand.
		go func() {
			if err := jwks.awaitRefresh(); err != nil {
				slog.Warn("prefetching JWKS failed", "error", err)
			}
		}()
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := extractBearerToken(r)
			if !ok {
				http.Error(w, `{"error":"missing authorization header"}`, http.StatusUnauthorized)
				return
			}

			who, err := verifySupabaseJWT(token, jwtSecret, jwks)
			if err != nil {
				http.Error(w, `{"error":"invalid or expired token"}`, http.StatusUnauthorized)
				return
			}

			ctx := context.WithValue(r.Context(), contextKeyUserID, who.userID)
			ctx = context.WithValue(ctx, contextKeyGuest, who.guest)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// UserIDFromContext extracts the authenticated user UUID injected by RequireAuth.
// Returns ("", false) if the middleware was not applied to this request.
func UserIDFromContext(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(contextKeyUserID).(string)
	return id, ok && id != ""
}

// IsGuestFromContext reports whether the caller signed in anonymously.
func IsGuestFromContext(ctx context.Context) bool {
	guest, _ := ctx.Value(contextKeyGuest).(bool)
	return guest
}

// WithGuest marks ctx as an anonymous session, for handler tests.
func WithGuest(ctx context.Context) context.Context {
	return context.WithValue(ctx, contextKeyGuest, true)
}

// WithUserID returns a copy of ctx with the given userID injected.
// Intended for handler tests that need to simulate an authenticated request
// without running JWT verification.
func WithUserID(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, contextKeyUserID, userID)
}

// extractBearerToken parses "Bearer <token>" from the Authorization header.
// Falls back to X-Authorization for proxies that strip the standard header.
func extractBearerToken(r *http.Request) (string, bool) {
	header := r.Header.Get("Authorization")
	if header == "" {
		header = r.Header.Get("X-Authorization")
	}
	if !strings.HasPrefix(header, "Bearer ") {
		return "", false
	}
	token := strings.TrimPrefix(header, "Bearer ")
	return token, token != ""
}

// verifySupabaseJWT validates a Supabase JWT and returns the caller's identity.
// Tries ES256 verification via JWKS first (current Supabase signing), then falls
// back to HS256 with the project's JWT secret (legacy signing).
func verifySupabaseJWT(tokenString, hmacSecret string, jwks *jwksCache) (identity, error) {
	if jwks != nil {
		who, err := verifyES256(tokenString, jwks)
		if err == nil {
			return who, nil
		}
	}

	return verifyHS256(tokenString, hmacSecret)
}

func verifyES256(tokenString string, jwks *jwksCache) (identity, error) {
	parsed, err := jwt.Parse(tokenString, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodECDSA); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		kid, _ := t.Header["kid"].(string)
		if kid == "" {
			return nil, fmt.Errorf("missing kid in token header")
		}
		key, err := jwks.getKey(kid)
		if err != nil {
			return nil, err
		}
		return key, nil
	}, append(tokenRules, jwt.WithValidMethods([]string{"ES256"}))...)
	if err != nil {
		return identity{}, err
	}
	return extractIdentity(parsed)
}

func verifyHS256(tokenString, secret string) (identity, error) {
	parsed, err := jwt.Parse(tokenString, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, jwt.ErrSignatureInvalid
		}
		return []byte(secret), nil
	}, append(tokenRules, jwt.WithValidMethods([]string{"HS256"}))...)
	if err != nil {
		return identity{}, err
	}
	return extractIdentity(parsed)
}

func extractIdentity(parsed *jwt.Token) (identity, error) {
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok || !parsed.Valid {
		return identity{}, jwt.ErrTokenInvalidClaims
	}
	sub, err := claims.GetSubject()
	if err != nil || sub == "" {
		return identity{}, jwt.ErrTokenInvalidClaims
	}
	guest, _ := claims["is_anonymous"].(bool)
	return identity{userID: sub, guest: guest}, nil
}

// getKey returns the ECDSA public key for the given kid, fetching JWKS if stale.
func (j *jwksCache) getKey(kid string) (*ecdsa.PublicKey, error) {
	j.mu.RLock()
	if key, ok := j.keys[kid]; ok && time.Since(j.fetched) < 1*time.Hour {
		j.mu.RUnlock()
		return key, nil
	}
	j.mu.RUnlock()

	if err := j.awaitRefresh(); err != nil {
		return nil, fmt.Errorf("failed to fetch JWKS: %w", err)
	}

	j.mu.RLock()
	defer j.mu.RUnlock()
	key, ok := j.keys[kid]
	if !ok {
		return nil, fmt.Errorf("key %s not found in JWKS", kid)
	}
	return key, nil
}

// awaitRefresh waits for the fetch in progress, or starts one unless the last
// attempt was under a minute ago. An unknown kid cannot make every request
// refetch, and concurrent requests share one fetch.
func (j *jwksCache) awaitRefresh() error {
	j.mu.Lock()
	if wait := j.inflight; wait != nil {
		j.mu.Unlock()
		<-wait
		return nil
	}
	if time.Since(j.attempted) < time.Minute {
		j.mu.Unlock()
		return nil
	}
	done := make(chan struct{})
	j.inflight = done
	j.attempted = time.Now()
	j.mu.Unlock()

	err := j.fetch()

	j.mu.Lock()
	j.inflight = nil
	j.mu.Unlock()
	close(done)
	return err
}

func (j *jwksCache) fetch() error {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(j.jwksURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("JWKS endpoint returned %d", resp.StatusCode)
	}

	var jwks struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil {
		return err
	}

	keys := make(map[string]*ecdsa.PublicKey)
	for _, raw := range jwks.Keys {
		var k jwkKey
		if err := json.Unmarshal(raw, &k); err != nil {
			continue
		}
		if k.Kty != "EC" || k.Crv != "P-256" || k.Kid == "" {
			continue
		}
		pub, err := k.toPublicKey()
		if err != nil {
			continue
		}
		keys[k.Kid] = pub
	}

	j.mu.Lock()
	j.keys = keys
	j.fetched = time.Now()
	j.mu.Unlock()
	return nil
}

// jwkKey represents an EC JWK key from Supabase's JWKS endpoint.
type jwkKey struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	Kid string `json:"kid"`
	// Some JWKS responses include x5c (X.509 certificate chain)
	X5C []string `json:"x5c"`
}

func (k *jwkKey) toPublicKey() (*ecdsa.PublicKey, error) {
	if len(k.X5C) > 0 {
		certDER, err := base64.StdEncoding.DecodeString(k.X5C[0])
		if err == nil {
			cert, err := x509.ParseCertificate(certDER)
			if err == nil {
				if pub, ok := cert.PublicKey.(*ecdsa.PublicKey); ok {
					return pub, nil
				}
			}
		}
	}

	xBytes, err := base64.RawURLEncoding.DecodeString(k.X)
	if err != nil {
		return nil, fmt.Errorf("invalid x coordinate: %w", err)
	}
	yBytes, err := base64.RawURLEncoding.DecodeString(k.Y)
	if err != nil {
		return nil, fmt.Errorf("invalid y coordinate: %w", err)
	}

	return &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(xBytes),
		Y:     new(big.Int).SetBytes(yBytes),
	}, nil
}
