package storage

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

const (
	maxRelayMonitorStatisticsEvents = 200000
	maxRelayMonitorStatisticsBytes  = 64 << 20
	maxRelayMonitorStatisticsGroups = 256
	maxRelayMonitorCoverageRanges   = 128
	relayMonitorStatisticsLockBase  = int64(0x524d535441540000)
)

// RelayMonitorMetricEvent is the minimal aggregate-only event projection persisted
// for cumulative relay monitoring. Never add raw identifiers or upstream payloads.
type RelayMonitorMetricEvent struct {
	GroupID             int64
	Kind                int
	Identity            string
	RequestHash         string
	ClientHash          string
	CreatedAt           int64
	Success             bool
	Model               string
	Stream              bool
	FirstTokenMS        *int64
	DurationMS          *int64
	FailureReason       string
	InputTokens         int64
	CacheReadTokens     int64
	CacheCreationTokens int64
}

type RelayMonitorCoverage struct {
	GroupID           int64
	Kind              int
	Start             int64
	End               int64
	CollectedAt       time.Time
	LatestCollectedAt time.Time
}

type RelayMonitorBucketStats struct {
	GroupID           int64 `json:"group_id"`
	Bucket            int   `json:"bucket"`
	Total             int64 `json:"total"`
	SuccessCount      int64 `json:"success_count"`
	FailureCount      int64 `json:"failure_count"`
	FirstTokenSum     int64 `json:"first_token_sum"`
	FirstTokenCount   int64 `json:"first_token_count"`
	DurationSum       int64 `json:"duration_sum"`
	DurationCount     int64 `json:"duration_count"`
	CacheSampleCount  int64 `json:"cache_sample_count"`
	CachePromptTokens int64 `json:"cache_prompt_tokens"`
	CacheReadTokens   int64 `json:"cache_read_tokens"`
}

type RelayMonitorStatistics struct {
	Coverage []RelayMonitorCoverage
	Buckets  []RelayMonitorBucketStats
	Recent   []RelayMonitorMetricEvent
}

type relayMonitorMetricFact struct {
	ID                  uint      `gorm:"primaryKey"`
	StationID           uint      `gorm:"column:station_id;not null;uniqueIndex:idx_relay_monitor_fact_identity,priority:1;index:idx_relay_monitor_fact_time,priority:1;index:idx_relay_monitor_fact_request,priority:1,where:request_hash <> '';index:idx_relay_monitor_fact_client,priority:1,where:client_hash <> '';check:chk_relay_monitor_fact_station,station_id > 0"`
	SourceHash          string    `gorm:"column:source_hash;size:64;not null;uniqueIndex:idx_relay_monitor_fact_identity,priority:2;index:idx_relay_monitor_fact_time,priority:2;index:idx_relay_monitor_fact_request,priority:2,where:request_hash <> '';index:idx_relay_monitor_fact_client,priority:2,where:client_hash <> '';check:chk_relay_monitor_fact_source,source_hash ~ '^[0-9a-f]{64}$'"`
	GroupID             int64     `gorm:"column:group_id;not null;uniqueIndex:idx_relay_monitor_fact_identity,priority:3;index:idx_relay_monitor_fact_request,priority:3,where:request_hash <> '';index:idx_relay_monitor_fact_client,priority:3,where:client_hash <> '';check:chk_relay_monitor_fact_group,group_id > 0"`
	Kind                int       `gorm:"column:kind;not null;uniqueIndex:idx_relay_monitor_fact_identity,priority:4;check:chk_relay_monitor_fact_kind,kind IN (0, 1)"`
	Identity            string    `gorm:"column:identity;size:64;not null;uniqueIndex:idx_relay_monitor_fact_identity,priority:5;check:chk_relay_monitor_fact_identity,identity ~ '^[0-9a-f]{64}$'"`
	RequestHash         string    `gorm:"column:request_hash;size:64;not null;default:'';index:idx_relay_monitor_fact_request,priority:4,where:request_hash <> '';check:chk_relay_monitor_fact_request,request_hash = '' OR request_hash ~ '^[0-9a-f]{64}$'"`
	ClientHash          string    `gorm:"column:client_hash;size:64;not null;default:'';index:idx_relay_monitor_fact_client,priority:4,where:client_hash <> '';check:chk_relay_monitor_fact_client,client_hash = '' OR client_hash ~ '^[0-9a-f]{64}$'"`
	CreatedAt           int64     `gorm:"column:created_at_ns;not null;index:idx_relay_monitor_fact_time,priority:3"`
	CollectedAt         time.Time `gorm:"column:collected_at;not null;check:chk_relay_monitor_fact_collected_at,collected_at <= CURRENT_TIMESTAMP"`
	Success             bool      `gorm:"column:success;not null"`
	Model               string    `gorm:"column:model;type:text;not null;default:''"`
	Stream              bool      `gorm:"column:stream;not null;default:false"`
	FirstTokenMS        *int64    `gorm:"column:first_token_ms"`
	DurationMS          *int64    `gorm:"column:duration_ms"`
	FailureReason       string    `gorm:"column:failure_reason;type:text;not null;default:''"`
	InputTokens         int64     `gorm:"column:input_tokens;not null;default:0"`
	CacheReadTokens     int64     `gorm:"column:cache_read_tokens;not null;default:0"`
	CacheCreationTokens int64     `gorm:"column:cache_creation_tokens;not null;default:0"`
}

