package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

const (
	omdbBaseURL = "https://www.omdbapi.com/"
	// OMDb's free key allows 1,000 requests a day. The rest is headroom for
	// lookups made by hand with the same key.
	omdbLookupsPerRun = 900
	// Scores drift slowly. Below 28 days so the monthly run on the 1st finds
	// every title the previous month's run checked due again.
	ratingsMaxAge   = 25 * 24 * time.Hour
	ratingsPageSize = 1000
	// A stalled OMDb ends the run after a minute or so, well before the
	// workflow's step timeout, so the site rebuild still runs.
	omdbTimeout                = 10 * time.Second
	maxConsecutiveOMDbFailures = 5
)

var (
	// errOMDbLimit means the key's daily requests are spent. The run stops
	// cleanly, and the next run picks up where it left off.
	errOMDbLimit = errors.New("omdb daily request limit reached")
	// errOMDbKey means OMDb refused the key itself, which no retry fixes.
	errOMDbKey = errors.New("omdb rejected the api key")
)

// omdbClient looks up IMDb and Rotten Tomatoes scores by title, year and type.
type omdbClient struct {
	client  *http.Client
	baseURL string
	key     string
	limiter *rate.Limiter
}

func newOMDbClient(key string) *omdbClient {
	// OMDb publishes no per-second limit. Ten a second at most avoids bursts.
	return &omdbClient{client: &http.Client{Timeout: omdbTimeout}, baseURL: omdbBaseURL, key: key, limiter: rate.NewLimiter(10, 1)}
}

// titleScores is one title's scores. A nil field is a score OMDb does not have.
type titleScores struct {
	IMDb *float64
	RT   *int
}

type omdbAnswer struct {
	Response   string `json:"Response"`
	Error      string `json:"Error"`
	ImdbRating string `json:"imdbRating"`
	Ratings    []struct {
		Source string `json:"Source"`
		Value  string `json:"Value"`
	} `json:"Ratings"`
}

// lookup returns a title's scores, or empty scores when OMDb has no match.
// Any other OMDb error is returned, so stored scores are never replaced by an
// empty row on a bad answer.
func (c *omdbClient) lookup(ctx context.Context, title string, year int, mediaType string) (titleScores, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return titleScores{}, err
	}
	q := url.Values{"apikey": {c.key}, "t": {title}, "type": {"movie"}}
	if mediaType == "tv" {
		q.Set("type", "series")
	}
	if year > 0 {
		q.Set("y", strconv.Itoa(year))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"?"+q.Encode(), nil)
	if err != nil {
		return titleScores{}, fmt.Errorf("building omdb request: %w", err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		// *url.Error quotes the URL, which carries the key.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return titleScores{}, fmt.Errorf("omdb request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return titleScores{}, fmt.Errorf("reading omdb answer: %w", err)
	}
	var answer omdbAnswer
	decodeErr := json.Unmarshal(body, &answer)
	if resp.StatusCode == http.StatusUnauthorized {
		// OMDb answers both a spent quota and a bad key with 401.
		if strings.Contains(strings.ToLower(answer.Error), "limit") {
			return titleScores{}, errOMDbLimit
		}
		return titleScores{}, fmt.Errorf("%w: %s", errOMDbKey, answer.Error)
	}
	if resp.StatusCode != http.StatusOK {
		return titleScores{}, fmt.Errorf("omdb returned %d", resp.StatusCode)
	}
	if decodeErr != nil {
		return titleScores{}, fmt.Errorf("decoding omdb answer: %w", decodeErr)
	}
	if strings.EqualFold(answer.Response, "True") {
		return answer.scores(), nil
	}
	// OMDb answers every error with HTTP 200 and Response "False". Only
	// "Movie not found!" and "Series not found!" mean it has no such title;
	// others, such as "Error getting data.", say nothing about the title.
	if strings.Contains(strings.ToLower(answer.Error), "not found") {
		return titleScores{}, nil
	}
	return titleScores{}, fmt.Errorf("omdb error: %s", answer.Error)
}

// scores keeps only values the movie_ratings checks accept. OMDb writes "N/A"
// for a missing score.
func (a omdbAnswer) scores() titleScores {
	var s titleScores
	if v, err := strconv.ParseFloat(a.ImdbRating, 64); err == nil && v >= 0 && v <= 10 {
		s.IMDb = &v
	}
	for _, r := range a.Ratings {
		if r.Source != "Rotten Tomatoes" {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimSuffix(r.Value, "%")); err == nil && n >= 0 && n <= 100 {
			s.RT = &n
		}
	}
	return s
}

