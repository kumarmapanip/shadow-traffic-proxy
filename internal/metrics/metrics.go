// Package metrics tracks shadow comparison outcomes and exposes them
// over HTTP.
package metrics

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
)

// Counters records shadow comparison outcomes. The zero value is ready to
// use and safe for concurrent access.
type Counters struct {
	matches    atomic.Int64
	mismatches atomic.Int64
	errors     atomic.Int64
	dropped    atomic.Int64
}

// New returns a zeroed Counters.
func New() *Counters { return &Counters{} }

func (c *Counters) IncMatch()    { c.matches.Add(1) }
func (c *Counters) IncMismatch() { c.mismatches.Add(1) }
func (c *Counters) IncError()    { c.errors.Add(1) }
func (c *Counters) IncDropped()  { c.dropped.Add(1) }

// Snapshot is a point-in-time view of the counters.
type Snapshot struct {
	Total      int64 `json:"total"`
	Matches    int64 `json:"matches"`
	Mismatches int64 `json:"mismatches"`
	Errors     int64 `json:"errors"`
	// Dropped counts shadows that were never sent because the concurrency
	// cap was reached. They are excluded from the match rate.
	Dropped int64 `json:"dropped"`
	// MatchRatePct is matches / (matches + mismatches) * 100. Comparisons
	// that errored (candidate down, unextractable output) or were dropped
	// never reached a verdict and are excluded. Zero when nothing has
	// completed yet.
	MatchRatePct float64 `json:"match_rate_pct"`
}

// Snapshot returns a consistent point-in-time view of the counters.
func (c *Counters) Snapshot() Snapshot {
	m, mm, e, d := c.matches.Load(), c.mismatches.Load(), c.errors.Load(), c.dropped.Load()
	s := Snapshot{Matches: m, Mismatches: mm, Errors: e, Dropped: d, Total: m + mm + e + d}
	if completed := m + mm; completed > 0 {
		s.MatchRatePct = float64(m) / float64(completed) * 100
	}
	return s
}

// ServeHTTP implements http.Handler, rendering the snapshot as JSON.
func (c *Counters) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(c.Snapshot())
}