func (relayMonitorMetricFact) TableName() string { return "relay_monitor_metric_facts" }

type relayMonitorRecentRow struct {
	GroupID       int64  `json:"group_id"`
	Kind          int    `json:"kind"`
	CreatedAtNS   int64  `json:"created_at_ns"`
	Success       bool   `json:"success"`
	Model         string `json:"model"`
	Stream        bool   `json:"stream"`
	FirstTokenMS  *int64 `json:"first_token_ms"`
	DurationMS    *int64 `json:"duration_ms"`
	FailureReason string `json:"failure_reason"`
}

type relayMonitorCoverageRow struct {
	ID                uint      `gorm:"primaryKey"`
	StationID         uint      `gorm:"column:station_id;not null;uniqueIndex:idx_relay_monitor_coverage_scope,priority:1;index:idx_relay_monitor_coverage_lookup,priority:1"`
	SourceHash        string    `gorm:"column:source_hash;size:64;not null;uniqueIndex:idx_relay_monitor_coverage_scope,priority:2;index:idx_relay_monitor_coverage_lookup,priority:2"`
	GroupID           int64     `gorm:"column:group_id;not null;uniqueIndex:idx_relay_monitor_coverage_scope,priority:3;index:idx_relay_monitor_coverage_lookup,priority:3"`
	Kind              int       `gorm:"column:kind;not null;uniqueIndex:idx_relay_monitor_coverage_scope,priority:4;index:idx_relay_monitor_coverage_lookup,priority:4"`
	Start             int64     `gorm:"column:start_ns;not null;uniqueIndex:idx_relay_monitor_coverage_scope,priority:5;index:idx_relay_monitor_coverage_lookup,priority:5"`
	End               int64     `gorm:"column:end_ns;not null;uniqueIndex:idx_relay_monitor_coverage_scope,priority:6;check:chk_relay_monitor_coverage_range,end_ns > start_ns"`
	CollectedAt       time.Time `gorm:"column:collected_at;not null;check:chk_relay_monitor_coverage_collected_at,collected_at <= CURRENT_TIMESTAMP"`
	LatestCollectedAt time.Time `gorm:"column:latest_collected_at;not null;check:chk_relay_monitor_coverage_latest_collected_at,latest_collected_at >= collected_at AND latest_collected_at <= CURRENT_TIMESTAMP"`
}

func (relayMonitorCoverageRow) TableName() string { return "relay_monitor_coverage" }

func validRelayMonitorHash(value string, allowEmpty bool) bool {
	if value == "" && allowEmpty {
		return true
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32
}

func validateRelayMonitorGroups(groupIDs []int64) ([]int64, error) {
	if len(groupIDs) == 0 || len(groupIDs) > maxRelayMonitorStatisticsGroups {
		return nil, errors.New("invalid relay monitor group set")
	}
	seen := make(map[int64]struct{}, len(groupIDs))
	groups := make([]int64, 0, len(groupIDs))
	for _, id := range groupIDs {
		if id <= 0 {
			return nil, errors.New("invalid relay monitor group id")
		}
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			groups = append(groups, id)
		}
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i] < groups[j] })
	return groups, nil
}

func validateRelayMonitorRange(start, end int64) error {
	if end <= start {
		return errors.New("invalid relay monitor range")
	}
	return nil
}

func relayMonitorEventEstimatedBytes(event RelayMonitorMetricEvent) int64 {
	estimated := int64(256 + len(event.Identity) + len(event.RequestHash) + len(event.ClientHash) + len(event.Model) + len(event.FailureReason))
	if event.FirstTokenMS != nil {
		estimated += 8
	}
	if event.DurationMS != nil {
		estimated += 8
	}
	return estimated
}

type relayMonitorIntervalEventChunk struct {
	start, end int64
	events     []RelayMonitorMetricEvent
}

