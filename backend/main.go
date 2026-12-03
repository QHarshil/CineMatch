package main

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/harshilc/cinematch-backend/assistant"
	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/embed"
	"github.com/harshilc/cinematch-backend/handlers"
	"github.com/harshilc/cinematch-backend/llm"
	custommw "github.com/harshilc/cinematch-backend/middleware"
	"github.com/harshilc/cinematch-backend/omdb"
	"github.com/harshilc/cinematch-backend/ranker"
	"github.com/harshilc/cinematch-backend/search"
	"github.com/harshilc/cinematch-backend/telemetry"
	"github.com/joho/godotenv"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: cloudLoggingAttr})))

	// The repo-root .env is shared with scripts/. Cloud Run injects env vars
	// directly, so a missing file is expected there.
	if err := godotenv.Load("../.env"); err != nil {
		slog.Info("no ../.env found, reading environment variables directly")
	}

	// Cloud Run sends SIGTERM before stopping an instance; the context stops
	// background work and starts draining in-flight requests.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Tracing is off unless TRACE_EXPORTER is set. It runs before the LLM
	// client is built, which creates its metric instruments.
	shutdownTelemetry, err := telemetry.Setup(ctx, telemetry.Config{
		Exporter:    os.Getenv("TRACE_EXPORTER"),
		ServiceName: "cinematch-backend",
		GCPProject:  os.Getenv("GOOGLE_CLOUD_PROJECT"),
	})
	if err != nil {
		slog.Error("telemetry setup failed", "error", err)
		os.Exit(1)
	}

	jwtSecret := os.Getenv("JWT_SECRET")
	if jwtSecret == "" {
		slog.Error("JWT_SECRET is required but not set")
		os.Exit(1)
	}

	rankerURL := os.Getenv("RANKER_URL")
	if rankerURL == "" {
		rankerURL = "http://localhost:8000"
	}
	// An IAM-only ranker accepts only callers with a Google ID token for its
	// URL. RANKER_AUTH=id_token fetches one from the Cloud Run metadata server.
	var rankerOpts []ranker.Option
	switch auth := os.Getenv("RANKER_AUTH"); auth {
	case "":
	case "id_token":
		rankerOpts = append(rankerOpts, ranker.WithIDTokens(ranker.NewMetadataIDTokens(rankerURL)))
	default:
		slog.Error("RANKER_AUTH must be empty or id_token", "value", auth)
		os.Exit(1)
	}
	movieRanker := ranker.NewClient(rankerURL, envString("RANKER_MODEL", ranker.DefaultModel), rankerOpts...)

	supabase := db.NewSupabaseClient(
		os.Getenv("SUPABASE_URL"),
		os.Getenv("SUPABASE_SECRET_KEY"),
	)

	// Cache top 50 popular movies in memory, refreshed hourly.
	// Serves as fallback when Supabase is temporarily unreachable.
	popularCache := db.NewPopularMoviesCache(ctx, supabase, 1*time.Hour)

	// OMDb supplies IMDb / Rotten Tomatoes scores that TMDB lacks. The key is
	// optional: without it the ratings endpoint returns empty bodies.
	var ratingsFetcher handlers.RatingsFetcher
	if omdbKey := os.Getenv("OMDB_API_KEY"); omdbKey != "" {
		ratingsFetcher = omdb.NewClient(omdbKey)
	} else {
		slog.Info("OMDB_API_KEY not set, movie ratings disabled")
	}
	ratingsCache := omdb.NewCache(24*time.Hour, 15*time.Minute)

	titleSearch := search.NewService(supabase, newQueryEmbedder())
	// Neighbour retrieval reads item_neighbors (migration 0018); off until the
	// table is loaded.
	var pipelineOpts []handlers.PipelineOption
	switch source := os.Getenv("RECOMMEND_CF_SOURCE"); source {
	case "", "off":
	case "ease":
		pipelineOpts = append(pipelineOpts, handlers.WithNeighborRetrieval(supabase))
	default:
		slog.Error("RECOMMEND_CF_SOURCE must be empty, off or ease", "value", source)
		os.Exit(1)
	}
	recommendations := handlers.NewRecommendationPipeline(supabase, movieRanker, popularCache, pipelineOpts...)

	// The assistant speaks the OpenAI chat API, so LLM_BASE_URL can point at
	// Ollama locally or a hosted provider in production. Without it the
	// assistant answers from search alone.
	var chatModel assistant.ChatModel
	if baseURL, model := os.Getenv("LLM_BASE_URL"), os.Getenv("LLM_MODEL"); baseURL != "" && model != "" {
		chatModel = llm.NewClient(llm.Config{
			BaseURL:         baseURL,
			APIKey:          os.Getenv("LLM_API_KEY"),
			Model:           model,
			ReasoningEffort: os.Getenv("LLM_REASONING_EFFORT"),
			Temperature:     0.3,
		})
	} else {
		slog.Info("LLM_BASE_URL or LLM_MODEL not set, assistant serves search results only")
	}
	agent := assistant.New(chatModel, titleSearch, supabase, assistant.RecommenderFunc(
		func(ctx context.Context, userID string) ([]db.Movie, string, error) {
			feed, err := recommendations.Recommend(ctx, userID)
			return feed.Movies, feed.Source, err
		})).WithPreferences(supabase)
	clarifyMode, err := assistant.ParseClarifyMode(os.Getenv("ASSISTANT_CLARIFY_POLICY"))
	if err != nil {
		slog.Error("invalid assistant configuration", "error", err)
		os.Exit(1)
	}
	agent.WithClarifyPolicy(clarifyMode)
	var assistantRunner handlers.AssistantRunner = agent
	var toolsServer *http.Server
	if engine := os.Getenv("ASSISTANT_ENGINE"); engine == assistant.EngineLangGraph {
		assistantRunner, toolsServer = remoteAssistant(agent)
	} else if engine != "" && engine != assistant.EngineGo {
		slog.Error("ASSISTANT_ENGINE must be go or langgraph", "value", engine)
		os.Exit(1)
	}
	assistantLimits := handlers.AssistantLimits{
		UserDailyRuns:     envInt("ASSISTANT_USER_DAILY_RUNS", 25),
		GuestDailyRuns:    envInt("ASSISTANT_GUEST_DAILY_RUNS", 8),
		IPDailyRuns:       envInt("ASSISTANT_IP_DAILY_RUNS", 20),
		GlobalDailyRuns:   envInt("ASSISTANT_DAILY_RUNS", 1000),
		GlobalDailyTokens: envInt("ASSISTANT_DAILY_TOKENS", 2_000_000),
		// 40 minutes of open streams a day. Cloud Run's free tier is about
		// 6,000 vCPU-seconds a day, and the rest of the API needs a share.
		GlobalDailySeconds: envInt("ASSISTANT_DAILY_SECONDS", 2400),
		IPHashKey:          ipHashKey(jwtSecret),
	}

	r := chi.NewRouter()

	// Middleware order matters. RequestID and ClientIP come first so the rate
	// limiter and the logger see the request ID and the real client IP. CORS
	// runs before the limiter so a browser can read its 429. The limiter runs
	// before the logger so a flood of rejected requests writes no log lines.
	// Recoverer sits inside the logger so a panic is logged as a 500.
	// Cloud Run sets TRUSTED_PROXY_HOPS=1; locally the header is ignored.
	// CLIENT_IP_HEADER is set only on IAM-only services behind the edge Worker.
	r.Use(middleware.RequestID)
	r.Use(custommw.ClientIP(envInt("TRUSTED_PROXY_HOPS", 0), os.Getenv("CLIENT_IP_HEADER")))
	r.Use(custommw.CORSHandler(custommw.ParseOrigins(os.Getenv("ALLOWED_ORIGINS"))))
	r.Use(custommw.RateLimiter(envInt("RATE_LIMIT_RPM", 60)))
	r.Use(custommw.StructuredLogger())
	r.Use(middleware.Recoverer)
	r.Use(custommw.SecurityHeaders())
	r.Use(custommw.RequireJSONContentType())
	r.Use(custommw.MaxBodySize(10 * 1024)) // 10KB global body limit

	bootTime := time.Now()

	r.Get("/health", handlers.Health(bootTime))

	// Public endpoints: no auth required. Their bodies do not depend on the
	// caller, so a 200 may be cached by browsers for a minute and by the edge
	// Worker for s-maxage. The catalog changes once a day.
	shortCache := custommw.PublicCache(time.Minute, 5*time.Minute)
	r.With(shortCache).Get("/movies", handlers.ListMovies(supabase, popularCache))
	r.With(custommw.PublicCache(time.Minute, time.Hour)).Get("/movies/{id}", handlers.GetMovieByID(supabase))
	r.With(custommw.PublicCache(time.Hour, 24*time.Hour)).Get("/movies/{id}/ratings", handlers.GetMovieRatings(supabase, ratingsFetcher, ratingsCache))
	r.With(custommw.SearchRateLimiter(), shortCache).Get("/search", handlers.SearchMovies(supabase, popularCache))
	r.With(custommw.SearchRateLimiter(), shortCache).Get("/discover", handlers.DiscoverTitles(titleSearch, popularCache))

	// Authenticated endpoints: require a valid Supabase JWT.
	// jwtSecret is captured once at startup so every request avoids an os.Getenv call.
	r.Group(func(r chi.Router) {
		r.Use(custommw.RequireAuth(jwtSecret, custommw.SupabaseJWKSURL(os.Getenv("SUPABASE_URL"))))
		r.With(custommw.RecommendRateLimiter()).Get("/recommend", handlers.RecommendForUser(recommendations))
		r.With(custommw.WriteRateLimiter()).Post("/interactions", handlers.ToggleInteraction(supabase))
		r.Get("/interactions", handlers.GetMovieInteractionState(supabase))
		r.With(custommw.WriteRateLimiter()).Put("/ratings", handlers.RecordRating(supabase))
		r.With(custommw.AssistantRateLimiter()).Post("/assistant", handlers.RunAssistant(assistantRunner, supabase, assistantLimits))
		r.Get("/assistant/usage", handlers.GetAssistantUsage(assistantRunner, supabase, assistantLimits))
		r.With(custommw.WriteRateLimiter()).Post("/assistant/preferences/forget", handlers.ForgetPreferences(supabase))
		r.With(custommw.WriteRateLimiter()).Post("/assistant/preferences/keep", handlers.KeepPreference(supabase))
	})

	// Cloud Run injects PORT; locally APP_PORT or 8080.
	port := os.Getenv("PORT")
	if port == "" {
		port = os.Getenv("APP_PORT")
	}
	if port == "" {
		port = "8080"
	}

	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      r,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	go func() {
		slog.Info("cinematch backend ready", "port", port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server error", "error", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	slog.Info("shutdown signal received, draining connections")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("graceful shutdown failed", "error", err)
		os.Exit(1)
	}
	if toolsServer != nil {
		if err := toolsServer.Shutdown(shutdownCtx); err != nil {
			slog.Warn("assistant tool server shutdown failed", "error", err)
		}
	}
	if err := shutdownTelemetry(shutdownCtx); err != nil {
		slog.Warn("telemetry shutdown failed", "error", err)
	}
	slog.Info("server stopped cleanly")
}

