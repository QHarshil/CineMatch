package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/harshilc/cinematch-backend/db"
)

// PreferenceStore reads and writes the person's preference facets.
// Implemented by db.SupabaseClient.
type PreferenceStore interface {
	ActivePreferences(ctx context.Context, userID, conversationID string) ([]db.PreferenceFacet, error)
	UpsertPreference(ctx context.Context, w db.PreferenceWrite) (db.PreferenceWriteResult, error)
}

const (
	toolGetPreferences   = "get_preferences"
	toolUpdatePreference = "update_preference"

	// Preference tools have their own caps and do not count toward the run's
	// catalog tool cap. Each write is one database call, so the caps bound a
	// run's writes as the run cap bounds its searches.
	maxPreferenceWrites = 4
	maxPreferenceReads  = 2
	// avoidHeadroom extra results are fetched when strong avoids may remove
	// some, so a search still fills its limit.
	avoidHeadroom = 5
	// preferenceLoadTimeout bounds the read at the start of a run. A slow read
	// starts the run without facets.
	preferenceLoadTimeout = 2 * time.Second
)

// Facets, polarities and strengths as stored in preference_facets.
const (
	facetGenre     = "genre"
	facetLanguage  = "language"
	facetEra       = "era"
	facetRuntime   = "runtime"
	facetRating    = "rating_floor"
	facetMediaType = "media_type"

	polarityPrefer = "prefer"
	polarityAvoid  = "avoid"

	strengthMild   = "mild"
	strengthStrong = "strong"
	strengthMust   = "must"
)

// preferenceVocab is the preference_vocab seed in migration 0017; a test
// keeps the two equal.
var preferenceVocab = map[string][]string{
	facetGenre: {"action", "adventure", "animation", "comedy", "crime", "documentary", "drama", "family",
		"fantasy", "science fiction", "history", "horror", "music", "mystery", "romance", "thriller",
		"war", "western", "kids", "politics", "reality", "talk", "news", "soap"},
	facetLanguage:  {"en", "ko", "ja", "es", "fr", "it", "zh", "hi", "pt", "de", "ru", "sv", "no", "da"},
	facetEra:       {"pre1970", "1970s", "1980s", "1990s", "2000s", "2010s", "2020s"},
	facetRuntime:   {"le90", "le120", "le150"},
	facetRating:    {"6", "7", "8"},
	facetMediaType: {"movie", "tv"},
}

// genreWords are the words that count as the person naming a genre. Every
// value is a genreVocab key or a plural or plain-word form of one.
var genreWords = map[string][]string{
	"action":          {"action"},
	"adventure":       {"adventure", "adventures"},
	"animation":       {"animation", "animated", "anime", "cartoon", "cartoons"},
	"comedy":          {"comedy", "comedies", "funny"},
	"crime":           {"crime"},
	"documentary":     {"documentary", "documentaries"},
	"drama":           {"drama", "dramas"},
	"family":          {"family"},
	"fantasy":         {"fantasy"},
	"science fiction": {"science fiction", "sci-fi", "scifi"},
	"history":         {"history", "historical"},
	"horror":          {"horror", "scary"},
	"music":           {"music", "musical", "musicals"},
	"mystery":         {"mystery", "mysteries"},
	"romance":         {"romance", "romantic", "romances", "romcom", "rom-com", "romcoms", "rom-coms"},
	"thriller":        {"thriller", "thrillers"},
	"war":             {"war"},
	"western":         {"western", "westerns"},
	"kids":            {"kids", "children"},
	"politics":        {"politics", "political"},
	"reality":         {"reality"},
	"talk":            {"talk show", "talk shows"},
	"news":            {"news"},
	"soap":            {"soap", "soaps", "soap opera", "soap operas"},
}