// splitRelayMonitorIntervalEvents keeps equal-timestamp rows together and
// represents each chunk with an exact contiguous half-open time range. A
// timestamp group that cannot fit by itself fails closed instead of inventing
// a coverage boundary through indistinguishable events.
func splitRelayMonitorIntervalEvents(start, end int64, events []RelayMonitorMetricEvent) ([]relayMonitorIntervalEventChunk, error) {
	return splitRelayMonitorIntervalEventsWithLimits(start, end, events, maxRelayMonitorStatisticsEvents, maxRelayMonitorStatisticsBytes)
}

func splitRelayMonitorIntervalEventsWithLimits(start, end int64, events []RelayMonitorMetricEvent, maxEvents int, maxBytes int64) ([]relayMonitorIntervalEventChunk, error) {
	if end <= start || len(events) == 0 || maxEvents <= 0 || maxBytes <= 0 {
		return nil, errors.New("invalid relay monitor interval split")
	}
	ordered := append([]RelayMonitorMetricEvent(nil), events...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].CreatedAt < ordered[j].CreatedAt })
	chunks := make([]relayMonitorIntervalEventChunk, 0, 2)
	chunkStart, chunkIndex := start, 0
	chunkEvents, chunkBytes := 0, int64(0)
	for index := 0; index < len(ordered); {
		next := index + 1
		groupBytes := relayMonitorEventEstimatedBytes(ordered[index])
		for next < len(ordered) && ordered[next].CreatedAt == ordered[index].CreatedAt {
			groupBytes += relayMonitorEventEstimatedBytes(ordered[next])
			next++
		}
		groupCount := next - index
		if groupCount > maxEvents || groupBytes > maxBytes {
			return nil, errors.New("relay monitor timestamp group exceeds interval limits")
		}
		if chunkEvents > 0 && (chunkEvents+groupCount > maxEvents || chunkBytes+groupBytes > maxBytes) {
			boundary := ordered[index].CreatedAt
			if boundary <= chunkStart || boundary >= end {
				return nil, errors.New("invalid relay monitor interval split boundary")
			}
			chunks = append(chunks, relayMonitorIntervalEventChunk{start: chunkStart, end: boundary, events: ordered[chunkIndex:index]})
			chunkStart, chunkIndex, chunkEvents, chunkBytes = boundary, index, 0, 0
		}
		chunkEvents += groupCount
		chunkBytes += groupBytes
		index = next
	}
	chunks = append(chunks, relayMonitorIntervalEventChunk{start: chunkStart, end: end, events: ordered[chunkIndex:]})
	return chunks, nil
}

// SaveMonitorInterval persists one fully collected source interval as minimal
// facts and exact coverage. Oversized intervals are partitioned at event-time
// boundaries; every chunk is atomic, while a later chunk failure leaves only
// those exact committed subranges covered. Partial upstream reads must never
// call this method.
func (r *RelayStations) SaveMonitorInterval(ctx context.Context, stationID uint, sourceHash string, groupIDs []int64, kind int, start, end int64, collectedAt time.Time, events []RelayMonitorMetricEvent) error {
	return r.saveMonitorIntervalWithLimits(ctx, stationID, sourceHash, groupIDs, kind, start, end, collectedAt, events, maxRelayMonitorStatisticsEvents, maxRelayMonitorStatisticsBytes)
}

