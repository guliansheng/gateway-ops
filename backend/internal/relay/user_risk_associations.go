package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

const userRiskAssociationLookupTimeout = 3 * time.Second

// UserAssociationEvidence is the record-level association snapshot. It is
// deliberately independent from UserRiskReason: an association remains
// useful even when its risk signal is below the scoring threshold or has a
// zero weight.
type UserAssociationEvidence struct {
	Version           int                         `json:"version"`
	Status            string                      `json:"status"` // complete | none | partial | unavailable | legacy
	Registration      *RegistrationIPEvidence     `json:"registration,omitempty"`
	ConcurrentUserIDs []int64                     `json:"concurrent_user_ids,omitempty"`
	Sources           []AssociationEvidenceSource `json:"sources,omitempty"`
}

type RegistrationIPEvidence struct {
	IP          string  `json:"ip"`
	AuditLogIDs []int64 `json:"audit_log_ids,omitempty"`
	MatchMethod string  `json:"match_method"`
}

type AssociationEvidenceSource struct {
	Kind          string  `json:"kind"`
	Status        string  `json:"status"`
	ReferenceIDs  []int64 `json:"reference_ids,omitempty"`
	WindowSeconds int     `json:"window_seconds,omitempty"`
}

func (e UserAssociationEvidence) hasConfirmedSource(kind string) bool {
	for _, source := range e.Sources {
		if source.Kind == kind && source.Status == "confirmed" {
			return true
		}
	}
	return false
}

func (e UserAssociationEvidence) hasConfirmedEvidence() bool {
	registrationConfirmed := e.Registration != nil && (e.Status == "legacy" || e.hasConfirmedSource("registration_audit") || e.hasConfirmedSource("legacy_snapshot"))
	concurrentConfirmed := len(e.ConcurrentUserIDs) > 0 && (e.Status == "legacy" || e.hasConfirmedSource("same_ip_concurrent"))
	return registrationConfirmed || concurrentConfirmed
}

func normalizeAssociationEvidence(e UserAssociationEvidence) UserAssociationEvidence {
	if e.Version == 0 {
		e.Version = 1
	}
	for i := range e.Sources {
		e.Sources[i].ReferenceIDs = uniquePositiveIDs(e.Sources[i].ReferenceIDs)
	}
	if e.Registration != nil {
		e.Registration.IP = userRiskAssociationIP(e.Registration.IP)
		if e.Registration.IP == "" {
			e.Registration = nil
		} else {
			e.Registration.AuditLogIDs = uniquePositiveIDs(e.Registration.AuditLogIDs)
			if e.Status != "legacy" && !e.hasConfirmedSource("registration_audit") {
				e.Registration = nil
			}
		}
	}
	if len(e.ConcurrentUserIDs) > 0 {
		e.ConcurrentUserIDs = userRiskRelatedIDs(0, e.ConcurrentUserIDs)
		if e.Status != "legacy" && !e.hasConfirmedSource("same_ip_concurrent") {
			e.ConcurrentUserIDs = nil
		}
	}
	if e.Status == "complete" || e.Status == "none" {
		for _, source := range e.Sources {
			if source.Status != "confirmed" {
				e.Status = "partial"
				break
			}
		}
	}
	if e.Status == "" || e.Status == "complete" && !e.hasConfirmedEvidence() {
		if e.hasConfirmedEvidence() {
			e.Status = "complete"
		} else {
			e.Status = "none"
		}
	}
	return e
}

func uniquePositiveIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	result := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id > 0 {
			result = append(result, id)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	unique := result[:0]
	for _, id := range result {
		if len(unique) == 0 || unique[len(unique)-1] != id {
			unique = append(unique, id)
		}
	}
	return unique
}

