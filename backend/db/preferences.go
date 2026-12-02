package db

import (
	"context"
	"fmt"
	"time"
)

// Preference scopes, as stored in preference_facets.scope.
const (
	// ScopeSaved facets apply to every later conversation.
	ScopeSaved = "persistent"
	// ScopeSession facets apply to one conversation and expire after 24 hours.
	ScopeSession = "session"
)

// Preference sources. An inferred facet can only be a session facet.
const (
	SourceStated    = "stated"
	SourceInferred  = "inferred"
	SourceCorrected = "corrected"
)

// Results of upsert_preference_facet.
const (
	PreferenceCreated   = "created"
	PreferenceUpdated   = "updated"
	PreferenceUnchanged = "unchanged"
	PreferenceLimit     = "limit"
)

// FacetTitle is the facet that names one catalog title by MovieID instead of
// a vocabulary value.
const FacetTitle = "title"

// PreferenceFacet is one active facet from active_preference_facets. Value
// is empty for a title facet; MovieID and Title are empty otherwise.
type PreferenceFacet struct {
	ID         string     `json:"id"`
	Scope      string     `json:"scope"`
	Facet      string     `json:"facet"`
	Value      string     `json:"value"`
	MovieID    string     `json:"movie_id"`
	Title      string     `json:"title"`
	Polarity   string     `json:"polarity"`
	Strength   string     `json:"strength"`
	Confidence float64    `json:"confidence"`
	Source     string     `json:"source"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at"`
}

// PreferenceWrite is one facet to save. ConversationID is required for a
// session facet and ignored for a saved one; RunID ties the row to the run
// that wrote it.
type PreferenceWrite struct {
	UserID         string
	Scope          string
	ConversationID string
	Facet          string
	Value          string
	MovieID        string
	Polarity       string
	Strength       string
	Confidence     float64
	Source         string
	RunID          string
	TurnIndex      int
}

// PreferenceWriteResult is the active row's ID and what the write did. ID is
// empty when Status is PreferenceLimit.
type PreferenceWriteResult struct {
	ID     string `json:"facet_id"`
	Status string `json:"status"`
}

// nullable sends an empty string as SQL null.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ActivePreferences returns the person's saved facets plus the unexpired
// session facets of one conversation (none when conversationID is empty).
func (c *SupabaseClient) ActivePreferences(ctx context.Context, userID, conversationID string) ([]PreferenceFacet, error) {
	payload := map[string]any{"p_user_id": userID, "p_conversation_id": nullable(conversationID)}
	var facets []PreferenceFacet
	if err := c.CallRPC(ctx, "active_preference_facets", payload, &facets); err != nil {
		return nil, fmt.Errorf("active_preference_facets rpc: %w", err)
	}
	return facets, nil
}

// UpsertPreference saves one facet under the per-user lock in
// upsert_preference_facet, which applies the caps.
func (c *SupabaseClient) UpsertPreference(ctx context.Context, w PreferenceWrite) (PreferenceWriteResult, error) {
	payload := map[string]any{
		"p_user_id":         w.UserID,
		"p_scope":           w.Scope,
		"p_conversation_id": nullable(w.ConversationID),
		"p_facet":           w.Facet,
		"p_value":           nullable(w.Value),
		"p_movie_id":        nullable(w.MovieID),
		"p_polarity":        w.Polarity,
		"p_strength":        w.Strength,
		"p_confidence":      w.Confidence,
		"p_source":          w.Source,
		"p_run_id":          nullable(w.RunID),
		"p_turn_index":      w.TurnIndex,
	}
	var rows []PreferenceWriteResult
	if err := c.CallRPC(ctx, "upsert_preference_facet", payload, &rows); err != nil {
		return PreferenceWriteResult{}, fmt.Errorf("upsert_preference_facet rpc: %w", err)
	}
	if len(rows) == 0 {
		return PreferenceWriteResult{}, fmt.Errorf("upsert_preference_facet returned no row")
	}
	return rows[0], nil
}

// DeletePreference deletes one of the person's facets and the rows it
// replaced. It reports false when the person has no facet with that ID.
func (c *SupabaseClient) DeletePreference(ctx context.Context, userID, facetID string) (bool, error) {
	var deleted bool
	if err := c.CallRPC(ctx, "delete_preference_facet", map[string]string{"p_user_id": userID, "p_id": facetID}, &deleted); err != nil {
		return false, fmt.Errorf("delete_preference_facet rpc: %w", err)
	}
	return deleted, nil
}

// ClearPreferences deletes the person's saved facets (ScopeSaved), session
// facets (ScopeSession, one conversation when conversationID is set), or all
// of them (scope empty), and returns how many rows went.
func (c *SupabaseClient) ClearPreferences(ctx context.Context, userID, scope, conversationID string) (int, error) {
	payload := map[string]any{"p_user_id": userID, "p_scope": nullable(scope), "p_conversation_id": nullable(conversationID)}
	var deleted int
	if err := c.CallRPC(ctx, "clear_preference_facets", payload, &deleted); err != nil {
		return 0, fmt.Errorf("clear_preference_facets rpc: %w", err)
	}
	return deleted, nil
}

// KeepPreference saves a session facet the person chose to keep. found is
// false when the person has no active session facet with that ID.
func (c *SupabaseClient) KeepPreference(ctx context.Context, userID, facetID string) (result PreferenceWriteResult, found bool, err error) {
	var rows []PreferenceWriteResult
	if err := c.CallRPC(ctx, "keep_preference_facet", map[string]string{"p_user_id": userID, "p_id": facetID}, &rows); err != nil {
		return PreferenceWriteResult{}, false, fmt.Errorf("keep_preference_facet rpc: %w", err)
	}
	if len(rows) == 0 {
		return PreferenceWriteResult{}, false, nil
	}
	return rows[0], true, nil
}
