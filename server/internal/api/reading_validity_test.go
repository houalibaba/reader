package api

import (
	"testing"
)

func TestBuildReadingValiditySummaryUsesConfirmedRecordMedianAndThresholds(t *testing.T) {
	makeRecords := func() []confirmedReadingRecordMetric {
		records := make([]confirmedReadingRecordMetric, 0, 7)
		for i := 0; i < 7; i++ {
			records = append(records, confirmedReadingRecordMetric{effectiveReadingMs: 60_000, characterTapCount: 10})
		}
		return records
	}

	tests := []struct {
		name       string
		queries    int
		wantStatus string
	}{
		{name: "over 80 percent is normal", queries: 9, wantStatus: "normal"},
		{name: "over 60 percent is possibly normal", queries: 7, wantStatus: "possibly_normal"},
		{name: "60 percent remains low", queries: 6, wantStatus: "low_query_behavior"},
		{name: "under 20 percent is markedly low", queries: 1, wantStatus: "markedly_low_query_behavior"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			current := confirmedReadingRecordMetric{effectiveReadingMs: 60_000, characterTapCount: tc.queries}
			got := buildReadingValiditySummary(makeRecords(), current)
			if got.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", got.Status, tc.wantStatus)
			}
			if got.HistoricalValidRecords != 7 {
				t.Fatalf("historical valid records = %d, want 7", got.HistoricalValidRecords)
			}
		})
	}
}

func TestBuildReadingValiditySummaryRequiresSevenValidRecordsWithinRecentWindow(t *testing.T) {
	records := make([]confirmedReadingRecordMetric, 0, 14)
	for i := 0; i < 6; i++ {
		records = append(records, confirmedReadingRecordMetric{effectiveReadingMs: 60_000, characterTapCount: 10})
	}
	for i := 0; i < 8; i++ {
		records = append(records, confirmedReadingRecordMetric{effectiveReadingMs: 0, characterTapCount: 50})
	}
	current := confirmedReadingRecordMetric{effectiveReadingMs: 60_000, characterTapCount: 10}

	got := buildReadingValiditySummary(records, current)
	if got.Status != "insufficient_history" {
		t.Fatalf("status = %q, want insufficient_history", got.Status)
	}
	if got.HistoricalValidRecords != 6 {
		t.Fatalf("historical valid records = %d, want 6", got.HistoricalValidRecords)
	}
}

func TestBuildReadingValiditySummaryUsesMedianPerReadingRecord(t *testing.T) {
	records := make([]confirmedReadingRecordMetric, 0, 7)
	for i := 0; i < 6; i++ {
		records = append(records, confirmedReadingRecordMetric{effectiveReadingMs: 60_000, characterTapCount: 10})
	}
	records = append(records, confirmedReadingRecordMetric{effectiveReadingMs: 60_000, characterTapCount: 100})
	current := confirmedReadingRecordMetric{effectiveReadingMs: 60_000, characterTapCount: 7}

	got := buildReadingValiditySummary(records, current)
	if got.MedianQueriesPerMinute == nil || *got.MedianQueriesPerMinute != 10 {
		t.Fatalf("median queries per minute = %v, want 10", got.MedianQueriesPerMinute)
	}
	if got.Status != "possibly_normal" {
		t.Fatalf("status = %q, want possibly_normal using per-record median", got.Status)
	}
}

func TestSelectReadingValidityBaselineBacktracksToLatestSevenEligibleRecords(t *testing.T) {
	history := make([]readingSessionHistoryRecord, 0, 18)
	for i := 0; i < 14; i++ {
		record := readingSessionHistoryRecord{}
		if i < 6 {
			record.parentConfirmedActualReading = true
			record.metric = confirmedReadingRecordMetric{effectiveReadingMs: 60_000, characterTapCount: i + 1}
		} else {
			record.metric = confirmedReadingRecordMetric{effectiveReadingMs: 60_000, characterTapCount: 100 + i}
		}
		history = append(history, record)
	}
	olderRecord := readingSessionHistoryRecord{
		parentConfirmedActualReading: true,
		metric:                       confirmedReadingRecordMetric{effectiveReadingMs: 60_000, characterTapCount: 7},
	}
	history = append(history, olderRecord)

	got := selectReadingValidityBaseline(history)
	if len(got) != 7 {
		t.Fatalf("baseline records = %d, want 7", len(got))
	}
	for i := 0; i < 6; i++ {
		if got[i].characterTapCount != i+1 {
			t.Fatalf("baseline record %d taps = %d, want %d", i, got[i].characterTapCount, i+1)
		}
	}
	if got[6].characterTapCount != 7 {
		t.Fatalf("fallback record taps = %d, want 7 from the next older qualifying record", got[6].characterTapCount)
	}
}

func TestSelectReadingValidityBaselineUsesEligibleRecordsWithinRecent14WhenSufficient(t *testing.T) {
	history := make([]readingSessionHistoryRecord, 0, 15)
	for i := 0; i < 15; i++ {
		record := readingSessionHistoryRecord{metric: confirmedReadingRecordMetric{effectiveReadingMs: 60_000, characterTapCount: i + 1}}
		if i < 8 {
			record.parentConfirmedActualReading = true
		}
		history = append(history, record)
	}

	got := selectReadingValidityBaseline(history)
	if len(got) != 8 {
		t.Fatalf("baseline records = %d, want all 8 eligible records within recent 14", len(got))
	}
	if got[7].characterTapCount != 8 {
		t.Fatalf("last recent-window sample taps = %d, want 8; older records should not be included", got[7].characterTapCount)
	}
}

func TestReadingSessionCountsAsActualUsesParentConfirmationAsOverride(t *testing.T) {
	tests := []struct {
		name       string
		inferred   bool
		confirmed  bool
		actual     bool
		wantActual bool
	}{
		{name: "program inference can count a normal session", inferred: true, wantActual: true},
		{name: "insufficient program evidence is excluded", inferred: false, wantActual: false},
		{name: "parent rejection overrides program evidence", inferred: true, confirmed: true, actual: false, wantActual: false},
		{name: "parent approval overrides program inference", inferred: false, confirmed: true, actual: true, wantActual: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := readingSessionCountsAsActual(tc.inferred, tc.confirmed, tc.actual)
			if got != tc.wantActual {
				t.Fatalf("counts as actual = %t, want %t", got, tc.wantActual)
			}
		})
	}
}
