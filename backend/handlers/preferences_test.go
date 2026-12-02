package handlers_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/handlers"
	"github.com/harshilc/cinematch-backend/middleware"
)

type stubPreferenceEditor struct {
	err      error
	missing  bool
	limit    bool
	deleted  []string
	cleared  []string
	kept     []string
	clearedN int
}

func (s *stubPreferenceEditor) DeletePreference(_ context.Context, userID, id string) (bool, error) {
	s.deleted = append(s.deleted, userID+"/"+id)
	return !s.missing, s.err
}

func (s *stubPreferenceEditor) ClearPreferences(_ context.Context, userID, scope, conversationID string) (int, error) {
	s.cleared = append(s.cleared, userID+"/"+scope+"/"+conversationID)
	return s.clearedN, s.err
}

func (s *stubPreferenceEditor) KeepPreference(_ context.Context, userID, id string) (db.PreferenceWriteResult, bool, error) {
	s.kept = append(s.kept, userID+"/"+id)
	if s.limit {
		return db.PreferenceWriteResult{Status: db.PreferenceLimit}, true, s.err
	}
	return db.PreferenceWriteResult{ID: "saved-1", Status: db.PreferenceCreated}, !s.missing, s.err
}

const prefUser = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"

func callPreferences(t *testing.T, h http.HandlerFunc, body string, authed bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/assistant/preferences", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if authed {
		req = req.WithContext(middleware.WithUserID(req.Context(), prefUser))
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func TestForgetPreferences(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		store       stubPreferenceEditor
		unauthed    bool
		wantStatus  int
		wantDeleted []string
		wantCleared []string
	}{
		{name: "one facet, lowercased", body: `{"id":"6F9619FF-8B86-4D11-B42D-00C04FC964FF"}`, wantStatus: http.StatusOK,
			wantDeleted: []string{prefUser + "/6f9619ff-8b86-4d11-b42d-00c04fc964ff"}},
		{name: "someone else's or missing facet", body: `{"id":"6f9619ff-8b86-4d11-b42d-00c04fc964ff"}`, store: stubPreferenceEditor{missing: true},
			wantStatus: http.StatusNotFound, wantDeleted: []string{prefUser + "/6f9619ff-8b86-4d11-b42d-00c04fc964ff"}},
		{name: "saved facets", body: `{"scope":"saved"}`, wantStatus: http.StatusOK, wantCleared: []string{prefUser + "/" + db.ScopeSaved + "/"}},
		{name: "one chat", body: `{"scope":"session","conversation_id":"6f9619ff-8b86-4d11-b42d-00c04fc964ff"}`, wantStatus: http.StatusOK,
			wantCleared: []string{prefUser + "/" + db.ScopeSession + "/6f9619ff-8b86-4d11-b42d-00c04fc964ff"}},
		{name: "everything", body: `{"scope":"all"}`, wantStatus: http.StatusOK, wantCleared: []string{prefUser + "//"}},
		{name: "no scope", body: `{}`, wantStatus: http.StatusBadRequest},
		{name: "unknown scope", body: `{"scope":"everyone"}`, wantStatus: http.StatusBadRequest},
		{name: "id and scope together", body: `{"id":"6f9619ff-8b86-4d11-b42d-00c04fc964ff","scope":"all"}`, wantStatus: http.StatusBadRequest},
		{name: "not a UUID", body: `{"id":"1 or 1=1"}`, wantStatus: http.StatusBadRequest},
		{name: "conversation with saved scope", body: `{"scope":"saved","conversation_id":"6f9619ff-8b86-4d11-b42d-00c04fc964ff"}`, wantStatus: http.StatusBadRequest},
		{name: "another user's id field", body: `{"scope":"all","user_id":"bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"}`, wantStatus: http.StatusBadRequest},
		{name: "database down", body: `{"scope":"all"}`, store: stubPreferenceEditor{err: errors.New("down")}, wantStatus: http.StatusServiceUnavailable,
			wantCleared: []string{prefUser + "//"}},
		{name: "signed out", body: `{"scope":"all"}`, unauthed: true, wantStatus: http.StatusUnauthorized},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store
			rec := callPreferences(t, handlers.ForgetPreferences(&store), tc.body, !tc.unauthed)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if strings.Join(store.deleted, ",") != strings.Join(tc.wantDeleted, ",") || strings.Join(store.cleared, ",") != strings.Join(tc.wantCleared, ",") {
				t.Fatalf("deleted %v cleared %v", store.deleted, store.cleared)
			}
		})
	}
}

func TestKeepPreference(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		store      stubPreferenceEditor
		wantStatus int
		wantBody   string
	}{
		{name: "kept", body: `{"id":"6f9619ff-8b86-4d11-b42d-00c04fc964ff"}`, wantStatus: http.StatusOK, wantBody: `"status":"created"`},
		{name: "not a session facet of this person", body: `{"id":"6f9619ff-8b86-4d11-b42d-00c04fc964ff"}`, store: stubPreferenceEditor{missing: true}, wantStatus: http.StatusNotFound},
		{name: "saved cap reached", body: `{"id":"6f9619ff-8b86-4d11-b42d-00c04fc964ff"}`, store: stubPreferenceEditor{limit: true}, wantStatus: http.StatusConflict},
		{name: "bad id", body: `{"id":"x"}`, wantStatus: http.StatusBadRequest},
		{name: "database down", body: `{"id":"6f9619ff-8b86-4d11-b42d-00c04fc964ff"}`, store: stubPreferenceEditor{err: errors.New("down")}, wantStatus: http.StatusServiceUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store
			rec := callPreferences(t, handlers.KeepPreference(&store), tc.body, true)
			if rec.Code != tc.wantStatus || !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Fatalf("status %d body %s, want %d with %s", rec.Code, rec.Body.String(), tc.wantStatus, tc.wantBody)
			}
		})
	}
}
