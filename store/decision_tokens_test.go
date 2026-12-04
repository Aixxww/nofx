package store

import (
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// TestDecisionRecordTokenUsageRoundTrip verifies the token-usage columns
// added for the dashboard persist through LogDecision and come back on the
// API struct, and that records logged without usage read back as zero
// ("not measured") rather than failing or inventing values.
func TestDecisionRecordTokenUsageRoundTrip(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}

	decisions := NewDecisionStore(db)
	if err := decisions.initTables(); err != nil {
		t.Fatalf("init decision table: %v", err)
	}

	withUsage := &DecisionRecord{
		TraderID:            "trader-1",
		CycleNumber:         7,
		Timestamp:           time.Now().UTC(),
		Success:             true,
		AIRequestDurationMs: 2700,
		InputTokens:         28012,
		OutputTokens:        409,
		TotalTokens:         28421,
	}
	if err := decisions.LogDecision(withUsage); err != nil {
		t.Fatalf("log decision with usage: %v", err)
	}

	withoutUsage := &DecisionRecord{
		TraderID:    "trader-1",
		CycleNumber: 8,
		Timestamp:   time.Now().UTC().Add(time.Minute),
		Success:     true,
	}
	if err := decisions.LogDecision(withoutUsage); err != nil {
		t.Fatalf("log decision without usage: %v", err)
	}

	records, err := decisions.GetLatestRecords("trader-1", 10)
	if err != nil {
		t.Fatalf("get latest records: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 records, got %d", len(records))
	}

	// GetLatestRecords returns oldest first.
	first, second := records[0], records[1]
	if first.InputTokens != 28012 || first.OutputTokens != 409 || first.TotalTokens != 28421 {
		t.Fatalf("token usage did not round-trip: got input=%d output=%d total=%d",
			first.InputTokens, first.OutputTokens, first.TotalTokens)
	}
	if first.AIRequestDurationMs != 2700 {
		t.Fatalf("duration did not round-trip: got %d", first.AIRequestDurationMs)
	}
	if second.InputTokens != 0 || second.OutputTokens != 0 || second.TotalTokens != 0 {
		t.Fatalf("record without usage must read back zero, got input=%d output=%d total=%d",
			second.InputTokens, second.OutputTokens, second.TotalTokens)
	}
}