// languageWords maps each language code to the names that count as the
// person naming it. The first name is the label.
var languageWords = map[string][]string{
	"en": {"english"}, "ko": {"korean", "k-drama", "k-dramas", "kdrama", "kdramas"},
	"ja": {"japanese"}, "es": {"spanish"}, "fr": {"french"}, "it": {"italian"},
	"zh": {"chinese", "mandarin", "cantonese"}, "hi": {"hindi", "bollywood"},
	"pt": {"portuguese", "brazilian"}, "de": {"german"}, "ru": {"russian"},
	"sv": {"swedish"}, "no": {"norwegian"}, "da": {"danish"},
}

var mediaWords = map[string][]string{
	"movie": {"movie", "movies", "film", "films"},
	"tv":    {"tv", "series", "show", "shows", "season", "seasons", "episode", "episodes"},
}

// Runtime and rating facets are evidenced by the person talking about length
// or ratings at all; the value itself is usually a number they typed.
var (
	runtimeWords = []string{"short", "shorter", "quick", "long", "longer", "length", "runtime",
		"minute", "minutes", "min", "mins", "hour", "hours"}
	ratingWords = []string{"rated", "rating", "ratings", "highly", "acclaimed", "score", "scores",
		"stars", "reviews", "reviewed", "critically", "imdb"}
	eraWords = map[string][]string{
		"pre1970": {"classic", "classics", "black and white", "before 1970", "1960s", "60s", "1950s", "50s", "1940s", "40s"},
		"1970s":   {"1970s", "70s", "seventies"},
		"1980s":   {"1980s", "80s", "eighties"},
		"1990s":   {"1990s", "90s", "nineties"},
		"2000s":   {"2000s", "noughties", "aughts"},
		"2010s":   {"2010s"},
		"2020s":   {"2020s", "recent", "latest"},
	}
	runtimeMinutes = map[string]int{"le90": 90, "le120": 120, "le150": 150}
	yearToken      = regexp.MustCompile(`^(19|20)\d\d$`)
	decadeShort    = regexp.MustCompile(`^'?(\d0)s$`)
	decadeLong     = regexp.MustCompile(`^((?:19|20)\d0)s$`)
)

// eraYears is the release-year range of an era value.
func eraYears(era string) (minYear, maxYear int) {
	if era == "pre1970" {
		return 0, 1969
	}
	start, _ := strconv.Atoi(strings.TrimSuffix(era, "s"))
	return start, start + 9
}

// normalizeFacetValue maps what the model sent to a vocabulary value. ok is
// false when the value has no vocabulary entry.
func normalizeFacetValue(facet, raw string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch facet {
	case facetGenre:
		for canonical, words := range genreWords {
			if v == canonical || slices.Contains(words, v) {
				return canonical, true
			}
		}
	case facetLanguage:
		if _, ok := languageWords[v]; ok {
			return v, true
		}
		for code, names := range languageWords {
			if slices.Contains(names, v) {
				return code, true
			}
		}
	case facetEra:
		if slices.Contains(preferenceVocab[facetEra], v) {
			return v, true
		}
		year := 0
		if m := decadeLong.FindStringSubmatch(v); m != nil {
			year, _ = strconv.Atoi(m[1])
		} else if m := decadeShort.FindStringSubmatch(v); m != nil {
			year, _ = strconv.Atoi(m[1])
			year += 1900
			if year < 1930 {
				year += 100
			}
		} else if yearToken.MatchString(v) {
			year, _ = strconv.Atoi(v)
		}
		switch {
		case year == 0:
		case year < 1970:
			return "pre1970", true
		case year < 2030:
			return strconv.Itoa(year/10*10) + "s", true
		}
	case facetRuntime:
		if _, ok := runtimeMinutes[v]; ok {
			return v, true
		}
		// Minutes round down to a bucket, so the saved bound is never looser
		// than the one asked for, except below 90.
		if n, err := strconv.ParseFloat(v, 64); err == nil && n > 0 {
			switch {
			case n >= 150:
				return "le150", n <= 180
			case n >= 120:
				return "le120", true
			default:
				return "le90", true
			}
		}
	case facetRating:
		if n, err := strconv.ParseFloat(v, 64); err == nil && n >= 6 && n <= 10 {
			return strconv.Itoa(min(int(n), 8)), true
		}
	case facetMediaType:
		switch v {
		case "movie", "movies", "film", "films":
			return "movie", true
		case "tv", "series", "show", "shows":
			return "tv", true
		}
	}
	return "", false
}

