package handlers

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/middleware"
)

// PreferenceEditor deletes and keeps the caller's preference facets.
// Implemented by db.SupabaseClient. People read their facets from Supabase
// directly, under RLS; every change goes through these handlers.
type PreferenceEditor interface {
	DeletePreference(ctx context.Context, userID, facetID string) (bool, error)
	ClearPreferences(ctx context.Context, userID, scope, conversationID string) (int, error)
	KeepPreference(ctx context.Context, userID, facetID string) (db.PreferenceWriteResult, bool, error)
}

// forgetPreferencesRequest names one facet by ID, or a scope to clear:
// "saved", "session" (one chat when conversation_id is set) or "all".
type forgetPreferencesRequest struct {
	ID             string `json:"id"`
	Scope          string `json:"scope"`
	ConversationID string `json:"conversation_id"`
}

type forgetPreferencesResponse struct {
	Deleted int `json:"deleted"`
}

type keepPreferenceRequest struct {
	ID string `json:"id"`
}

type keepPreferenceResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// ForgetPreferences handles POST /assistant/preferences/forget. The edge
// forwards no DELETE, so deletion is a POST with what to delete in the body.
func ForgetPreferences(store PreferenceEditor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, ok := middleware.UserIDFromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		var body forgetPreferencesRequest
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}

		if body.ID != "" {
			if !isValidUUID(body.ID) || body.Scope != "" || body.ConversationID != "" {
				writeError(w, http.StatusBadRequest, "id must be a UUID, sent without scope")
				return
			}
			deleted, err := store.DeletePreference(r.Context(), userID, strings.ToLower(body.ID))
			if err != nil {
				slog.Error("preference delete failed", "error", err)
				writeError(w, http.StatusServiceUnavailable, "preferences are temporarily unavailable")
				return
			}
			if !deleted {
				writeError(w, http.StatusNotFound, "preference not found")
				return
			}
			writeJSON(w, http.StatusOK, forgetPreferencesResponse{Deleted: 1})
			return
		}

		var scope string
		switch body.Scope {
		case "saved":
			scope = db.ScopeSaved
		case "session":
			scope = db.ScopeSession
		case "all":
		default:
			writeError(w, http.StatusBadRequest, "send an id, or a scope of saved, session or all")
			return
		}
		if body.ConversationID != "" && (scope != db.ScopeSession || !isValidUUID(body.ConversationID)) {
			writeError(w, http.StatusBadRequest, "conversation_id must be a UUID, sent with scope session")
			return
		}
		deleted, err := store.ClearPreferences(r.Context(), userID, scope, strings.ToLower(body.ConversationID))
		if err != nil {
			slog.Error("preference clear failed", "error", err)
			writeError(w, http.StatusServiceUnavailable, "preferences are temporarily unavailable")
			return
		}
		writeJSON(w, http.StatusOK, forgetPreferencesResponse{Deleted: deleted})
	}
}

// KeepPreference handles POST /assistant/preferences/keep: the person saves a
// facet the assistant noted for one chat, so later chats use it too.
func KeepPreference(store PreferenceEditor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, ok := middleware.UserIDFromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		var body keepPreferenceRequest
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil || !isValidUUID(body.ID) {
			writeError(w, http.StatusBadRequest, "body must be JSON with a UUID id")
			return
		}
		kept, found, err := store.KeepPreference(r.Context(), userID, strings.ToLower(body.ID))
		if err != nil {
			slog.Error("preference keep failed", "error", err)
			writeError(w, http.StatusServiceUnavailable, "preferences are temporarily unavailable")
			return
		}
		if !found {
			writeError(w, http.StatusNotFound, "no preference for this chat with that id")
			return
		}
		if kept.Status == db.PreferenceLimit {
			writeError(w, http.StatusConflict, "you have the most saved preferences allowed; delete one first")
			return
		}
		writeJSON(w, http.StatusOK, keepPreferenceResponse{ID: kept.ID, Status: kept.Status})
	}
}
