// Package handlers contains HTTP handler functions for the CineMatch API.
package handlers

import (
	"net/http"
	"time"
)

type healthResponse struct {
	Status        string  `json:"status"`
	Version       string  `json:"version"`
	UptimeSeconds float64 `json:"uptime_seconds"`
}

const buildVersion = "0.1.0"

// Health reports that the process is serving. It is public and unauthenticated,
// so it makes no database calls (a flood of probes cannot load Supabase or use
// its egress) and exposes no row counts.
func Health(startTime time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, healthResponse{
			Status:        "ok",
			Version:       buildVersion,
			UptimeSeconds: time.Since(startTime).Seconds(),
		})
	}
}
