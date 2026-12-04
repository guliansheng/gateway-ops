package relay

import (
	"encoding/json"
	"math"
	"time"
)

// Derive a summary only from one coherent completed frame. In particular, the
// presence of historical summary JSON cannot make mixed groups complete.
func publicMonitorCompleteSummary(view PublicGroupMonitor) *PublicGroupMonitorLastCompleteSummary {
	if view.UpdatedAt.IsZero() || !publicMonitorHasCompleteData(view) {
		return nil
	}
	summary := &PublicGroupMonitorLastCompleteSummary{
		StationID: view.StationID, Range: view.Range, ConfigurationKey: view.ConfigurationKey,
		GroupIDs:  make([]int64, 0, len(view.Groups)),
		UpdatedAt: view.UpdatedAt, GroupCount: len(view.Groups),
	}
	var total, success, promptTokens, readTokens float64
	for _, group := range view.Groups {
		summary.GroupIDs = append(summary.GroupIDs, group.ExternalID)
		for _, bucket := range group.Buckets {
			if bucket.Total < 0 || bucket.SuccessCount < 0 || bucket.SuccessCount > bucket.Total {
				return nil
			}
			total += float64(bucket.Total)
			success += float64(bucket.SuccessCount)
		}
		if group.CacheSampleStatus == "ready" {
			if group.CacheRatePromptTokens < 0 || group.CacheRateReadTokens < 0 || group.CacheRateReadTokens > group.CacheRatePromptTokens {
				return nil
			}
			summary.CacheGroupCount++
			promptTokens += float64(group.CacheRatePromptTokens)
			readTokens += float64(group.CacheRateReadTokens)
		}
	}
	// Use the existing status classification rather than reclassifying a
	// historical sample from current metadata or a shorter recent-call sample.
	frame := view
	setPublicMonitorSummary(&frame, true)
	summary.Summary = frame.Summary
	if total > 0 {
		value := success / total
		summary.Availability = &value
	}
	if promptTokens > 0 {
		value := readTokens / promptTokens
		summary.CacheRate = &value
	}
	return summary
}

func clonePublicMonitorSummary(summary *PublicGroupMonitorLastCompleteSummary) *PublicGroupMonitorLastCompleteSummary {
	if summary == nil {
		return nil
	}
	copy := *summary
	copy.GroupIDs = append([]int64(nil), summary.GroupIDs...)
	copy.Availability = cloneFloat64Pointer(summary.Availability)
	copy.CacheRate = cloneFloat64Pointer(summary.CacheRate)
	return &copy
}

func validPublicMonitorSummary(view PublicGroupMonitor, summary *PublicGroupMonitorLastCompleteSummary) bool {
	if summary == nil || summary.UpdatedAt.IsZero() || summary.UpdatedAt.After(time.Now().UTC()) || (!view.UpdatedAt.IsZero() && summary.UpdatedAt.After(view.UpdatedAt)) || summary.StationID != view.StationID || summary.Range != view.Range || summary.ConfigurationKey == "" || summary.ConfigurationKey != view.ConfigurationKey || summary.GroupCount != len(view.Groups) || len(summary.GroupIDs) != len(view.Groups) || summary.CacheGroupCount < 0 || summary.CacheGroupCount > summary.GroupCount {
		return false
	}
	ids := make(map[int64]bool, len(summary.GroupIDs))
	for _, id := range summary.GroupIDs {
		if ids[id] {
			return false
		}
		ids[id] = true
	}
	for _, group := range view.Groups {
		if !ids[group.ExternalID] {
			return false
		}
		delete(ids, group.ExternalID)
	}
	if len(ids) != 0 {
		return false
	}
	counts := summary.Summary
	if counts.Total != summary.GroupCount || counts.Available < 0 || counts.Degraded < 0 || counts.Unavailable < 0 || counts.Idle < 0 || counts.Disabled < 0 || counts.Unknown < 0 || counts.Available+counts.Degraded+counts.Unavailable+counts.Idle+counts.Disabled+counts.Unknown != counts.Total {
		return false
	}
	for _, rate := range []*float64{summary.Availability, summary.CacheRate} {
		if rate != nil && (math.IsNaN(*rate) || math.IsInf(*rate, 0) || *rate < 0 || *rate > 1) {
			return false
		}
	}
	return true
}

func samePublicMonitorSummaryScope(view, previous PublicGroupMonitor) bool {
	if view.StationID != previous.StationID || view.Range != previous.Range || view.ConfigurationKey == "" || view.ConfigurationKey != previous.ConfigurationKey || len(view.Groups) != len(previous.Groups) {
		return false
	}
	ids := make(map[int64]bool, len(previous.Groups))
	for _, group := range previous.Groups {
		if ids[group.ExternalID] {
			return false
		}
		ids[group.ExternalID] = true
	}
	for _, group := range view.Groups {
		if !ids[group.ExternalID] {
			return false
		}
		delete(ids, group.ExternalID)
	}
	return len(ids) == 0
}

// Keep a separately completed summary while individual groups advance. The
// caller has already isolated source/credential scope; also validate the public
// identity and actual monitored set before borrowing any previous frame.
func retainPublicMonitorSummary(view, previous PublicGroupMonitor) PublicGroupMonitor {
	if publicMonitorHasCompleteData(view) {
		// Complete frames calculate their own summary. Never carry an unrelated
		// old field into a new complete frame or its durable representation.
		view.LastCompleteSummary = nil
		return view
	}
	if !validPublicMonitorSummary(view, view.LastCompleteSummary) {
		view.LastCompleteSummary = nil
	}
	if !samePublicMonitorSummaryScope(view, previous) {
		return view
	}
	candidate := publicMonitorCompleteSummary(previous)
	if candidate == nil && validPublicMonitorSummary(previous, previous.LastCompleteSummary) {
		candidate = previous.LastCompleteSummary
	}
	if validPublicMonitorSummary(view, candidate) && (view.LastCompleteSummary == nil || candidate.UpdatedAt.After(view.LastCompleteSummary.UpdatedAt)) {
		view.LastCompleteSummary = clonePublicMonitorSummary(candidate)
	}
	return view
}

// Legacy version-1 rows omitted summary_complete; explicit false means a mixed
// frame and must never be accepted as a completed durable station snapshot.
func publicMonitorStoredSummaryComplete(data []byte) bool {
	var fields struct {
		Complete json.RawMessage `json:"summary_complete"`
	}
	if json.Unmarshal(data, &fields) != nil {
		return false
	}
	if len(fields.Complete) == 0 {
		return true
	}
	return string(fields.Complete) == "true"
}