// containsPhrase reports whether text, as normalized words, contains phrase.
func containsPhrase(words string, phrase string) bool {
	p := strings.Join(normalizedWords(phrase), " ")
	return p != "" && strings.Contains(words, " "+p+" ")
}

// statedIn reports whether the person's own message names the facet. A
// facet the message does not name came from the model or from tool results,
// so it is saved only for this chat and only as a guess.
func statedIn(message, facet, value, title string) bool {
	tokens := normalizedWords(message)
	words := " " + strings.Join(tokens, " ") + " "
	anyOf := func(phrases []string) bool {
		for _, p := range phrases {
			if containsPhrase(words, p) {
				return true
			}
		}
		return false
	}
	switch facet {
	case facetGenre:
		return anyOf(append([]string{value}, genreWords[value]...))
	case facetLanguage:
		return anyOf(languageWords[value])
	case facetMediaType:
		return anyOf(mediaWords[value])
	case facetRuntime:
		return anyOf(runtimeWords)
	case facetRating:
		return anyOf(ratingWords)
	case facetEra:
		if anyOf(eraWords[value]) {
			return true
		}
		lo, hi := eraYears(value)
		for _, tok := range tokens {
			if y, err := strconv.Atoi(tok); err == nil && yearToken.MatchString(tok) && y >= lo && y <= hi {
				return true
			}
		}
	case db.FacetTitle:
		return title != "" && containsPhrase(words, title)
	}
	return false
}

// facetLabel describes a facet in plain words. Labels come from these
// constants and catalog titles only, never from model output, so the snapshot
// sent to the model holds no text a model or a tool result wrote.
func facetLabel(f db.PreferenceFacet) string {
	switch f.Facet {
	case facetGenre:
		return f.Value
	case facetLanguage:
		if names := languageWords[f.Value]; len(names) > 0 {
			return strings.ToUpper(names[0][:1]) + names[0][1:] + " language"
		}
	case facetEra:
		if f.Value == "pre1970" {
			return "released before 1970"
		}
		return "the " + f.Value
	case facetRuntime:
		return fmt.Sprintf("up to %d minutes", runtimeMinutes[f.Value])
	case facetRating:
		return "rated " + f.Value + " or higher"
	case facetMediaType:
		if f.Value == "tv" {
			return "series"
		}
		return "films"
	case db.FacetTitle:
		return strconv.Quote(cleanText(f.Title, 80))
	}
	return f.Value
}

func scopeLabel(scope string) string {
	if scope == db.ScopeSaved {
		return "saved"
	}
	return "this chat"
}

// facetKey identifies a facet regardless of scope and polarity.
func facetKey(f db.PreferenceFacet) string {
	return f.Facet + "\x00" + f.Value + "\x00" + f.MovieID
}

// effectiveFacets drops saved facets that a session facet with the same key
// overrides, so "not tonight" beats "always".
func effectiveFacets(all []db.PreferenceFacet) []db.PreferenceFacet {
	session := map[string]bool{}
	for _, f := range all {
		if f.Scope == db.ScopeSession {
			session[facetKey(f)] = true
		}
	}
	out := make([]db.PreferenceFacet, 0, len(all))
	for _, f := range all {
		if f.Scope == db.ScopeSaved && session[facetKey(f)] {
			continue
		}
		out = append(out, f)
	}
	return out
}