func (r *RelayStations) saveMonitorIntervalWithLimits(ctx context.Context, stationID uint, sourceHash string, groupIDs []int64, kind int, start, end int64, collectedAt time.Time, events []RelayMonitorMetricEvent, maxEvents int, maxBytes int64) error {
	groups, err := validateRelayMonitorGroups(groupIDs)
	now := time.Now().UTC()
	if err != nil || stationID == 0 || !validRelayMonitorHash(sourceHash, false) || (kind != 0 && kind != 1) || validateRelayMonitorRange(start, end) != nil || collectedAt.IsZero() || collectedAt.After(now) {
		return errors.New("invalid relay monitor interval")
	}
	sourceHash = strings.ToLower(sourceHash)
	groupSet := make(map[int64]struct{}, len(groups))
	for _, id := range groups {
		groupSet[id] = struct{}{}
	}
	for i := range events {
		e := &events[i]
		if _, ok := groupSet[e.GroupID]; !ok || e.Kind != kind || e.CreatedAt < start || e.CreatedAt >= end || time.Unix(0, e.CreatedAt).After(collectedAt) || !validRelayMonitorHash(e.Identity, false) || !validRelayMonitorHash(e.RequestHash, true) || !validRelayMonitorHash(e.ClientHash, true) || e.InputTokens < 0 || e.CacheReadTokens < 0 || e.CacheCreationTokens < 0 || (e.FirstTokenMS != nil && *e.FirstTokenMS < 0) || (e.DurationMS != nil && *e.DurationMS < 0) {
			return errors.New("invalid relay monitor event")
		}
		if int64(len(e.Model))+int64(len(e.FailureReason)) > 8192 {
			return errors.New("relay monitor event projection too large")
		}
	}

	// The database stores exactly one row per source log identity. Duplicate
	// identities can occur in paged input; collapse them before generating SQL so
	// PostgreSQL never attempts to update one conflict target twice in one INSERT.
	events = dedupeRelayMonitorInput(events)
	estimated := int64(0)
	for _, event := range events {
		estimated += relayMonitorEventEstimatedBytes(event)
	}
	if len(events) > maxEvents || estimated > maxBytes {
		chunks, err := splitRelayMonitorIntervalEventsWithLimits(start, end, events, maxEvents, maxBytes)
		if err != nil {
			return err
		}
		// Each chunk represents an exact, contiguous time interval. Successful
		// chunks remain valid coverage if a later write fails; missing chunks are
		// retried by the normal coverage planner and never imply full completion.
		for _, chunk := range chunks {
			if err := r.saveMonitorIntervalWithLimits(ctx, stationID, sourceHash, groups, kind, chunk.start, chunk.end, collectedAt, chunk.events, maxEvents, maxBytes); err != nil {
				return err
			}
		}
		return nil
	}
	db := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	return db.Transaction(func(tx *gorm.DB) error {
		// Coordinate writes with pruning's exclusive lock, then serialize every source and range for this station.
		if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(?)", relayMonitorStatisticsLockBase).Error; err != nil {
			return err
		}
		if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", relayMonitorStatisticsLockBase+int64(stationID)).Error; err != nil {
			return err
		}
		var newer int64
		if err := tx.Model(&relayMonitorCoverageRow{}).
			Where("station_id = ? AND source_hash = ? AND group_id IN ? AND kind = ? AND start_ns < ? AND end_ns > ? AND latest_collected_at > ?", stationID, sourceHash, groups, kind, end, start, collectedAt).Count(&newer).Error; err != nil {
			return err
		}
		if newer != 0 {
			return errors.New("relay monitor interval is older than stored coverage")
		}

		coverageByGroup := make(map[int64][]relayMonitorCoverageRow, len(groups))
		for _, groupID := range groups {
			var rows []relayMonitorCoverageRow
			if err := tx.Where("station_id = ? AND source_hash = ? AND group_id = ? AND kind = ?", stationID, sourceHash, groupID, kind).Order("start_ns ASC").Find(&rows).Error; err != nil {
				return err
			}
			coverageByGroup[groupID] = rows
		}
		allAlreadyCovered := true
		for _, groupID := range groups {
			if !relayCoverageHasCollection(coverageByGroup[groupID], start, end, collectedAt) {
				allAlreadyCovered = false
				break
			}
		}
		if allAlreadyCovered {
			return nil
		}

		if err := tx.Where("station_id = ? AND source_hash = ? AND group_id IN ? AND kind = ? AND created_at_ns >= ? AND created_at_ns < ?", stationID, sourceHash, groups, kind, start, end).Delete(&relayMonitorMetricFact{}).Error; err != nil {
			return err
		}
		if len(events) > 0 {
			rows := make([]relayMonitorMetricFact, 0, len(events))
			for _, e := range events {
				rows = append(rows, relayMonitorMetricFact{
					StationID: stationID, SourceHash: sourceHash, GroupID: e.GroupID, Kind: e.Kind,
					Identity: strings.ToLower(e.Identity), RequestHash: strings.ToLower(e.RequestHash), ClientHash: strings.ToLower(e.ClientHash),
					CreatedAt: e.CreatedAt, CollectedAt: collectedAt, Success: e.Success, Model: e.Model, Stream: e.Stream,
					FirstTokenMS: e.FirstTokenMS, DurationMS: e.DurationMS, FailureReason: e.FailureReason,
					InputTokens: e.InputTokens, CacheReadTokens: e.CacheReadTokens, CacheCreationTokens: e.CacheCreationTokens,
				})
			}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "station_id"}, {Name: "source_hash"}, {Name: "group_id"}, {Name: "kind"}, {Name: "identity"}},
				DoUpdates: clause.AssignmentColumns([]string{"request_hash", "client_hash", "created_at_ns", "collected_at", "success", "model", "stream", "first_token_ms", "duration_ms", "failure_reason", "input_tokens", "cache_read_tokens", "cache_creation_tokens"}),
				Where:     clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "EXCLUDED.collected_at > relay_monitor_metric_facts.collected_at"}}},
			}).CreateInBatches(&rows, 1000).Error; err != nil {
				return err
			}
		}
		for _, groupID := range groups {
			if err := replaceRelayMonitorCoverage(tx, stationID, sourceHash, groupID, kind, start, end, collectedAt); err != nil {
				return err
			}
		}
		return nil
	})
}

