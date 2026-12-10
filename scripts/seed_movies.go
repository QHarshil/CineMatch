// seed_movies populates the Supabase movies catalog with TMDB data and Gemini
// embeddings. It seeds movies and/or TV shows, restricted to a set of original
// languages, in popularity order (initial seed) or by most recent release (the
// freshness cron). With --reembed it re-embeds the existing catalog in place
// instead. A seed or re-embed that writes vectors ends by recomputing each
// title's stored similar titles; --refresh-similar does only that. --ratings
// stores IMDb and Rotten Tomatoes scores from OMDb for titles not checked in
// the last 25 days, at most 900 a run to stay under the free daily quota.
//
// Usage:
//
//	go run . [--dry-run] [--media movie|tv|both] [--mode popular|recent] [--count N] [--languages en,ko]
//	go run . --reembed [--dry-run]
//	go run . --refresh-similar
//	go run . --ratings
//
// Examples:
//
//	go run . --media both --count 700                       # initial catalog (en, ko)
//	go run . --media both --mode recent --count 100         # monthly refresh
//	go run . --media both --languages en                    # English only
//	go run . --reembed --dry-run                            # count rows not yet on EMBED_MODEL
//
// Required env vars: SUPABASE_URL and SUPABASE_SECRET_KEY; GEMINI_API_KEY
// except with --refresh-similar or --ratings; TMDB_READ_ACCESS_TOKEN for a
// seed; OMDB_API_KEY with --ratings. EMBED_MODEL defaults to
// gemini-embedding-001. Reads ../.env relative to the scripts/ directory, then
// falls back to process environment.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"
)

const (
	tmdbBaseURL = "https://api.themoviedb.org/3"

	tmdbPageSize    = 20
	upsertBatchSize = 50

	// 260ms between TMDB page requests keeps us under the 40 req/10s limit
	// while accounting for small network latency variance.
	tmdbRequestDelay = 260 * time.Millisecond
)

type tmdbGenre struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// tmdbItem holds the fields shared by TMDB movie and TV results. Movies use
// title/release_date; TV shows use name/first_air_date. mediaType is set by the
// seeder, not decoded from the API.
type tmdbItem struct {
	mediaType        string
	ID               int     `json:"id"`
	Title            string  `json:"title"`
	Name             string  `json:"name"`
	Overview         string  `json:"overview"`
	GenreIDs         []int   `json:"genre_ids"`
	ReleaseDate      string  `json:"release_date"`
	FirstAirDate     string  `json:"first_air_date"`
	PosterPath       string  `json:"poster_path"`
	BackdropPath     string  `json:"backdrop_path"`
	VoteAverage      float64 `json:"vote_average"`
	Popularity       float64 `json:"popularity"`
	OriginalLanguage string  `json:"original_language"`
}

// displayTitle returns the movie title or TV show name, whichever is present.
func (t tmdbItem) displayTitle() string {
	if t.Title != "" {
		return t.Title
	}
	return t.Name
}

// dateString returns the release date (movie) or first air date (TV).
func (t tmdbItem) dateString() string {
	if t.ReleaseDate != "" {
		return t.ReleaseDate
	}
	return t.FirstAirDate
}

// movieRow holds the catalog metadata the seeder writes to Supabase's movies
// table. A row upserted without the embedding columns keeps the vector it
// already has, or none for a new title.
type movieRow struct {
	TmdbID           int      `json:"tmdb_id"`
	MediaType        string   `json:"media_type"`
	Title            string   `json:"title"`
	Overview         string   `json:"overview"`
	Genres           []string `json:"genres"`
	ReleaseYear      int      `json:"release_year"`
	PosterPath       string   `json:"poster_path"`
	BackdropPath     string   `json:"backdrop_path"`
	VoteAverage      float64  `json:"vote_average"`
	Popularity       float64  `json:"popularity"`
	OriginalLanguage string   `json:"original_language"`
}

// embeddedMovieRow is a movieRow with its vector and the model that made it.
// pgvector accepts a JSON array for vector columns over the PostgREST API.
type embeddedMovieRow struct {
	movieRow
	Embedding      []float64 `json:"embedding"`
	EmbeddingModel string    `json:"embedding_model"`
}

