package relay

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

// The preview cannot prove current-user uniqueness from audit records. Verify
// it neither contacts the upstream nor claims users exist/are absent.
func TestUserRiskAssociationPreviewDoesNotEnumerateUsers(t *testing.T) {
	var calls atomic.Int32
	service, _ := userRiskWhitelistFixture(t, nil, func(r *http.Request) (int, string) {
		calls.Add(1)
		return http.StatusInternalServerError, "unexpected upstream request"
	})
	logs := []storage.RelayUserAutoDisableLog{
		{ID: 1, UserID: 7, Email: "one@example.com"},
		{ID: 2, UserID: 8, Email: "duplicate@example.com"},
		{ID: 3, UserID: 99, Email: "missing@example.com"},
	}
	got := service.PreviewRegistrationAssociations(context.Background(), 1, logs)
	for _, log := range logs {
		if match := got[log.ID]; match.Outcome != "not_checked" || match.Registration != nil {
			t.Fatalf("log %d falsely checked: %+v", log.ID, match)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("preview made %d upstream calls", calls.Load())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if match := service.PreviewRegistrationAssociations(ctx, 1, logs)[1]; match.Outcome != "timeout" || match.Registration != nil {
		t.Fatalf("cancelled preview falsely checked: %+v", match)
	}
}

func TestUserRiskHistoricalCacheRequiresMatchingIdentityAndTime(t *testing.T) {
	cipher, err := crypto.NewCipher("fixture-cipher-key")
	if err != nil {
		t.Fatal(err)
	}
	const key = "fixture-station-api-key"
	encrypted, err := cipher.Encrypt(key)
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := cipher.Encrypt("fixture-rotated-key")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	station := &storage.RelayStation{ID: 1, APIKeyCipher: encrypted}
	log := storage.RelayUserAutoDisableLog{ID: 9, UserID: 7, Email: " Person@Example.com ", TriggeredAt: at}
	row := storage.RelayRegistrationAuditEvidence{RelayStationID: 1, MatchedUserID: 7, AuditLogID: 11, Action: "auth.register", AuditCreatedAt: at.Add(-time.Minute), StatusCode: 201, ClientIP: "203.0.113.20", MatchStatus: "confirmed", EmailFingerprint: registrationAuditEmailFingerprint(1, key, "person@example.com"), ScanComplete: true, DetailFetchedAt: &at}
	service := &Service{cipher: cipher}

	cases := []struct {
		name   string
		change func(*storage.RelayStation, *storage.RelayUserAutoDisableLog, *storage.RelayRegistrationAuditEvidence)
		want   bool
	}{
		{"valid historical evidence but no current identity proof", func(*storage.RelayStation, *storage.RelayUserAutoDisableLog, *storage.RelayRegistrationAuditEvidence) {
		}, false},
		{"rotated key", func(s *storage.RelayStation, _ *storage.RelayUserAutoDisableLog, _ *storage.RelayRegistrationAuditEvidence) {
			s.APIKeyCipher = rotated
		}, false},
		{"empty key", func(s *storage.RelayStation, _ *storage.RelayUserAutoDisableLog, _ *storage.RelayRegistrationAuditEvidence) {
			s.APIKeyCipher = ""
		}, false},
		{"wrong historical email", func(_ *storage.RelayStation, l *storage.RelayUserAutoDisableLog, _ *storage.RelayRegistrationAuditEvidence) {
			l.Email = "other@example.com"
		}, false},
		{"empty historical email", func(_ *storage.RelayStation, l *storage.RelayUserAutoDisableLog, _ *storage.RelayRegistrationAuditEvidence) {
			l.Email = ""
		}, false},
		{"wrong user", func(_ *storage.RelayStation, l *storage.RelayUserAutoDisableLog, _ *storage.RelayRegistrationAuditEvidence) {
			l.UserID = 8
		}, false},
		{"wrong station", func(_ *storage.RelayStation, _ *storage.RelayUserAutoDisableLog, r *storage.RelayRegistrationAuditEvidence) {
			r.RelayStationID = 2
		}, false},
		{"audit after trigger", func(_ *storage.RelayStation, _ *storage.RelayUserAutoDisableLog, r *storage.RelayRegistrationAuditEvidence) {
			r.AuditCreatedAt = at.Add(time.Nanosecond)
		}, false},
		{"unknown audit time", func(_ *storage.RelayStation, _ *storage.RelayUserAutoDisableLog, r *storage.RelayRegistrationAuditEvidence) {
			r.AuditCreatedAt = time.Time{}
		}, false},
		{"unknown trigger", func(_ *storage.RelayStation, l *storage.RelayUserAutoDisableLog, _ *storage.RelayRegistrationAuditEvidence) {
			l.TriggeredAt = time.Time{}
		}, false},
		{"incomplete scan", func(_ *storage.RelayStation, _ *storage.RelayUserAutoDisableLog, r *storage.RelayRegistrationAuditEvidence) {
			r.ScanComplete = false
		}, false},
		{"unconfirmed", func(_ *storage.RelayStation, _ *storage.RelayUserAutoDisableLog, r *storage.RelayRegistrationAuditEvidence) {
			r.MatchStatus = "ambiguous"
		}, false},
		{"missing detail", func(_ *storage.RelayStation, _ *storage.RelayUserAutoDisableLog, r *storage.RelayRegistrationAuditEvidence) {
			r.DetailFetchedAt = nil
		}, false},
		{"wrong action", func(_ *storage.RelayStation, _ *storage.RelayUserAutoDisableLog, r *storage.RelayRegistrationAuditEvidence) {
			r.Action = "auth.login"
		}, false},
		{"unsuccessful", func(_ *storage.RelayStation, _ *storage.RelayUserAutoDisableLog, r *storage.RelayRegistrationAuditEvidence) {
			r.StatusCode = 400
		}, false},
		{"invalid ip", func(_ *storage.RelayStation, _ *storage.RelayUserAutoDisableLog, r *storage.RelayRegistrationAuditEvidence) {
			r.ClientIP = "127.0.0.1"
		}, false},
		{"missing audit ID", func(_ *storage.RelayStation, _ *storage.RelayUserAutoDisableLog, r *storage.RelayRegistrationAuditEvidence) {
			r.AuditLogID = 0
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, l, r := *station, log, row
			tc.change(&s, &l, &r)
			matches, _ := service.HistoricalRegistrationMatches(&s, []storage.RelayUserAutoDisableLog{l}, []storage.RelayRegistrationAuditEvidence{r})
			match := matches[l.ID]
			if (match != nil) != tc.want {
				t.Fatalf("unexpected match = %+v", match)
			}
			if match != nil && (match.IP != "203.0.113.20" || len(match.AuditLogIDs) != 1 || match.AuditLogIDs[0] != 11) {
				t.Fatalf("incorrect match: %+v", match)
			}
		})
	}
	conflict := row
	conflict.AuditLogID, conflict.ClientIP = 12, "203.0.113.21"
	if matches, _ := service.HistoricalRegistrationMatches(station, []storage.RelayUserAutoDisableLog{log}, []storage.RelayRegistrationAuditEvidence{row, conflict}); len(matches) != 0 {
		t.Fatalf("conflicting IP accepted: %+v", matches)
	}
	if matches, verified := (&Service{}).HistoricalRegistrationMatches(station, []storage.RelayUserAutoDisableLog{log}, []storage.RelayRegistrationAuditEvidence{row}); verified || len(matches) != 0 {
		t.Fatalf("missing cipher accepted: %+v", matches)
	}
}
