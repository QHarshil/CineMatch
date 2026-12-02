package main

import (
	"testing"

	"github.com/harshilc/cinematch-backend/embed"
)

func TestNewQueryEmbedder(t *testing.T) {
	tests := []struct {
		name      string
		env       map[string]string
		wantLimit int // 0 means no embedder
	}{
		{name: "no key runs keyword-only", env: map[string]string{"OPENAI_API_KEY": "sk-old"}},
		{name: "default cap sits under the free tier", env: map[string]string{"GEMINI_API_KEY": "k"}, wantLimit: 950},
		{name: "cap is configurable", env: map[string]string{"GEMINI_API_KEY": "k", "EMBED_DAILY_LIMIT": "200"}, wantLimit: 200},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range []string{"GEMINI_API_KEY", "OPENAI_API_KEY", "EMBED_DAILY_LIMIT", "EMBED_MODEL"} {
				t.Setenv(name, tc.env[name])
			}
			got := newQueryEmbedder()
			if tc.wantLimit == 0 {
				if got != nil {
					t.Fatalf("embedder = %T, want nil", got)
				}
				return
			}
			budgeted, ok := got.(*embed.Budgeted)
			if !ok {
				t.Fatalf("embedder = %T, want *embed.Budgeted", got)
			}
			if _, limit := budgeted.Usage(); limit != tc.wantLimit {
				t.Errorf("daily limit = %d, want %d", limit, tc.wantLimit)
			}
		})
	}
}