func dedupeRelayMonitorInput(events []RelayMonitorMetricEvent) []RelayMonitorMetricEvent {
	if len(events) < 2 {
		return events
	}
	type key struct {
		group int64
		id    string
	}
	positions := make(map[key]int, len(events))
	out := make([]RelayMonitorMetricEvent, 0, len(events))
	for _, event := range events {
		event.Identity = strings.ToLower(event.Identity)
		event.RequestHash = strings.ToLower(event.RequestHash)
		event.ClientHash = strings.ToLower(event.ClientHash)
		k := key{event.GroupID, event.Identity}
		if index, ok := positions[k]; ok {
			// Keep the last input representation for an identity, as duplicate pages
			// are expected to carry the same upstream row and latest normalization.
			out[index] = event
			continue
		}
		positions[k] = len(out)
		out = append(out, event)
	}
	return out
}

type relayCoverageSegment struct {
	start, end int64
	at         time.Time // oldest collection time represented by this segment
	latest     time.Time // newest collection time; protects against stale replacement
}

func relayCoverageLatest(row relayMonitorCoverageRow) time.Time {
	if row.LatestCollectedAt.IsZero() {
		return row.CollectedAt
	}
	return row.LatestCollectedAt
}

func relayCoverageHasCollection(rows []relayMonitorCoverageRow, start, end int64, at time.Time) bool {
	cursor := start
	ordered := append([]relayMonitorCoverageRow(nil), rows...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Start < ordered[j].Start })
	for _, row := range ordered {
		if row.End <= cursor || row.Start >= end {
			continue
		}
		if row.Start > cursor || relayCoverageLatest(row).Before(at) {
			return false
		}
		if row.End > cursor {
			cursor = row.End
		}
		if cursor >= end {
			return true
		}
	}
	return false
}

func maxRelayCoverageTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return b
	}
	return a
}

func minRelayCoverageTime(a, b time.Time) time.Time {
	if a.After(b) {
		return b
	}
	return a
}

func replaceRelayCoverageSegments(rows []relayMonitorCoverageRow, start, end int64, collectedAt time.Time) ([]relayCoverageSegment, error) {
	segments := make([]relayCoverageSegment, 0, len(rows)+2)
	for _, row := range rows {
		latest := relayCoverageLatest(row)
		if row.End <= start || row.Start >= end {
			segments = append(segments, relayCoverageSegment{row.Start, row.End, row.CollectedAt, latest})
			continue
		}
		if row.Start < start {
			segments = append(segments, relayCoverageSegment{row.Start, start, row.CollectedAt, latest})
		}
		if row.End > end {
			segments = append(segments, relayCoverageSegment{end, row.End, row.CollectedAt, latest})
		}
	}
	segments = append(segments, relayCoverageSegment{start, end, collectedAt, collectedAt})
	sort.Slice(segments, func(i, j int) bool {
		if segments[i].start == segments[j].start {
			return segments[i].end < segments[j].end
		}
		return segments[i].start < segments[j].start
	})
	merged := make([]relayCoverageSegment, 0, len(segments))
	for _, seg := range segments {
		if seg.end <= seg.start {
			return nil, errors.New("invalid relay monitor coverage segment")
		}
		if len(merged) > 0 {
			last := &merged[len(merged)-1]
			if seg.start < last.end {
				return nil, errors.New("overlapping relay monitor coverage segments")
			}
			if seg.start == last.end && seg.at.Equal(last.at) {
				last.end = seg.end
				last.latest = maxRelayCoverageTime(last.latest, seg.latest)
				continue
			}
		}
		merged = append(merged, seg)
	}
	for len(merged) > maxRelayMonitorCoverageRanges {
		mergeAt := -1
		for i := 0; i+1 < len(merged); i++ {
			if merged[i].end == merged[i+1].start {
				mergeAt = i
				break
			}
		}
		if mergeAt < 0 {
			return nil, errors.New("relay monitor coverage interval limit exceeded")
		}
		left, right := merged[mergeAt], merged[mergeAt+1]
		merged[mergeAt] = relayCoverageSegment{
			start: left.start, end: right.end,
			at:     minRelayCoverageTime(left.at, right.at),
			latest: maxRelayCoverageTime(left.latest, right.latest),
		}
		copy(merged[mergeAt+1:], merged[mergeAt+2:])
		merged = merged[:len(merged)-1]
		// Coalesce equal-oldest neighbors without bridging holes and retain the
		// maximum collection timestamp that guards against stale replacements.
		if mergeAt > 0 && merged[mergeAt-1].end == merged[mergeAt].start && merged[mergeAt-1].at.Equal(merged[mergeAt].at) {
			merged[mergeAt-1].end = merged[mergeAt].end
			merged[mergeAt-1].latest = maxRelayCoverageTime(merged[mergeAt-1].latest, merged[mergeAt].latest)
			copy(merged[mergeAt:], merged[mergeAt+1:])
			merged = merged[:len(merged)-1]
			mergeAt--
		}
		if mergeAt+1 < len(merged) && merged[mergeAt].end == merged[mergeAt+1].start && merged[mergeAt].at.Equal(merged[mergeAt+1].at) {
			merged[mergeAt].end = merged[mergeAt+1].end
			merged[mergeAt].latest = maxRelayCoverageTime(merged[mergeAt].latest, merged[mergeAt+1].latest)
			copy(merged[mergeAt+1:], merged[mergeAt+2:])
			merged = merged[:len(merged)-1]
		}
	}
	return merged, nil
}