// ratedTitle is a catalog row with the time its scores were last checked,
// nil if never.
type ratedTitle struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	ReleaseYear int     `json:"release_year"`
	MediaType   string  `json:"media_type"`
	Popularity  float64 `json:"popularity"`
	Ratings     *struct {
		CheckedAt time.Time `json:"checked_at"`
	} `json:"movie_ratings"`
}

// titlesDueForRatings orders the titles to look up: never-checked titles,
// most popular first, then titles checked over ratingsMaxAge ago, oldest
// check first.
func titlesDueForRatings(titles []ratedTitle, now time.Time) []ratedTitle {
	var unchecked, stale []ratedTitle
	for _, t := range titles {
		switch {
		case t.Ratings == nil:
			unchecked = append(unchecked, t)
		case now.Sub(t.Ratings.CheckedAt) > ratingsMaxAge:
			stale = append(stale, t)
		}
	}
	slices.SortStableFunc(unchecked, func(a, b ratedTitle) int {
		switch {
		case a.Popularity > b.Popularity:
			return -1
		case a.Popularity < b.Popularity:
			return 1
		}
		return 0
	})
	slices.SortStableFunc(stale, func(a, b ratedTitle) int {
		return a.Ratings.CheckedAt.Compare(b.Ratings.CheckedAt)
	})
	return append(unchecked, stale...)
}

// refreshRatings stores OMDb scores for up to omdbLookupsPerRun due titles.
// Each title is saved as soon as OMDb answers, so a stopped run loses
// nothing. A spent quota ends the run, without an error once something was
// saved. A rejected key, a failed write or five failed lookups in a row end it
// with an error. Any other failed lookup is skipped and retried on the next
// run.
func refreshRatings(ctx context.Context, catalog *catalogClient, omdb *omdbClient, now time.Time) error {
	titles, err := catalog.ratedTitles(ctx)
	if err != nil {
		return err
	}
	due := titlesDueForRatings(titles, now)
	batch := due[:min(len(due), omdbLookupsPerRun)]
	slog.Info("ratings plan", "titles", len(titles), "due", len(due), "this_run", len(batch))

	saved, failed, failedInARow := 0, 0, 0
	for _, t := range batch {
		scores, err := omdb.lookup(ctx, t.Title, t.ReleaseYear, t.MediaType)
		if errors.Is(err, errOMDbLimit) {
			slog.Info("OMDb daily limit reached; run --ratings again tomorrow", "saved", saved, "still_due", len(due)-saved)
			if saved == 0 {
				// Nothing refreshed, so the monthly run should not look green.
				return err
			}
			return nil
		}
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, errOMDbKey) {
				return err
			}
			slog.Warn("omdb lookup failed", "movie_id", t.ID, "error", err)
			failed++
			failedInARow++
			if failedInARow == maxConsecutiveOMDbFailures {
				return fmt.Errorf("%d omdb lookups in a row failed, last: %w", failedInARow, err)
			}
			continue
		}
		failedInARow = 0
		if err := catalog.saveRatings(ctx, t.ID, scores, now); err != nil {
			return err
		}
		saved++
	}
	slog.Info("ratings refreshed", "saved", saved, "failed", failed, "still_due", len(due)-saved)
	if failed > 0 && saved == 0 {
		return fmt.Errorf("all %d omdb lookups failed", failed)
	}
	return nil
}

func (c *catalogClient) ratedTitles(ctx context.Context) ([]ratedTitle, error) {
	var titles []ratedTitle
	for {
		q := url.Values{
			"select": {"id,title,release_year,media_type,popularity,movie_ratings(checked_at)"},
			"order":  {"id"},
			"limit":  {strconv.Itoa(ratingsPageSize)},
			"offset": {strconv.Itoa(len(titles))},
		}
		_, body, err := c.send(ctx, http.MethodGet, "/rest/v1/movies", q, nil, "")
		if err != nil {
			return nil, fmt.Errorf("reading titles for ratings: %w", err)
		}
		var page []ratedTitle
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("decoding titles for ratings: %w", err)
		}
		titles = append(titles, page...)
		if len(page) < ratingsPageSize {
			return titles, nil
		}
	}
}

func (c *catalogClient) saveRatings(ctx context.Context, movieID string, scores titleScores, checkedAt time.Time) error {
	payload := map[string]any{
		"movie_id":    movieID,
		"imdb_rating": scores.IMDb,
		"rt_rating":   scores.RT,
		"checked_at":  checkedAt.UTC().Format(time.RFC3339),
	}
	q := url.Values{"on_conflict": {"movie_id"}}
	if _, _, err := c.send(ctx, http.MethodPost, "/rest/v1/movie_ratings", q, payload, "resolution=merge-duplicates,return=minimal"); err != nil {
		return fmt.Errorf("saving ratings for movie %s: %w", movieID, err)
	}
	return nil
}