func main() {
	dryRun := flag.Bool("dry-run", false, "fetch and embed without writing to the database; with --reembed, count rows and embed nothing")
	media := flag.String("media", "movie", "which catalog to seed: movie | tv | both")
	mode := flag.String("mode", "popular", "ordering: popular (most popular) | recent (newest releases)")
	count := flag.Int("count", 500, "number of titles to fetch per media type (split across languages)")
	languages := flag.String("languages", "en,ko", "comma-separated TMDB original-language codes to include")
	reembed := flag.Bool("reembed", false, "re-embed every catalog row not yet embedded with EMBED_MODEL, in place; safe to stop and rerun")
	refreshSimilar := flag.Bool("refresh-similar", false, "only recompute each title's stored similar titles from the current vectors")
	ratings := flag.Bool("ratings", false, fmt.Sprintf("only store OMDb scores for titles unchecked in %d days, up to %d lookups", int(ratingsMaxAge.Hours()/24), omdbLookupsPerRun))
	flag.Parse()

	if *refreshSimilar && (*reembed || *dryRun || *ratings) {
		slog.Error("--refresh-similar runs alone, without --reembed, --dry-run or --ratings")
		os.Exit(1)
	}
	if *ratings && (*reembed || *dryRun) {
		slog.Error("--ratings runs alone, without --reembed or --dry-run")
		os.Exit(1)
	}

	mediaTypes, err := parseMediaTypes(*media)
	if err != nil {
		slog.Error("invalid --media", "error", err)
		os.Exit(1)
	}
	if *mode != "popular" && *mode != "recent" {
		slog.Error("invalid --mode, want popular or recent", "got", *mode)
		os.Exit(1)
	}
	langs := parseLanguages(*languages)

	// The seeder is run from scripts/ so secrets are one level up.
	if err := godotenv.Load("../.env"); err != nil {
		slog.Info("no ../.env found, reading environment variables directly")
	}

	cfg := struct {
		tmdbToken, geminiKey, omdbKey, embedModel, supabaseURL, supabaseKey string
	}{
		tmdbToken:   os.Getenv("TMDB_READ_ACCESS_TOKEN"),
		omdbKey:     os.Getenv("OMDB_API_KEY"),
		geminiKey:   os.Getenv("GEMINI_API_KEY"),
		embedModel:  strings.TrimPrefix(os.Getenv("EMBED_MODEL"), "models/"),
		supabaseURL: strings.TrimSuffix(os.Getenv("SUPABASE_URL"), "/"),
		supabaseKey: os.Getenv("SUPABASE_SECRET_KEY"),
	}
	if cfg.embedModel == "" {
		cfg.embedModel = defaultEmbeddingModel
	}
	required := "SUPABASE_URL, SUPABASE_SECRET_KEY"
	missing := cfg.supabaseURL == "" || cfg.supabaseKey == ""
	switch {
	case *ratings:
		required = "OMDB_API_KEY, " + required
		missing = missing || cfg.omdbKey == ""
	case *refreshSimilar:
	case *reembed:
		required = "GEMINI_API_KEY, " + required
		missing = missing || cfg.geminiKey == ""
	default:
		required = "TMDB_READ_ACCESS_TOKEN, GEMINI_API_KEY, " + required
		missing = missing || cfg.tmdbToken == "" || cfg.geminiKey == ""
	}
	if missing {
		slog.Error("missing required env vars", "required", required)
		os.Exit(1)
	}

	// Ctrl-C stops embedding. A seed still saves what it embedded, and a
	// re-embed has already saved each row as its batch returned.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client := &http.Client{Timeout: 30 * time.Second}
	catalog := &catalogClient{client: client, baseURL: cfg.supabaseURL, key: cfg.supabaseKey}

	if *refreshSimilar {
		if err := refreshSimilarTitles(ctx, catalog); err != nil {
			slog.Error("similar-title refresh stopped", "error", err)
			os.Exit(1)
		}
		return
	}
	if *ratings {
		if err := refreshRatings(ctx, catalog, newOMDbClient(cfg.omdbKey), time.Now()); err != nil {
			slog.Error("ratings refresh stopped", "error", err)
			os.Exit(1)
		}
		return
	}

	embedder := newDocumentEmbedder(client, cfg.geminiKey, cfg.embedModel)

	if *reembed {
		if err := reembedCatalog(ctx, catalog, embedder, cfg.embedModel, *dryRun); err != nil {
			slog.Error("re-embed stopped", "error", err)
			if errors.Is(err, errRateLimited) {
				slog.Info("the free tier's daily quota resets at midnight Pacific; run --reembed again to continue")
			}
			os.Exit(1)
		}
		return
	}

	slog.Info("fetching TMDB genre lists")
	genreMap, err := fetchGenreMap(client, cfg.tmdbToken, mediaTypes)
	if err != nil {
		slog.Error("genre fetch failed", "error", err)
		os.Exit(1)
	}
	slog.Info("genre map loaded", "genres", len(genreMap))

	var items []tmdbItem
	for _, mt := range mediaTypes {
		slog.Info("fetching from TMDB", "media", mt, "mode", *mode, "languages", langs, "target", *count)
		fetched, err := fetchItems(client, cfg.tmdbToken, mt, *mode, *count, langs)
		if err != nil {
			slog.Error("fetch failed", "media", mt, "error", err)
			os.Exit(1)
		}
		items = append(items, fetched...)
	}
	items = deduplicate(items)
	slog.Info("items after deduplication", "count", len(items))

	texts := make([]string, len(items))
	for i, it := range items {
		texts[i] = buildEmbeddingText(it.displayTitle(), it.Overview)
	}
	slog.Info("generating embeddings", "model", cfg.embedModel, "texts", len(texts),
		"batches", len(splitBatches(texts)), "batch_interval", batchInterval)
	vectors, embedErr := embedder.embedDocuments(ctx, texts)
	if embedErr != nil {
		// The rest are saved without vectors; --reembed fills them in.
		slog.Warn("embedding stopped early", "error", embedErr, "embedded", len(vectors), "not_embedded", len(items)-len(vectors))
	}
	embedded, unembedded := catalogRows(items, vectors, genreMap, cfg.embedModel)

	if *dryRun {
		slog.Info("dry-run mode: skipping database writes", "would_upsert", len(embedded)+len(unembedded))
		return
	}

	slog.Info("upserting to Supabase", "embedded", len(embedded), "without_embedding", len(unembedded), "batch_size", upsertBatchSize)
	upserted, err := upsertMovies(client, cfg.supabaseURL, cfg.supabaseKey, embedded)
	if err == nil {
		var n int
		n, err = upsertMovies(client, cfg.supabaseURL, cfg.supabaseKey, unembedded)
		upserted += n
	}
	if err != nil {
		slog.Error("upsert failed", "error", err, "upserted_before_failure", upserted)
		os.Exit(1)
	}
	slog.Info("seed complete", "upserted", upserted)
	if len(unembedded) > 0 {
		slog.Warn("some titles were saved without embeddings; run go run . --reembed once the quota resets", "count", len(unembedded))
	}
	// Rows upserted without a vector keep the one they had, so only new
	// vectors change anyone's neighbours.
	if len(embedded) > 0 {
		if err := refreshSimilarTitles(ctx, catalog); err != nil {
			slog.Error("similar-title refresh stopped; rerun with --refresh-similar", "error", err)
			os.Exit(1)
		}
	}
}

