package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"

	"github.com/harshilc/cinematch-backend/db"
)

const (
	maxEpisodeID   = 64
	maxPool        = 500
	maxEpisodeLine = 4 << 20
)

// episodeTitle is one title in an episode file, with the metadata the
// clarify facets read.
type episodeTitle struct {
	ID               string   `json:"id"`
	Title            string   `json:"title,omitempty"`
	MediaType        string   `json:"media_type"`
	Genres           []string `json:"genres"`
	ReleaseYear      int      `json:"release_year"`
	OriginalLanguage string   `json:"original_language"`
	Runtime          int      `json:"runtime"`
	// Similarity is optional. The research export has no search query to
	// compare against, so it is usually absent.
	Similarity *float64 `json:"similarity,omitempty"`
}

func (t episodeTitle) movie() db.Movie {
	return db.Movie{
		ID: t.ID, Title: t.Title, MediaType: t.MediaType, Genres: t.Genres,
		ReleaseYear: t.ReleaseYear, OriginalLanguage: t.OriginalLanguage, Runtime: t.Runtime,
	}
}

// episode is one MovieLens test user: a held-out liked title and the pool
// a collaborative model ranked for them before the cutoff, best first. The
// target may be missing from the pool, in which case no action can hit it.
type episode struct {
	ID         string         `json:"episode"`
	Target     episodeTitle   `json:"target"`
	Candidates []episodeTitle `json:"candidates"`
}

func (e episode) validate() error {
	if e.ID == "" || len(e.ID) > maxEpisodeID {
		return fmt.Errorf("episode id must be 1 to %d characters", maxEpisodeID)
	}
	if e.Target.ID == "" {
		return fmt.Errorf("episode %s: target has no id", e.ID)
	}
	if len(e.Candidates) == 0 || len(e.Candidates) > maxPool {
		return fmt.Errorf("episode %s: %d candidates, want 1 to %d", e.ID, len(e.Candidates), maxPool)
	}
	seen := make(map[string]bool, len(e.Candidates))
	for _, t := range append([]episodeTitle{e.Target}, e.Candidates...) {
		if t.Similarity != nil && (math.IsNaN(*t.Similarity) || *t.Similarity < -1 || *t.Similarity > 1) {
			return fmt.Errorf("episode %s: similarity %v outside [-1, 1]", e.ID, *t.Similarity)
		}
	}
	for _, t := range e.Candidates {
		if t.ID == "" || seen[t.ID] {
			return fmt.Errorf("episode %s: candidate id %q is empty or repeated", e.ID, t.ID)
		}
		seen[t.ID] = true
	}
	return nil
}

// readEpisodes parses JSON lines, one episode per line. Unknown fields are
// errors, so a renamed export column fails loudly instead of reading as
// unknown metadata.
func readEpisodes(r io.Reader) ([]episode, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), maxEpisodeLine)
	var episodes []episode
	ids := map[string]bool{}
	for line := 1; scanner.Scan(); line++ {
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		var e episode
		if err := dec.Decode(&e); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		if err := e.validate(); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		if ids[e.ID] {
			return nil, fmt.Errorf("line %d: episode %s repeated", line, e.ID)
		}
		ids[e.ID] = true
		episodes = append(episodes, e)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("reading episodes: %w", err)
	}
	return episodes, nil
}
