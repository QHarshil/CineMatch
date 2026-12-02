// Package omdb fetches aggregate IMDb and Rotten Tomatoes ratings from the OMDb
// API. TMDB does not carry these scores, so the movie detail page enriches a
// title via OMDb, looked up by title + release year + type. An in-memory TTL
// cache keeps OMDb calls well under the free tier's daily limit, and failed
// lookups are cached briefly so an outage does not turn every page view into
// another call.
package omdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The key travels in the query string, so plain http would expose it.
const defaultBaseURL = "https://www.omdbapi.com/"

// rejectedPause is how long the client stops calling OMDb after a 401. OMDb
// answers 401 both for a bad key and for "Request limit reached!", and neither
// clears within minutes, so retrying per request only burns the daily quota.
const rejectedPause = time.Hour

// ErrPaused is returned without a network call while OMDb is rejecting the key.
var ErrPaused = errors.New("omdb: paused after the key was rejected")

// Client queries the OMDb API with a configured key.
type Client struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client
	now        func() time.Time

	mu          sync.Mutex
	pausedUntil time.Time
}

// NewClient returns an OMDb client. A 5-second timeout keeps a slow OMDb from
// blocking the ratings endpoint.
func NewClient(apiKey string) *Client {
	return &Client{
		apiKey:     apiKey,
		baseURL:    defaultBaseURL,
		httpClient: &http.Client{Timeout: 5 * time.Second},
		now:        time.Now,
	}
}

func (c *Client) paused() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now().Before(c.pausedUntil)
}

func (c *Client) pause() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pausedUntil = c.now().Add(rejectedPause)
}

// Ratings holds the aggregate scores OMDb returns, and doubles as the JSON
// shape served by the ratings endpoint. Either field may be nil when OMDb has
// no value for that source (common for TV and obscure titles).
type Ratings struct {
	IMDb *float64 `json:"imdb_rating"` // 0-10
	RT   *int     `json:"rt_rating"`   // 0-100
}

// omdbResponse mirrors the subset of OMDb's JSON used here.
type omdbResponse struct {
	Response   string `json:"Response"`
	ImdbRating string `json:"imdbRating"`
	Ratings    []struct {
		Source string `json:"Source"`
		Value  string `json:"Value"`
	} `json:"Ratings"`
}

// Fetch looks up a title's ratings by name, year, and media type ("movie" or
// "tv", mapped to OMDb's "movie"/"series"). It returns (nil, nil) when OMDb has
// no match, so callers can cache the miss without treating it as an error.
func (c *Client) Fetch(ctx context.Context, title string, year int, mediaType string) (*Ratings, error) {
	if c.apiKey == "" {
		return nil, errors.New("omdb: api key not configured")
	}
	if c.paused() {
		return nil, ErrPaused
	}

	q := url.Values{}
	q.Set("apikey", c.apiKey)
	q.Set("t", title)
	if year > 0 {
		q.Set("y", strconv.Itoa(year))
	}
	if mediaType == "tv" {
		q.Set("type", "series")
	} else {
		q.Set("type", "movie")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("omdb: building request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		// *url.Error quotes the request URL, which carries the key. Keep only
		// the cause so the key never reaches the logs.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("omdb: request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		c.pause()
		return nil, fmt.Errorf("omdb: key rejected (HTTP 401), pausing for %s", rejectedPause)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("omdb: HTTP %d", resp.StatusCode)
	}

	var body omdbResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("omdb: decoding response: %w", err)
	}
	// OMDb answers "no match" with HTTP 200 and Response:"False".
	if !strings.EqualFold(body.Response, "True") {
		return nil, nil
	}

	out := &Ratings{}
	if v, err := strconv.ParseFloat(body.ImdbRating, 64); err == nil {
		out.IMDb = &v
	}
	for _, r := range body.Ratings {
		if r.Source == "Rotten Tomatoes" {
			if n, err := strconv.Atoi(strings.TrimSuffix(r.Value, "%")); err == nil {
				out.RT = &n
			}
		}
	}
	return out, nil
}

// Cache is a concurrency-safe TTL cache of ratings keyed by movie ID. It lets
// the ratings endpoint serve repeat views without re-querying OMDb. The map is
// bounded by the catalog size: only IDs of existing titles are stored.
type Cache struct {
	mu         sync.RWMutex
	ttl        time.Duration
	failureTTL time.Duration
	now        func() time.Time
	entries    map[string]cacheEntry
}

type cacheEntry struct {
	ratings   *Ratings
	failed    bool
	expiresAt time.Time
}

// NewCache returns a ratings cache that keeps lookups for ttl and failed
// lookups for failureTTL.
func NewCache(ttl, failureTTL time.Duration) *Cache {
	return &Cache{ttl: ttl, failureTTL: failureTTL, now: time.Now, entries: make(map[string]cacheEntry)}
}

// Get returns the cached ratings for id, whether the entry records a failed
// lookup, and whether a fresh entry exists.
func (c *Cache) Get(id string) (ratings *Ratings, failed, ok bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, found := c.entries[id]
	if !found || !c.now().Before(entry.expiresAt) {
		return nil, false, false
	}
	return entry.ratings, entry.failed, true
}

// Set stores ratings for id. A nil ratings value is cached too, so a known
// OMDb miss is not re-fetched until the TTL elapses.
func (c *Cache) Set(id string, ratings *Ratings) {
	c.store(id, cacheEntry{ratings: ratings}, c.ttl)
}

// SetFailure records that a lookup for id failed, so the ratings endpoint
// serves empty ratings without calling OMDb again until failureTTL elapses.
func (c *Cache) SetFailure(id string) {
	c.store(id, cacheEntry{failed: true}, c.failureTTL)
}

func (c *Cache) store(id string, entry cacheEntry, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry.expiresAt = c.now().Add(ttl)
	c.entries[id] = entry
}