// fetchGenreMap returns a merged map of TMDB genre ID -> name across the
// requested media types. Movie and TV genre lists overlap but each has a few
// unique entries; merging keeps a single lookup table.
func fetchGenreMap(client *http.Client, token string, mediaTypes []string) (map[int]string, error) {
	genreMap := make(map[int]string)
	for _, mt := range mediaTypes {
		resp, err := tmdbGET(client, token, "/genre/"+mt+"/list", map[string]string{"language": "en"})
		if err != nil {
			return nil, fmt.Errorf("fetching %s genre list: %w", mt, err)
		}
		var body struct {
			Genres []tmdbGenre `json:"genres"`
		}
		err = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("decoding %s genre list: %w", mt, err)
		}
		for _, g := range body.Genres {
			genreMap[g.ID] = g.Name
		}
	}
	return genreMap, nil
}

// fetchItems pages through TMDB discover for one media type across the given
// original languages, returning up to count items (split evenly across
// languages) with mediaType stamped on each.
func fetchItems(client *http.Client, token, mediaType, mode string, count int, languages []string) ([]tmdbItem, error) {
	perLang := count / len(languages)
	if perLang < 1 {
		perLang = count
	}
	items := make([]tmdbItem, 0, count)
	firstRequest := true

	for _, lang := range languages {
		pages := (perLang + tmdbPageSize - 1) / tmdbPageSize
		collected := 0
		for page := 1; page <= pages && collected < perLang; page++ {
			if !firstRequest {
				time.Sleep(tmdbRequestDelay)
			}
			firstRequest = false

			params := discoverParams(mediaType, mode, page)
			params["with_original_language"] = lang

			resp, err := tmdbGET(client, token, "/discover/"+mediaType, params)
			if err != nil {
				return nil, fmt.Errorf("discover %s [%s] page %d: %w", mediaType, lang, page, err)
			}
			var body struct {
				Results []tmdbItem `json:"results"`
			}
			jsonErr := json.NewDecoder(resp.Body).Decode(&body)
			resp.Body.Close()
			if jsonErr != nil {
				return nil, fmt.Errorf("decoding %s [%s] page %d: %w", mediaType, lang, page, jsonErr)
			}
			if len(body.Results) == 0 {
				break // no more results for this language
			}

			for i := range body.Results {
				if collected >= perLang {
					break
				}
				body.Results[i].mediaType = mediaType
				items = append(items, body.Results[i])
				collected++
			}
			slog.Info("tmdb page fetched", "media", mediaType, "lang", lang, "page", page, "running_total", len(items))
		}
	}
	return items, nil
}

