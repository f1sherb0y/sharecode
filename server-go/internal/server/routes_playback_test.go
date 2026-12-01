package server

import (
	"encoding/json"
	"testing"
	"time"
)

func TestExtractLanguageHistoryFromAuditEvents(t *testing.T) {
	t0 := time.Date(2026, 9, 17, 1, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 9, 17, 1, 5, 0, 0, time.UTC)
	t2 := time.Date(2026, 9, 17, 1, 10, 0, 0, time.UTC)
	t3 := time.Date(2026, 9, 17, 1, 15, 0, 0, time.UTC)

	events := []roomLanguageEventRow{
		{Action: "room.created", CreatedAt: t0, Details: json.RawMessage(`{"language":"python","isPrivate":false}`)},
		// Rename without language change should be ignored.
		{Action: "room.updated", CreatedAt: t1, Details: json.RawMessage(`{"language":{"before":"python","after":"python"},"nameChanged":true}`)},
		{Action: "room.updated", CreatedAt: t2, Details: json.RawMessage(`{"language":{"before":"python","after":"markdown"}}`)},
		{Action: "room.updated", CreatedAt: t3, Details: json.RawMessage(`{"language":{"before":"markdown","after":"cpp"}}`)},
	}

	initial, changes := extractLanguageHistory(events)
	if initial == nil || *initial != "python" {
		t.Fatalf("expected initial language python, got %v", initial)
	}
	want := []playbackLanguageChange{
		{Timestamp: t2, Language: "markdown"},
		{Timestamp: t3, Language: "cpp"},
	}
	if len(changes) != len(want) {
		t.Fatalf("expected %d changes, got %d (%+v)", len(want), len(changes), changes)
	}
	for i := range want {
		if changes[i] != want[i] {
			t.Fatalf("change[%d]: expected %+v, got %+v", i, want[i], changes[i])
		}
	}
}

func TestExtractLanguageHistoryInfersInitialWhenCreatedMissing(t *testing.T) {
	t1 := time.Date(2026, 9, 17, 1, 5, 0, 0, time.UTC)
	events := []roomLanguageEventRow{
		{Action: "room.updated", CreatedAt: t1, Details: json.RawMessage(`{"language":{"before":"python","after":"markdown"}}`)},
	}

	initial, changes := extractLanguageHistory(events)
	if initial == nil || *initial != "python" {
		t.Fatalf("expected initial language python, got %v", initial)
	}
	if len(changes) != 1 || changes[0].Language != "markdown" || !changes[0].Timestamp.Equal(t1) {
		t.Fatalf("unexpected changes: %+v", changes)
	}
}