func replaceRelayMonitorCoverage(tx *gorm.DB, stationID uint, sourceHash string, groupID int64, kind int, start, end int64, collectedAt time.Time) error {
	var rows []relayMonitorCoverageRow
	if err := tx.Where("station_id = ? AND source_hash = ? AND group_id = ? AND kind = ?", stationID, sourceHash, groupID, kind).Order("start_ns ASC").Find(&rows).Error; err != nil {
		return err
	}
	segments, err := replaceRelayCoverageSegments(rows, start, end, collectedAt)
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		if err := tx.Where("id IN ?", coverageRowIDs(rows)).Delete(&relayMonitorCoverageRow{}).Error; err != nil {
			return err
		}
	}
	newRows := make([]relayMonitorCoverageRow, 0, len(segments))
	for _, seg := range segments {
		newRows = append(newRows, relayMonitorCoverageRow{StationID: stationID, SourceHash: sourceHash, GroupID: groupID, Kind: kind, Start: seg.start, End: seg.end, CollectedAt: seg.at, LatestCollectedAt: seg.latest})
	}
	if len(newRows) == 0 {
		return nil
	}
	return tx.CreateInBatches(&newRows, 500).Error
}

func coverageRowIDs(rows []relayMonitorCoverageRow) []uint {
	ids := make([]uint, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return ids
}

const relayMonitorFinalEventsCTE = `WITH scoped AS MATERIALIZED (
	SELECT id, group_id, kind, identity COLLATE "C" AS identity,
		request_hash COLLATE "C" AS request_hash, client_hash COLLATE "C" AS client_hash,
		created_at_ns, collected_at, success, first_token_ms, duration_ms,
		CASE WHEN kind = 0 AND success AND stream
			AND lower(trim(model)) NOT IN ('gpt-5.6-luna', 'gpt-6-luna')
			THEN input_tokens + cache_read_tokens + cache_creation_tokens ELSE 0 END AS cache_prompt_tokens,
		cache_read_tokens
	FROM relay_monitor_metric_facts
	WHERE station_id = ? AND source_hash = ? AND group_id IN ? AND created_at_ns >= ? AND created_at_ns < ?
), usage_ranked AS (
	SELECT scoped.*, row_number() OVER (
		PARTITION BY group_id, CASE
			WHEN client_hash <> '' THEN 'c:' || client_hash
			WHEN request_hash <> '' THEN 'r:' || request_hash
			ELSE 'i:' || identity END
		ORDER BY created_at_ns DESC, collected_at DESC, id DESC
	) AS duplicate_rank
	FROM scoped WHERE kind = 0
), usage_events AS (
	SELECT * FROM usage_ranked WHERE duplicate_rank = 1
), usage_request_hashes AS MATERIALIZED (
	SELECT DISTINCT group_id, request_hash FROM scoped WHERE kind = 0 AND request_hash <> ''
), usage_client_hashes AS MATERIALIZED (
	SELECT DISTINCT group_id, client_hash FROM scoped WHERE kind = 0 AND client_hash <> ''
), unmatched_errors AS (
	SELECT err.* FROM scoped AS err
	LEFT JOIN usage_request_hashes AS request_usage
		ON request_usage.group_id = err.group_id AND err.request_hash <> '' AND request_usage.request_hash = err.request_hash
	LEFT JOIN usage_client_hashes AS client_usage
		ON client_usage.group_id = err.group_id AND err.client_hash <> '' AND client_usage.client_hash = err.client_hash
	WHERE err.kind = 1 AND request_usage.group_id IS NULL AND client_usage.group_id IS NULL
), error_ranked AS (
	SELECT unmatched_errors.*, row_number() OVER (
		PARTITION BY group_id, COALESCE(NULLIF(client_hash, ''), NULLIF(request_hash, ''), identity)
		ORDER BY created_at_ns DESC, collected_at DESC, id DESC
	) AS duplicate_rank
	FROM unmatched_errors
), final_events AS MATERIALIZED (
	SELECT id, group_id, kind, identity, created_at_ns, collected_at,
		success, first_token_ms, duration_ms, cache_prompt_tokens, cache_read_tokens
	FROM usage_events
	UNION ALL
	SELECT id, group_id, kind, identity, created_at_ns, collected_at,
		success, first_token_ms, duration_ms, cache_prompt_tokens, cache_read_tokens
	FROM error_ranked WHERE duplicate_rank = 1
)`

// ReadMonitorCoverage reads only the bounded interval evidence used for planning.
// A slow display aggregate must not prevent collection from filling known gaps.
func (r *RelayStations) ReadMonitorCoverage(ctx context.Context, stationID uint, sourceHash string, groupIDs []int64, start, end int64) ([]RelayMonitorCoverage, error) {
	groups, err := validateRelayMonitorGroups(groupIDs)
	if err != nil || stationID == 0 || !validRelayMonitorHash(sourceHash, false) || validateRelayMonitorRange(start, end) != nil {
		return nil, errors.New("invalid relay monitor coverage range")
	}
	db := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	return readRelayMonitorCoverage(db, stationID, strings.ToLower(sourceHash), groups, start, end)
}

func readRelayMonitorCoverage(db *gorm.DB, stationID uint, sourceHash string, groups []int64, start, end int64) ([]RelayMonitorCoverage, error) {
	var rows []relayMonitorCoverageRow
	if err := db.Where("station_id = ? AND source_hash = ? AND group_id IN ? AND start_ns < ? AND end_ns > ?", stationID, sourceHash, groups, end, start).
		Order("group_id ASC, kind ASC, start_ns ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	coverage := make([]RelayMonitorCoverage, 0, len(rows))
	for _, row := range rows {
		coverage = append(coverage, RelayMonitorCoverage{GroupID: row.GroupID, Kind: row.Kind, Start: row.Start, End: row.End, CollectedAt: row.CollectedAt, LatestCollectedAt: relayCoverageLatest(row)})
	}
	return coverage, nil
}

// ReadMonitorStatistics returns one repeatable-read view of coverage, aggregate
// buckets and at most 60 recent rows per group. One SQL statement shares the
// canonical events between both projections; Go receives only bounded results.
func (r *RelayStations) ReadMonitorStatistics(ctx context.Context, stationID uint, sourceHash string, groupIDs []int64, start, end, bucketNS int64) (RelayMonitorStatistics, error) {
	groups, err := validateRelayMonitorGroups(groupIDs)
	if err != nil || stationID == 0 || !validRelayMonitorHash(sourceHash, false) || validateRelayMonitorRange(start, end) != nil || bucketNS <= 0 {
		return RelayMonitorStatistics{}, errors.New("invalid relay monitor read range")
	}
	span := end - start
	if span <= 0 || span/bucketNS > 768 || (span%bucketNS != 0 && span/bucketNS >= 768) {
		return RelayMonitorStatistics{}, errors.New("relay monitor read exceeds bucket limit")
	}
	sourceHash = strings.ToLower(sourceHash)
	db := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	var result RelayMonitorStatistics
	err = db.Transaction(func(tx *gorm.DB) error {
		coverage, err := readRelayMonitorCoverage(tx, stationID, sourceHash, groups, start, end)
		if err != nil {
			return err
		}
		result.Coverage = coverage

		projectionSQL := relayMonitorFinalEventsCTE + `, buckets AS (
		SELECT group_id, ((created_at_ns - ?) / ?)::integer AS bucket,
			COUNT(*)::bigint AS total,
			COUNT(*) FILTER (WHERE success)::bigint AS success_count,
			COUNT(*) FILTER (WHERE NOT success)::bigint AS failure_count,
			COALESCE(SUM(first_token_ms) FILTER (WHERE kind = 0 AND success), 0)::bigint AS first_token_sum,
			COUNT(first_token_ms) FILTER (WHERE kind = 0 AND success)::bigint AS first_token_count,
			COALESCE(SUM(duration_ms) FILTER (WHERE kind = 0 AND success), 0)::bigint AS duration_sum,
			COUNT(duration_ms) FILTER (WHERE kind = 0 AND success)::bigint AS duration_count,
			COUNT(*) FILTER (WHERE cache_prompt_tokens > 0)::bigint AS cache_sample_count,
			COALESCE(SUM(cache_prompt_tokens) FILTER (WHERE cache_prompt_tokens > 0), 0)::bigint AS cache_prompt_tokens,
			COALESCE(SUM(cache_read_tokens) FILTER (WHERE cache_prompt_tokens > 0), 0)::bigint AS cache_read_tokens
		FROM final_events
		GROUP BY group_id, bucket
		), recent_ranked AS (
			SELECT id, group_id, created_at_ns,
				row_number() OVER (PARTITION BY group_id ORDER BY created_at_ns DESC, collected_at DESC, identity ASC) AS recent_rank
			FROM final_events
		), recent AS (
			SELECT r.group_id, f.kind, r.created_at_ns, f.success, left(f.model, 256) AS model, f.stream,
				f.first_token_ms, f.duration_ms, left(f.failure_reason, 256) AS failure_reason, r.recent_rank
			FROM recent_ranked AS r JOIN relay_monitor_metric_facts AS f ON f.id = r.id
			WHERE r.recent_rank <= 60
		)
		SELECT COALESCE((SELECT json_agg(buckets ORDER BY group_id, bucket) FROM buckets), '[]'::json)::text AS buckets,
			COALESCE((SELECT json_agg(recent ORDER BY group_id, recent_rank) FROM recent), '[]'::json)::text AS recent`
		var projection struct {
			Buckets string
			Recent  string
		}
		if err := tx.Raw(projectionSQL, stationID, sourceHash, groups, start, end, start, bucketNS).Scan(&projection).Error; err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(projection.Buckets), &result.Buckets); err != nil {
			return err
		}
		var recent []relayMonitorRecentRow
		if err := json.Unmarshal([]byte(projection.Recent), &recent); err != nil {
			return err
		}
		result.Recent = make([]RelayMonitorMetricEvent, 0, len(recent))
		for _, row := range recent {
			result.Recent = append(result.Recent, RelayMonitorMetricEvent{
				GroupID: row.GroupID, Kind: row.Kind, CreatedAt: row.CreatedAtNS, Success: row.Success,
				Model: row.Model, Stream: row.Stream, FirstTokenMS: row.FirstTokenMS,
				DurationMS: row.DurationMS, FailureReason: row.FailureReason,
			})
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return RelayMonitorStatistics{}, err
	}
	return result, nil
}

// PruneMonitorStatistics removes expired/orphan rows in bounded batches. Coverage
// crossing the retention boundary is clipped, so deleted facts are never claimed.
func (r *RelayStations) PruneMonitorStatistics(ctx context.Context, now time.Time) error {
	if now.IsZero() {
		return errors.New("invalid relay monitor prune time")
	}
	cutoff := now.Add(-35 * 24 * time.Hour).UnixNano()
	db := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	return db.Transaction(func(tx *gorm.DB) error {
		// Exclude concurrent interval writers until facts and their coverage are pruned together.
		if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", relayMonitorStatisticsLockBase).Error; err != nil {
			return err
		}
		for {
			var ids []uint
			if err := tx.Model(&relayMonitorMetricFact{}).
				Where("created_at_ns < ? OR NOT EXISTS (SELECT 1 FROM relay_stations WHERE relay_stations.id = relay_monitor_metric_facts.station_id AND relay_stations.deleted_at IS NULL)", cutoff).
				Order("id ASC").Limit(1000).Pluck("id", &ids).Error; err != nil {
				return err
			}
			if len(ids) == 0 {
				break
			}
			if err := tx.Where("id IN ?", ids).Delete(&relayMonitorMetricFact{}).Error; err != nil {
				return err
			}
		}
		for {
			var ids []uint
			if err := tx.Model(&relayMonitorCoverageRow{}).
				Where("NOT EXISTS (SELECT 1 FROM relay_stations WHERE relay_stations.id = relay_monitor_coverage.station_id AND relay_stations.deleted_at IS NULL) OR end_ns <= ?", cutoff).
				Order("id ASC").Limit(1000).Pluck("id", &ids).Error; err != nil {
				return err
			}
			if len(ids) == 0 {
				break
			}
			if err := tx.Where("id IN ?", ids).Delete(&relayMonitorCoverageRow{}).Error; err != nil {
				return err
			}
		}
		for {
			var rows []relayMonitorCoverageRow
			if err := tx.Where("start_ns < ? AND end_ns > ?", cutoff, cutoff).
				Order("id ASC").Limit(1000).Find(&rows).Error; err != nil {
				return err
			}
			if len(rows) == 0 {
				break
			}
			for _, row := range rows {
				if err := tx.Model(&relayMonitorCoverageRow{}).Where("id = ? AND start_ns < ? AND end_ns > ?", row.ID, cutoff, cutoff).Update("start_ns", cutoff).Error; err != nil {
					return err
				}
			}
			if len(rows) < 1000 {
				break
			}
		}
		return nil
	})
}