// discoverParams builds the /discover query for a media type and ordering mode.
// "recent" sorts by release date and loosens the vote-count floor so brand-new
// titles (which have few votes) still appear; "popular" sorts by popularity.
func discoverParams(mediaType, mode string, page int) map[string]string {
	params := map[string]string{
		"include_adult": "false",
		"language":      "en-US",
		"page":          strconv.Itoa(page),
	}
	today := time.Now().UTC().Format("2006-01-02")

	dateField := "primary_release_date"
	if mediaType == "tv" {
		dateField = "first_air_date"
	} else {
		params["include_video"] = "false"
	}
	params[dateField+".lte"] = today // never seed unreleased titles

	if mode == "recent" {
		params["sort_by"] = dateField + ".desc"
		params["vote_count.gte"] = "10"
	} else {
		params["sort_by"] = "popularity.desc"
		params["vote_count.gte"] = "50" // exclude obscure titles with too few votes to trust ratings
	}
	return params
}

// tmdbGET performs an authenticated GET request to the TMDB API.
func tmdbGET(client *http.Client, token, path string, params map[string]string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, tmdbBaseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("building TMDB request for %s: %w", path, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	if len(params) > 0 {
		q := req.URL.Query()
		for k, v := range params {
			q.Set(k, v)
		}
		req.URL.RawQuery = q.Encode()
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("TMDB GET %s: %w", path, err)
	}
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return nil, fmt.Errorf("TMDB %s returned %d: %s", path, resp.StatusCode, string(body))
	}
	return resp, nil
}

// catalogRows pairs each item with its vector. vectors covers a prefix of
// items, the ones embedded before any failure; the rest come back as
// metadata-only rows.
func catalogRows(items []tmdbItem, vectors [][]float64, genreMap map[int]string, model string) ([]embeddedMovieRow, []movieRow) {
	embedded := make([]embeddedMovieRow, 0, len(vectors))
	unembedded := make([]movieRow, 0, len(items)-len(vectors))
	for i, item := range items {
		row := movieRow{
			TmdbID:           item.ID,
			MediaType:        item.mediaType,
			Title:            item.displayTitle(),
			Overview:         item.Overview,
			Genres:           genreNamesFromIDs(item.GenreIDs, genreMap),
			ReleaseYear:      extractReleaseYear(item.dateString()),
			PosterPath:       item.PosterPath,
			BackdropPath:     item.BackdropPath,
			VoteAverage:      item.VoteAverage,
			Popularity:       item.Popularity,
			OriginalLanguage: item.OriginalLanguage,
		}
		if i < len(vectors) {
			embedded = append(embedded, embeddedMovieRow{movieRow: row, Embedding: vectors[i], EmbeddingModel: model})
		} else {
			unembedded = append(unembedded, row)
		}
	}
	return embedded, unembedded
}