// validSavedAssociationEvidence checks the structural proof carried by a
// version-1 snapshot. It cannot authenticate historically forged database
// content; it only prevents broken, incomplete or contradictory projections
// from becoming new graph edges.
func validSavedAssociationEvidence(e UserAssociationEvidence) bool {
	switch e.Status {
	case "complete", "none", "partial", "unavailable":
	default:
		return false
	}
	if e.Status == "unavailable" && (e.Registration != nil || len(e.ConcurrentUserIDs) != 0) {
		return false
	}
	sameIDs := func(a, b []int64) bool {
		aa, bb := uniquePositiveIDs(a), uniquePositiveIDs(b)
		if len(aa) == 0 || len(aa) != len(a) || len(bb) != len(b) || len(aa) != len(bb) {
			return false
		}
		for i := range aa {
			if aa[i] != bb[i] {
				return false
			}
		}
		return true
	}
	registrationConfirmed, concurrentConfirmed := false, false
	for _, source := range e.Sources {
		// Version 1 has a closed source vocabulary. Unknown kinds or statuses
		// must not let a different, apparently confirmed source create an edge.
		switch source.Kind {
		case "registration_audit":
			switch source.Status {
			case "confirmed", "partial", "unavailable", "ambiguous", "missing_email", "source_conflict", "invalid_ip", "detail_unavailable", "incomplete_scan":
			default:
				return false
			}
		case "same_ip_concurrent":
			switch source.Status {
			case "confirmed", "partial", "unavailable":
			default:
				return false
			}
		default:
			return false
		}
		if source.Status != "confirmed" {
			continue
		}
		if e.Status == "none" || e.Status == "unavailable" {
			return false
		}
		switch source.Kind {
		case "registration_audit":
			if e.Registration == nil || userRiskAssociationIP(e.Registration.IP) == "" || e.Registration.MatchMethod != "registration_audit_email_exact" || !sameIDs(e.Registration.AuditLogIDs, source.ReferenceIDs) {
				return false
			}
			registrationConfirmed = true
		case "same_ip_concurrent":
			if source.WindowSeconds <= 0 || !sameIDs(e.ConcurrentUserIDs, source.ReferenceIDs) {
				return false
			}
			concurrentConfirmed = true
		default:
			return false
		}
	}
	if (e.Registration != nil && !registrationConfirmed) || (len(e.ConcurrentUserIDs) != 0 && !concurrentConfirmed) {
		return false
	}
	return true
}

// associationObjectFields examines decoded JSON keys before encoding/json can
// silently overwrite duplicates or accept a case-folded struct-field alias.
// EqualFold uses Unicode simple folding, matching encoding/json's field-name
// folding; exact canonical names remain valid, while unrecognized keys are
// ignored just as they are by the struct decoder. Duplicate unknown keys on a
// sensitive object are rejected as ambiguous too.
func associationObjectFields(raw []byte, known []string) (map[string]json.RawMessage, bool) {
	if !json.Valid(raw) {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, false
		}
		key, ok := token.(string)
		if !ok {
			return nil, false
		}
		if _, exists := fields[key]; exists {
			return nil, false
		}
		for _, canonical := range known {
			if key != canonical && strings.EqualFold(key, canonical) {
				return nil, false
			}
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return nil, false
		}
		fields[key] = value
	}
	end, err := decoder.Token()
	return fields, err == nil && end == json.Delim('}')
}

var associationRootFields = []string{"version", "status", "registration", "concurrent_user_ids", "sources"}
var associationRegistrationFields = []string{"ip", "audit_log_ids", "match_method"}
var associationSourceFields = []string{"kind", "status", "reference_ids", "window_seconds"}
var associationReasonFields = []string{"key", "label", "condition", "observed", "observed_value", "threshold", "base_score", "increment_score", "score", "calculation", "registration_ip", "related_user_ids"}

func associationArrayObjectsValid(raw json.RawMessage, known []string) bool {
	if string(bytes.TrimSpace(raw)) == "null" {
		return true
	}
	var objects []json.RawMessage
	if json.Unmarshal(raw, &objects) != nil {
		return false
	}
	for _, object := range objects {
		if _, ok := associationObjectFields(object, known); !ok {
			return false
		}
	}
	return true
}

func savedAssociationFieldsValid(fields map[string]json.RawMessage) bool {
	if raw, ok := fields["registration"]; ok && string(bytes.TrimSpace(raw)) != "null" {
		if _, valid := associationObjectFields(raw, associationRegistrationFields); !valid {
			return false
		}
	}
	if raw, ok := fields["sources"]; ok && !associationArrayObjectsValid(raw, associationSourceFields) {
		return false
	}
	return true
}