// preferenceSnapshot is appended to the instructions when the person has
// facets, so both engines start from what they said before.
func preferenceSnapshot(facets []db.PreferenceFacet) string {
	facets = effectiveFacets(facets)
	if len(facets) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nKnown preferences, from what this person said earlier. Apply them unless their latest message asks for something else:")
	for _, f := range facets {
		fmt.Fprintf(&b, "\n- %s %s (%s, %s)", f.Polarity, facetLabel(f), f.Strength, scopeLabel(f.Scope))
	}
	return b.String()
}

// preferenceRules is the part of the facets that changes search results:
// must-prefer facets fill filters the model left empty, and strong or must
// avoids remove matching titles.
type preferenceRules struct {
	fill       db.SearchFilters
	fillGenres []string // genre words, resolved per media type
	// avoidGenres maps an avoided genre word to its stored genre names.
	avoidGenres  map[string][]string
	avoidLang    map[string]bool
	avoidMedia   map[string]bool
	avoidEras    [][2]int
	avoidTitles  []string
	avoidActive  bool
	avoidedLabel []string
}

func rulesFor(all []db.PreferenceFacet) preferenceRules {
	r := preferenceRules{avoidGenres: map[string][]string{}, avoidLang: map[string]bool{}, avoidMedia: map[string]bool{}}
	var media, languages []string
	for _, f := range effectiveFacets(all) {
		switch {
		case f.Polarity == polarityPrefer && f.Strength == strengthMust:
			switch f.Facet {
			case facetMediaType:
				media = append(media, f.Value)
			case facetGenre:
				r.fillGenres = append(r.fillGenres, f.Value)
			case facetLanguage:
				languages = append(languages, f.Value)
			case facetEra:
				lo, hi := eraYears(f.Value)
				if r.fill.MaxYear == 0 || lo < r.fill.MinYear {
					r.fill.MinYear = lo
				}
				r.fill.MaxYear = max(r.fill.MaxYear, hi)
			case facetRuntime:
				if m := runtimeMinutes[f.Value]; r.fill.MaxRuntime == 0 || m < r.fill.MaxRuntime {
					r.fill.MaxRuntime = m
				}
			case facetRating:
				n, _ := strconv.ParseFloat(f.Value, 64)
				r.fill.MinRating = max(r.fill.MinRating, n)
			}
		case f.Polarity == polarityAvoid && (f.Strength == strengthStrong || f.Strength == strengthMust):
			r.avoidActive = true
			r.avoidedLabel = append(r.avoidedLabel, facetLabel(f))
			switch f.Facet {
			case facetGenre:
				entry := genreVocab[f.Value]
				r.avoidGenres[f.Value] = append(append([]string{}, entry.movie...), entry.tv...)
			case facetLanguage:
				r.avoidLang[f.Value] = true
			case facetMediaType:
				r.avoidMedia[f.Value] = true
			case facetEra:
				lo, hi := eraYears(f.Value)
				r.avoidEras = append(r.avoidEras, [2]int{lo, hi})
			case db.FacetTitle:
				r.avoidTitles = append(r.avoidTitles, f.MovieID)
			}
		}
	}
	// Two must-have media types or languages contradict each other, so
	// neither applies.
	if len(media) == 1 {
		r.fill.MediaType = media[0]
	}
	if len(languages) == 1 {
		r.fill.Language = languages[0]
	}
	return r
}