// defaultEmbedDailyLimit sits just under the Gemini free tier's 1,000
// embedding requests a day.
const defaultEmbedDailyLimit = 950

// newQueryEmbedder returns the query embedder, or nil when GEMINI_API_KEY is
// unset, which runs search on keyword and title matching only. The key belongs
// to a Google Cloud project without billing, so past the free quota Google
// answers 429 instead of billing, and search falls back the same way. Query
// vectors must come from the model that embedded the catalog.
func newQueryEmbedder() embed.Embedder {
	key := os.Getenv("GEMINI_API_KEY")
	if key == "" {
		slog.Info("GEMINI_API_KEY not set, search runs keyword-only")
		return nil
	}
	client := embed.NewClient(key, envString("EMBED_MODEL", embed.DefaultModel))
	return embed.NewBudgeted(client, envInt("EMBED_DAILY_LIMIT", defaultEmbedDailyLimit), 1000)
}

// envString reads a setting, falling back to def when unset.
func envString(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// envInt reads a positive integer setting, falling back to def when unset or
// invalid.
// engineDeadline bounds a LangGraph run. It sits below the handler's 75 s run
// timeout so Go can still serve search results when the engine is slow.
const engineDeadline = 60 * time.Second

// remoteAssistant serves the assistant through the LangGraph engine, which
// runs beside the API (a sidecar on the lab service, a second process
// locally). The engine calls the tools back on an MCP listener. Both
// addresses must be loopback: the engine request carries the run's tool
// token, and the tools must never be reachable from outside the container.
func remoteAssistant(agent *assistant.Agent) (*assistant.RemoteRunner, *http.Server) {
	toolsAddr := envString("ASSISTANT_TOOLS_ADDR", "127.0.0.1:8091")
	engineURL := envString("ASSISTANT_ENGINE_URL", "http://127.0.0.1:8090/run")
	if !isLoopbackHostPort(toolsAddr) {
		slog.Error("ASSISTANT_TOOLS_ADDR must be a loopback host:port", "value", toolsAddr)
		os.Exit(1)
	}
	if u, err := url.Parse(engineURL); err != nil || !isLoopbackHostPort(u.Host) {
		slog.Error("ASSISTANT_ENGINE_URL must point at a loopback address", "value", engineURL)
		os.Exit(1)
	}

	tools := assistant.NewToolServer()
	toolsServer := &http.Server{
		Addr:              toolsAddr,
		Handler:           tools.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      engineDeadline,
	}
	go func() {
		slog.Info("assistant tool server ready", "addr", toolsAddr)
		if err := toolsServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("assistant tool server error", "error", err)
			os.Exit(1)
		}
	}()
	runner := assistant.NewRemoteRunner(agent, tools, assistant.RemoteConfig{
		EngineURL:   engineURL,
		ToolsURL:    "http://" + toolsAddr + "/",
		Engine:      assistant.EngineLangGraph,
		Model:       os.Getenv("LLM_MODEL"),
		Temperature: 0.3,
		MaxTokens:   800,
		Deadline:    engineDeadline,
	})
	slog.Info("assistant engine", "engine", assistant.EngineLangGraph, "url", engineURL)
	return runner, toolsServer
}

// isLoopbackHostPort reports whether hostPort names a loopback IP or localhost.
func isLoopbackHostPort(hostPort string) bool {
	host, _, err := net.SplitHostPort(hostPort)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return def
}

// ipHashKey derives a key for hashing client IPs from a server secret, so the
// audit log never holds raw addresses and the hashes cannot be reversed by
// hashing every IPv4 address.
func ipHashKey(secret string) []byte {
	sum := sha256.Sum256([]byte("assistant-ip-quota:" + secret))
	return sum[:]
}

// cloudLoggingAttr renames slog's level and msg keys to the severity and
// message fields Cloud Logging reads, so each line is indexed as a
// structured entry with the right severity.
func cloudLoggingAttr(groups []string, a slog.Attr) slog.Attr {
	if len(groups) > 0 {
		return a
	}
	switch a.Key {
	case slog.LevelKey:
		a.Key = "severity"
	case slog.MessageKey:
		a.Key = "message"
	}
	return a
}
