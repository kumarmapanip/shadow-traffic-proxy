package metrics

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func TestSnapshotMath(t *testing.T) {
	c := New()
	if got := c.Snapshot(); got.MatchRatePct != 0 || got.Total != 0 {
		t.Fatalf("empty snapshot = %+v, want all zero", got)
	}

	c.IncMatch()
	c.IncMatch()
	c.IncMismatch()
	c.IncError()
	c.IncDropped()

	got := c.Snapshot()
	if got.Total != 5 || got.Matches != 2 || got.Mismatches != 1 || got.Errors != 1 || got.Dropped != 1 {
		t.Fatalf("snapshot counts = %+v", got)
	}
	// Errors and drops are excluded from the rate: 2 / (2 + 1).
	want := 200.0 / 3.0
	if diff := got.MatchRatePct - want; diff < -0.001 || diff > 0.001 {
		t.Fatalf("match rate = %v, want %v", got.MatchRatePct, want)
	}
}

func TestServeHTTP(t *testing.T) {
	c := New()
	c.IncMatch()

	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))

	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type = %q", ct)
	}
	var snap Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("response is not JSON: %v", err)
	}
	if snap.Matches != 1 || snap.MatchRatePct != 100 {
		t.Fatalf("snapshot = %+v", snap)
	}
}