// apply fills the filters the model left empty from must-prefer facets and
// excludes avoided titles. It returns the filters to search with and notes
// for the model on what was applied.
func (r preferenceRules) apply(explicit db.SearchFilters) (db.SearchFilters, []string) {
	f := explicit
	var notes []string
	if f.MediaType == "" && r.fill.MediaType != "" {
		f.MediaType = r.fill.MediaType
		notes = append(notes, "media type "+f.MediaType)
	}
	if len(f.Genres) == 0 && len(r.fillGenres) > 0 {
		f.Genres, _ = resolveGenres(r.fillGenres, f.MediaType)
		if len(f.Genres) > 0 {
			notes = append(notes, "genres "+strings.Join(f.Genres, ", "))
		}
	}
	if f.Language == "" && r.fill.Language != "" {
		f.Language = r.fill.Language
		notes = append(notes, "language "+f.Language)
	}
	if f.MinYear == 0 && f.MaxYear == 0 && r.fill.MaxYear > 0 {
		f.MinYear, f.MaxYear = max(r.fill.MinYear, db.MinFilterYear), r.fill.MaxYear
		notes = append(notes, fmt.Sprintf("years %d to %d", f.MinYear, f.MaxYear))
	}
	if f.MaxRuntime == 0 && r.fill.MaxRuntime > 0 {
		f.MaxRuntime = r.fill.MaxRuntime
		notes = append(notes, fmt.Sprintf("up to %d minutes", f.MaxRuntime))
	}
	if f.MinRating == 0 && r.fill.MinRating > 0 {
		f.MinRating = r.fill.MinRating
		notes = append(notes, fmt.Sprintf("rated %.0f+", f.MinRating))
	}
	f.ExcludeIDs = append(slices.Clone(explicit.ExcludeIDs), r.avoidTitles...)
	if len(notes) > 0 {
		notes = []string{"Applied the person's must-have preferences: " + strings.Join(notes, "; ") + "."}
	}
	return f, notes
}

// blocks reports whether a strong or must avoid removes m. A filter the model
// set on purpose this turn wins: avoiding horror does not block horror when
// the model searched for horror.
func (r preferenceRules) blocks(m db.Movie, explicit db.SearchFilters) bool {
	if !r.avoidActive {
		return false
	}
	for _, names := range r.avoidGenres {
		if slices.ContainsFunc(explicit.Genres, func(g string) bool { return slices.Contains(names, g) }) {
			continue
		}
		if slices.ContainsFunc(m.Genres, func(g string) bool { return slices.Contains(names, g) }) {
			return true
		}
	}
	if r.avoidLang[m.OriginalLanguage] && explicit.Language != m.OriginalLanguage {
		return true
	}
	if r.avoidMedia[m.MediaType] && explicit.MediaType != m.MediaType {
		return true
	}
	// Years the model set this turn win over every avoided era.
	if explicit.MinYear == 0 && explicit.MaxYear == 0 {
		for _, era := range r.avoidEras {
			if m.ReleaseYear > 0 && m.ReleaseYear >= era[0] && m.ReleaseYear <= era[1] {
				return true
			}
		}
	}
	return slices.Contains(r.avoidTitles, m.ID)
}

// withoutAvoided removes hits a strong or must avoid blocks, keeping at most
// limit, and returns how many were removed.
func (r preferenceRules) withoutAvoided(hits []db.SearchHit, explicit db.SearchFilters, limit int) ([]db.SearchHit, int) {
	kept := make([]db.SearchHit, 0, min(len(hits), limit))
	removed := 0
	for _, h := range hits {
		if r.blocks(h.Movie, explicit) {
			removed++
			continue
		}
		if len(kept) < limit {
			kept = append(kept, h)
		}
	}
	return kept, removed
}

// fetchLimit asks for extra results when avoids may remove some.
func (r preferenceRules) fetchLimit(limit int) int {
	if r.avoidActive {
		return limit + avoidHeadroom
	}
	return limit
}

func (r preferenceRules) avoidNote(removed int) string {
	return fmt.Sprintf("Removed %d titles the person avoids (%s).", removed, strings.Join(r.avoidedLabel, ", "))
}

// loadPreferences reads the person's facets once, at the start of the run.
// A failed read starts the run without them.
func (s *runState) loadPreferences(ctx context.Context) {
	store := s.agent.prefs
	if store == nil || s.userID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, preferenceLoadTimeout)
	defer cancel()
	facets, err := store.ActivePreferences(ctx, s.userID, s.conversationID)
	if err != nil {
		slog.Warn("assistant preferences unavailable", "error", err)
		return
	}
	s.mu.Lock()
	s.prefs = facets
	s.mu.Unlock()
}

