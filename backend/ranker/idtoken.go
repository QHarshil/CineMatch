package ranker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// TokenSource returns a bearer token for calls to the ranker.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

const (
	metadataIdentityURL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity"
	// Tokens last an hour. Refreshing early keeps a token from expiring
	// between the check here and Cloud Run's check on the ranker.
	tokenRefreshMargin = 5 * time.Minute
)

// MetadataIDTokens fetches Google-signed ID tokens for audience from the
// metadata server of the Cloud Run instance, so the backend can call an
// IAM-only ranker as its own service account. Each token is reused until
// shortly before it expires.
type MetadataIDTokens struct {
	audience    string
	endpoint    string
	httpClient  *http.Client
	now         func() time.Time
	mu          sync.Mutex
	cached      string
	cachedUntil time.Time
}

// NewMetadataIDTokens returns a token source for audience, which Cloud Run
// expects to be the ranker's service URL.
func NewMetadataIDTokens(audience string) *MetadataIDTokens {
	return &MetadataIDTokens{
		audience:   audience,
		endpoint:   metadataIdentityURL,
		httpClient: &http.Client{Timeout: 2 * time.Second},
		now:        time.Now,
	}
}

// Token returns a cached ID token, or fetches a new one when the cached token
// is within tokenRefreshMargin of expiring.
func (s *MetadataIDTokens) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cached != "" && s.now().Before(s.cachedUntil) {
		return s.cached, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.endpoint+"?audience="+url.QueryEscape(s.audience), nil)
	if err != nil {
		return "", fmt.Errorf("building identity token request: %w", err)
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetching identity token: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata server returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return "", fmt.Errorf("reading identity token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	expiry, err := tokenExpiry(token)
	if err != nil {
		return "", err
	}
	s.cached, s.cachedUntil = token, expiry.Add(-tokenRefreshMargin)
	return token, nil
}

// tokenExpiry reads the exp claim. The token comes straight from the metadata
// server, so its signature is not checked here; Cloud Run checks it on the
// ranker side.
func tokenExpiry(token string) (time.Time, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, errors.New("identity token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, fmt.Errorf("decoding identity token claims: %w", err)
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp == 0 {
		return time.Time{}, errors.New("identity token has no exp claim")
	}
	return time.Unix(claims.Exp, 0), nil
}