// ParseUserAssociationEvidence returns true for every nonempty new-format
// value, including damaged or unsupported values. Only genuinely empty old
// columns may be projected from legacy reasons; broken snapshots never fall
// back to reasons or create association edges.
func ParseUserAssociationEvidence(raw string, reasons []UserRiskReason) (UserAssociationEvidence, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" && trimmed != "null" {
		fields, valid := associationObjectFields([]byte(trimmed), associationRootFields)
		if !valid {
			return UserAssociationEvidence{Version: 1, Status: "unavailable"}, true
		}
		if len(fields) != 0 {
			var evidence UserAssociationEvidence
			if !savedAssociationFieldsValid(fields) || json.Unmarshal([]byte(trimmed), &evidence) != nil || evidence.Version != 1 || !validSavedAssociationEvidence(evidence) {
				return UserAssociationEvidence{Version: 1, Status: "unavailable"}, true
			}
			return normalizeAssociationEvidence(evidence), true
		}
	}

	// Legacy projection is intentionally narrow. Observed counts, scores,
	// timestamps and email shapes are not association evidence.
	legacy := UserAssociationEvidence{Version: 1, Status: "legacy"}
	if ip := UserRiskRegistrationIP(reasons); ip != "" {
		legacy.Registration = &RegistrationIPEvidence{IP: ip, MatchMethod: "legacy_snapshot"}
		legacy.Sources = append(legacy.Sources, AssociationEvidenceSource{Kind: "legacy_snapshot", Status: "confirmed"})
	}
	for _, reason := range reasons {
		if reason.Key != "same_ip_concurrent" || reason.Score <= 0 {
			continue
		}
		ids := userRiskRelatedIDs(0, reason.RelatedUserIDs)
		if len(ids) == 0 {
			continue
		}
		legacy.ConcurrentUserIDs = append(legacy.ConcurrentUserIDs, ids...)
		legacy.Sources = append(legacy.Sources, AssociationEvidenceSource{Kind: "same_ip_concurrent", Status: "confirmed", ReferenceIDs: ids})
	}
	legacy.ConcurrentUserIDs = uniquePositiveIDs(legacy.ConcurrentUserIDs)
	return normalizeAssociationEvidence(legacy), false
}

// UserAssociationEvidenceFromLog returns a read-only evidence projection.
func UserAssociationEvidenceFromLog(log storage.RelayUserAutoDisableLog) UserAssociationEvidence {
	evidence, _, _ := UserAutoDisableLogSnapshots(log)
	return evidence
}

// UserAutoDisableLogSnapshots projects the independent saved snapshots. The
// boolean reports whether the reasons could be read; a damaged reason payload
// cannot erase valid versioned evidence or be used for a legacy association.
func UserAutoDisableLogSnapshots(log storage.RelayUserAutoDisableLog) (UserAssociationEvidence, []UserRiskReason, bool) {
	raw := strings.TrimSpace(log.ReasonsJSON)
	reasons := []UserRiskReason{}
	reasonsValid := raw == "" || raw == "null" ||
		(associationArrayObjectsValid(json.RawMessage(raw), associationReasonFields) && json.Unmarshal([]byte(raw), &reasons) == nil)
	if !reasonsValid {
		reasons = []UserRiskReason{}
	}

	if evidence, versioned := ParseUserAssociationEvidence(log.AssociationEvidenceJSON, nil); versioned {
		return evidence, reasons, reasonsValid
	}
	if !reasonsValid {
		return UserAssociationEvidence{Version: 1, Status: "unavailable"}, reasons, false
	}
	evidence, _ := ParseUserAssociationEvidence(log.AssociationEvidenceJSON, reasons)
	return evidence, reasons, true
}

// userRiskAssociationIP applies the same valid, non-local address rules as
// riskUsageEvents. Malformed strings must never become association keys.
func userRiskAssociationIP(value string) string {
	ip, location := normalizeUsageIPAddress(value)
	if ip == "" || location != "" {
		return ""
	}
	return ip
}

// UserRiskAssociationIP exposes the strict association-IP validator to local
// history readers. Cached rows are generated by this package, but reads also
// validate persisted data so a malformed legacy row cannot become evidence.
func UserRiskAssociationIP(value string) string {
	return userRiskAssociationIP(value)
}