// rules returns the search rules from the run's facets. The caller holds mu.
func (s *runState) rules() preferenceRules { return rulesFor(s.prefs) }

// snapshot is the preference section of the instructions.
func (s *runState) snapshot() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return preferenceSnapshot(s.prefs)
}

// preferenceView is a facet as the model sees it.
type preferenceView struct {
	Facet    string `json:"facet"`
	Value    string `json:"value,omitempty"`
	Title    string `json:"title,omitempty"`
	Polarity string `json:"polarity"`
	Strength string `json:"strength"`
	Scope    string `json:"scope"`
}

func viewOfFacet(f db.PreferenceFacet) preferenceView {
	scope := "session"
	if f.Scope == db.ScopeSaved {
		scope = "saved"
	}
	return preferenceView{
		Facet: f.Facet, Value: f.Value, Title: cleanText(f.Title, 80),
		Polarity: f.Polarity, Strength: f.Strength, Scope: scope,
	}
}

func (s *runState) getPreferences() toolResult {
	views := make([]preferenceView, 0, len(s.prefs))
	for _, f := range effectiveFacets(s.prefs) {
		views = append(views, viewOfFacet(f))
	}
	payload := map[string]any{"preferences": views}
	if len(views) == 0 {
		payload["note"] = "No preferences recorded yet."
	}
	return toolResult{content: encodeForModel(payload), count: len(views)}
}

// preferenceArgs are update_preference's arguments. Value may be a number
// for runtime and rating floors.
type preferenceArgs struct {
	Facet    string          `json:"facet"`
	Value    json.RawMessage `json:"value"`
	Ref      string          `json:"ref"`
	Polarity string          `json:"polarity"`
	Strength string          `json:"strength"`
	Scope    string          `json:"scope"`
}

func rawString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil {
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	return ""
}

// preferenceWrite is a validated update_preference call before the evidence
// check.
type preferenceWrite struct {
	facet, value, movieID, title string
	polarity, strength           string
	saved                        bool
}

// parsePreference validates update_preference arguments against the
// vocabulary and the run's grounded titles. The problem text goes back to the
// model so it can correct the call.
func (s *runState) parsePreference(arguments string) (preferenceWrite, string) {
	var args preferenceArgs
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return preferenceWrite{}, "arguments were not valid JSON"
	}
	w := preferenceWrite{
		facet:    strings.ToLower(strings.TrimSpace(args.Facet)),
		polarity: strings.ToLower(strings.TrimSpace(args.Polarity)),
		strength: strings.ToLower(strings.TrimSpace(args.Strength)),
		saved:    strings.EqualFold(strings.TrimSpace(args.Scope), "saved"),
	}
	switch w.polarity {
	case "":
		w.polarity = polarityPrefer
	case polarityPrefer, polarityAvoid:
	default:
		return w, "polarity must be prefer or avoid"
	}
	switch w.strength {
	case "":
		w.strength = strengthMild
	case strengthMild, strengthStrong, strengthMust:
	default:
		return w, "strength must be mild, strong or must"
	}
	if w.facet == db.FacetTitle {
		t, ok := s.grounded.lookup(args.Ref)
		if !ok {
			return w, "unknown ref; a title preference needs a ref from an earlier result"
		}
		w.movieID, w.title = t.movie.ID, t.movie.Title
		return w, ""
	}
	if _, known := preferenceVocab[w.facet]; !known {
		return w, "facet must be one of genre, language, era, runtime, rating_floor, media_type, title"
	}
	value, ok := normalizeFacetValue(w.facet, rawString(args.Value))
	if !ok {
		return w, fmt.Sprintf("value is not a known %s; use one of %s", w.facet, strings.Join(preferenceVocab[w.facet], ", "))
	}
	w.value = value
	if w.polarity == polarityAvoid && (w.facet == facetRuntime || w.facet == facetRating) {
		return w, "runtime and rating_floor are limits; use polarity prefer"
	}
	return w, ""
}