// upsertMovies sends rows to Supabase in batches, using (tmdb_id, media_type) as
// the conflict target so re-running the seeder updates existing rows. Only the
// columns in the payload are updated. Requires the composite unique index from
// the media_type migration.
func upsertMovies[Row movieRow | embeddedMovieRow](client *http.Client, supabaseURL, serviceKey string, rows []Row) (int, error) {
	total := 0
	for i := 0; i < len(rows); i += upsertBatchSize {
		end := i + upsertBatchSize
		if end > len(rows) {
			end = len(rows)
		}
		batch := rows[i:end]

		body, err := json.Marshal(batch)
		if err != nil {
			return total, fmt.Errorf("marshalling batch starting at index %d: %w", i, err)
		}

		req, err := http.NewRequest(
			http.MethodPost,
			supabaseURL+"/rest/v1/movies?on_conflict=tmdb_id,media_type",
			bytes.NewReader(body),
		)
		if err != nil {
			return total, fmt.Errorf("building upsert request: %w", err)
		}
		req.Header.Set("apikey", serviceKey)
		req.Header.Set("Authorization", "Bearer "+serviceKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Prefer", "resolution=merge-duplicates,return=minimal")

		resp, err := client.Do(req)
		if err != nil {
			return total, fmt.Errorf("upsert request failed: %w", err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode >= 400 {
			return total, fmt.Errorf("supabase upsert returned %d: %s", resp.StatusCode, string(respBody))
		}

		total += len(batch)
		slog.Info("batch upserted", "batch_size", len(batch), "running_total", total)
	}
	return total, nil
}

// parseMediaTypes expands the --media flag into the list of TMDB media types to seed.
func parseMediaTypes(media string) ([]string, error) {
	switch strings.ToLower(strings.TrimSpace(media)) {
	case "movie":
		return []string{"movie"}, nil
	case "tv":
		return []string{"tv"}, nil
	case "both", "all":
		return []string{"movie", "tv"}, nil
	default:
		return nil, fmt.Errorf("want movie, tv, or both; got %q", media)
	}
}

// parseLanguages splits the --languages flag into TMDB original-language codes,
// defaulting to English if the flag is empty.
func parseLanguages(languages string) []string {
	var out []string
	for _, part := range strings.Split(languages, ",") {
		if code := strings.ToLower(strings.TrimSpace(part)); code != "" {
			out = append(out, code)
		}
	}
	if len(out) == 0 {
		return []string{"en"}
	}
	return out
}

// deduplicate removes items sharing the same (media_type, tmdb_id). TMDB's
// pagination occasionally repeats a title across pages when its popularity
// shifts between requests, and movie/TV IDs are separate namespaces.
func deduplicate(items []tmdbItem) []tmdbItem {
	seen := make(map[string]bool, len(items))
	unique := make([]tmdbItem, 0, len(items))
	for _, it := range items {
		key := it.mediaType + ":" + strconv.Itoa(it.ID)
		if !seen[key] {
			seen[key] = true
			unique = append(unique, it)
		}
	}
	return unique
}

// buildEmbeddingText constructs the string that gets embedded.
// Combining title and overview gives the model enough semantic signal to distinguish
// similarly-named titles and capture genre/tone from the description.
func buildEmbeddingText(title, overview string) string {
	if overview == "" {
		return title
	}
	return title + ". " + overview
}

// genreNamesFromIDs maps TMDB genre IDs to human-readable names using the pre-fetched genre map.
// IDs not present in the map are silently skipped (can happen if TMDB adds genres without notice).
func genreNamesFromIDs(ids []int, genreMap map[int]string) []string {
	names := make([]string, 0, len(ids))
	for _, id := range ids {
		if name, ok := genreMap[id]; ok {
			names = append(names, name)
		}
	}
	return names
}

// extractReleaseYear parses the 4-digit year from a TMDB date string ("YYYY-MM-DD").
// Returns 0 if the string is absent or malformed.
func extractReleaseYear(releaseDate string) int {
	if len(releaseDate) < 4 {
		return 0
	}
	year, err := strconv.Atoi(releaseDate[:4])
	if err != nil {
		return 0
	}
	return year
}
