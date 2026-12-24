package api

import "sort"

type confirmedReadingRecordMetric struct {
	effectiveReadingMs int64
	characterTapCount  int
}

type readingSessionHistoryRecord struct {
	parentConfirmedActualReading bool
	metric                       confirmedReadingRecordMetric
}

func readingSessionCountsAsActual(inferredActualReading, hasParentConfirmation, parentConfirmedActualReading bool) bool {
	if hasParentConfirmation {
		return parentConfirmedActualReading
	}
	return inferredActualReading
}

type readingValiditySummary struct {
	Status                   string   `json:"status"`
	HistoricalValidRecords   int      `json:"historical_valid_records"`
	MedianQueriesPerMinute   *float64 `json:"median_queries_per_minute"`
	CurrentQueriesPerMinute  *float64 `json:"current_queries_per_minute"`
	CurrentRatioPct          *float64 `json:"current_ratio_pct"`
	CurrentCharacterTapCount int      `json:"current_character_tap_count"`
	CurrentEffectiveMinutes  float64  `json:"current_effective_minutes"`
	Interpretation           string   `json:"interpretation"`
}

func selectReadingValidityBaseline(history []readingSessionHistoryRecord) []confirmedReadingRecordMetric {
	windowEnd := len(history)
	if windowEnd > 14 {
		windowEnd = 14
	}

	eligibleInWindow := make([]confirmedReadingRecordMetric, 0, windowEnd)
	for _, record := range history[:windowEnd] {
		if record.parentConfirmedActualReading && record.metric.effectiveReadingMs > 0 {
			eligibleInWindow = append(eligibleInWindow, record.metric)
		}
	}
	if len(eligibleInWindow) >= 7 {
		return eligibleInWindow
	}

	latestSevenEligible := make([]confirmedReadingRecordMetric, 0, 7)
	for _, record := range history {
		if record.parentConfirmedActualReading && record.metric.effectiveReadingMs > 0 {
			latestSevenEligible = append(latestSevenEligible, record.metric)
			if len(latestSevenEligible) == 7 {
				break
			}
		}
	}
	return latestSevenEligible
}

func buildReadingValiditySummary(historicalRecords []confirmedReadingRecordMetric, current confirmedReadingRecordMetric) readingValiditySummary {
	rates := make([]float64, 0, len(historicalRecords))
	for _, record := range historicalRecords {
		if record.effectiveReadingMs <= 0 {
			continue
		}
		minutes := float64(record.effectiveReadingMs) / 60000.0
		rates = append(rates, float64(record.characterTapCount)/minutes)
	}
	sort.Float64s(rates)

	result := readingValiditySummary{
		Status:                 "insufficient_history",
		HistoricalValidRecords: len(rates),
		Interpretation:         "点读频率只是辅助信号，不能单独判定是否真实阅读；没有新字查询也不代表没有阅读。",
	}
	if len(rates) > 0 {
		median := rates[len(rates)/2]
		if len(rates)%2 == 0 {
			median = (rates[len(rates)/2-1] + rates[len(rates)/2]) / 2
		}
		result.MedianQueriesPerMinute = &median
	}

	if current.effectiveReadingMs > 0 {
		minutes := float64(current.effectiveReadingMs) / 60000.0
		currentRate := float64(current.characterTapCount) / minutes
		result.CurrentCharacterTapCount = current.characterTapCount
		result.CurrentEffectiveMinutes = minutes
		result.CurrentQueriesPerMinute = &currentRate
	}

	if len(rates) < 7 {
		result.Status = "insufficient_history"
		return result
	}
	median := *result.MedianQueriesPerMinute
	if median <= 0 {
		result.Status = "zero_baseline"
		return result
	}
	if result.CurrentQueriesPerMinute == nil {
		result.Status = "awaiting_confirmed_reading"
		return result
	}

	ratio := *result.CurrentQueriesPerMinute / median * 100
	result.CurrentRatioPct = &ratio
	switch {
	case ratio > 80:
		result.Status = "normal"
	case ratio > 60:
		result.Status = "possibly_normal"
	case ratio < 20:
		result.Status = "markedly_low_query_behavior"
	default:
		result.Status = "low_query_behavior"
	}
	return result
}