// updatePreference saves one facet. Whether it is stated, and so whether it
// may be saved beyond this chat, is decided here from the person's latest
// message, never from the model's arguments.
func (s *runState) updatePreference(ctx context.Context, arguments string) toolResult {
	store := s.agent.prefs
	if store == nil {
		return errorResult("preferences are unavailable")
	}
	w, problem := s.parsePreference(arguments)
	if problem != "" {
		return errorResult(problem)
	}
	stated := statedIn(s.latest, w.facet, w.value, w.title)
	write := db.PreferenceWrite{
		UserID: s.userID, Facet: w.facet, Value: w.value, MovieID: w.movieID,
		Polarity: w.polarity, Strength: w.strength, Confidence: 1, Source: db.SourceStated,
		RunID: s.runID, TurnIndex: s.turnIndex, Scope: db.ScopeSession, ConversationID: s.conversationID,
	}
	note := ""
	switch {
	case !stated:
		// A guess stays in this chat and never filters results.
		write.Source, write.Confidence, write.Strength = db.SourceInferred, 0.5, strengthMild
		note = "The person's latest message does not mention this, so it is kept for this chat only, as a mild guess."
	case w.saved:
		write.Scope, write.ConversationID = db.ScopeSaved, ""
	}
	if write.Scope == db.ScopeSession && s.conversationID == "" {
		return errorResult("this chat has no conversation id, so it cannot keep preferences for the chat; nothing was saved")
	}
	saved, err := store.UpsertPreference(ctx, write)
	if err != nil {
		slog.Warn("assistant preference write failed", "error", err)
		return errorResult("preferences are unavailable")
	}
	if saved.Status == db.PreferenceLimit {
		return errorResult("this person has the most preferences allowed; nothing was saved")
	}
	if facets, err := store.ActivePreferences(ctx, s.userID, s.conversationID); err == nil {
		s.prefs = facets
	}

	facet := db.PreferenceFacet{
		ID: saved.ID, Scope: write.Scope, Facet: write.Facet, Value: write.Value, MovieID: write.MovieID,
		Title: w.title, Polarity: write.Polarity, Strength: write.Strength, Source: write.Source,
	}
	for _, f := range s.prefs {
		if f.ID == saved.ID {
			facet = f
		}
	}
	s.emit(Event{EventPreference, PreferenceData{
		ID: facet.ID, Facet: facet.Facet, Value: facet.Value, MovieID: facet.MovieID,
		Label: facetLabel(facet), Polarity: facet.Polarity, Strength: facet.Strength,
		Scope: viewOfFacet(facet).Scope, Source: facet.Source, Status: saved.Status,
	}})
	payload := map[string]any{"status": saved.Status, "preference": viewOfFacet(facet)}
	if note != "" {
		payload["note"] = note
	}
	return toolResult{content: encodeForModel(payload), count: 1}
}

// preferenceLabel describes an update_preference call for the timeline from
// the validated arguments, so the label never shows text the model invented.
func (s *runState) preferenceLabel(arguments string) string {
	w, problem := s.parsePreference(arguments)
	if problem != "" {
		return "Noting a preference"
	}
	verb := "Noting that you like "
	if w.polarity == polarityAvoid {
		verb = "Noting that you want to avoid "
	}
	return verb + facetLabel(db.PreferenceFacet{Facet: w.facet, Value: w.value, Title: w.title})
}

// labelFor describes any tool call for the timeline, including the
// preference tools, whose labels depend on the run's grounded titles.
func (s *runState) labelFor(name, arguments string) string {
	switch name {
	case toolUpdatePreference:
		return s.preferenceLabel(arguments)
	case toolGetPreferences:
		return "Reading your preferences"
	}
	return labelFor(name, arguments)
}