func userRiskRelatedIDs(userID int64, ids []int64) []int64 {
	if userID < 0 {
		return nil
	}
	result := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id > 0 && id != userID {
			result = append(result, id)
		}
	}
	return uniquePositiveIDs(result)
}

// UserRiskRegistrationIP reads only explicit registration-IP evidence from a
// positively scored reason. Counts, times and other reason keys are not proof.
func UserRiskRegistrationIP(reasons []UserRiskReason) string {
	for _, reason := range reasons {
		if reason.Key == "registration_ip" && reason.Score > 0 {
			if ip := userRiskAssociationIP(reason.RegistrationIP); ip != "" {
				return ip
			}
		}
	}
	return ""
}

// AssociationPreviewMatch is an in-memory result, never serialized directly:
// IP and email must not appear in the redacted preview response.
type AssociationPreviewMatch struct {
	Outcome      string
	Registration *RegistrationIPEvidence
}

// PreviewRegistrationAssociations never enumerates upstream users. Historical
// email and audits alone cannot establish current existence and uniqueness.
// Without a trustworthy local current-user projection the result is not_checked.
func (s *Service) PreviewRegistrationAssociations(ctx context.Context, stationID uint, logs []storage.RelayUserAutoDisableLog) map[uint]AssociationPreviewMatch {
	result := make(map[uint]AssociationPreviewMatch, len(logs))
	outcome := "not_checked"
	if ctx.Err() != nil {
		outcome = "timeout"
	}
	for _, log := range logs {
		result[log.ID] = AssociationPreviewMatch{Outcome: outcome}
	}
	return result
}

// HistoricalRegistrationMatches remains explicitly unavailable until a
// complete, fresh and trustworthy current-user projection can also be checked.
// Even a verified audit source and a matching historical fingerprint alone do
// not prove that the user still exists or that its email is unique today.
func (s *Service) HistoricalRegistrationMatches(_ *storage.RelayStation, _ []storage.RelayUserAutoDisableLog, _ []storage.RelayRegistrationAuditEvidence) (map[uint]*RegistrationIPEvidence, bool) {
	return map[uint]*RegistrationIPEvidence{}, false
}

// UserAutoDisableLogRegistrationIPs best-effort enriches only old logs without
// a versioned association snapshot or explicit legacy evidence. The returned
// map is read-time fallback data keyed by user ID, not a replacement for each
// log's own historical snapshot. Failure never blocks saved history, and this
// method performs no writes or usage lookups. Old concurrent relationships
// cannot be reconstructed here. Deprecated: this legacy helper does contact
// the upstream user list; history and preview must never call it.
func (s *Service) UserAutoDisableLogRegistrationIPs(ctx context.Context, stationID uint, logs []storage.RelayUserAutoDisableLog) (map[int64]string, bool) {
	result := make(map[int64]string)
	missing := make(map[int64]struct{})
	for _, log := range logs {
		evidence := UserAssociationEvidenceFromLog(log)
		if evidence.Status != "legacy" || evidence.Registration != nil {
			continue
		}
		missing[log.UserID] = struct{}{}
	}
	if len(missing) == 0 {
		return result, true
	}
	if ctx.Err() != nil || s == nil || s.stations == nil || s.cipher == nil || s.client == nil {
		return result, false
	}
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return result, false
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return result, false
	}
	lookupCtx, cancel := context.WithTimeout(ctx, userRiskAssociationLookupTimeout)
	defer cancel()
	users, err := s.fetchUsers(lookupCtx, station.BaseURL, apiKey, "")
	if err != nil || len(users) == 0 {
		return result, false
	}
	scan := s.registrationIPsScan(lookupCtx, station.BaseURL, apiKey, users)
	if !scan.AuditSnapshotComplete || lookupCtx.Err() != nil {
		return result, false
	}
	complete := scan.Complete
	for userID := range missing {
		info := scan.Info[userID]
		ip := userRiskAssociationIP(info.IP)
		if userID <= 0 || !info.ExactMatch || ip == "" {
			complete = false
			continue
		}
		result[userID] = ip
	}
	return result, complete
}
