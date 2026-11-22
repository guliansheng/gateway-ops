package storage

import (
	"context"
	"os"
	"reflect"
	"testing"
	"time"

	"gorm.io/gorm"
)

func TestUserAutoDisableHistoryPostgresSnapshot(t *testing.T) {
	db := groupSettingsAcceptanceDB(t)
	// Create the pre-association schema and seed it before applying either
	// migration. All data is synthetic and scoped to this test's schema.
	if err := db.Exec(`CREATE TABLE relay_stations (
		id bigint PRIMARY KEY, user_risk_config_json text, deleted_at timestamptz
	)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TABLE relay_user_auto_disable_logs (
		id bigserial PRIMARY KEY, relay_station_id bigint NOT NULL, user_id bigint NOT NULL,
		email varchar(256) NOT NULL, username varchar(256), risk_score integer NOT NULL,
		threshold integer NOT NULL, reasons_json text NOT NULL,
		triggered_at timestamptz NOT NULL, created_at timestamptz
	)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO relay_stations (id, user_risk_config_json) VALUES (1, '{}'), (2, '{}')`).Error; err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 10, 18, 3, 0, 0, 123456000, time.UTC)
	seed := func(target *gorm.DB, id, station int) error {
		return target.Exec(`INSERT INTO relay_user_auto_disable_logs
			(id, relay_station_id, user_id, email, risk_score, threshold, reasons_json, triggered_at)
			VALUES (?, ?, ?, 'fixture@example.invalid', 81, 80, '[]', ?)`, id, station, id, at).Error
	}
	for _, id := range []int{1, 2, 3} {
		if err := seed(db, id, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := seed(db, 8, 2); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"0020_user_auto_disable_association_evidence.sql", "0021_registration_audit_source_verified.sql"} {
		sql, err := os.ReadFile("../../migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := db.Exec(string(sql)).Error; err != nil {
				t.Fatalf("migration %s: %v", name, err)
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	repo := NewRelayStations(db)
	replaced := false
	// The first history query in the preview counts the rows. Replace one
	// row from another connection before the preview issues its list query.
	if err := db.Callback().Query().After("gorm:query").Register("test:auto_disable_history_snapshot", func(tx *gorm.DB) {
		if replaced || tx.Statement.Table != "relay_user_auto_disable_logs" || tx.Error != nil {
			return
		}
		replaced = true
		var settings struct {
			Isolation string
			ReadOnly  string
		}
		if err := tx.Session(&gorm.Session{NewDB: true}).Raw(`SELECT
			current_setting('transaction_isolation') AS isolation,
			current_setting('transaction_read_only') AS read_only`).Scan(&settings).Error; err != nil {
			t.Fatal(err)
		}
		if settings.Isolation != "repeatable read" || settings.ReadOnly != "on" {
			t.Fatalf("unexpected preview transaction settings: %+v", settings)
		}
		if err := db.WithContext(ctx).Transaction(func(writer *gorm.DB) error {
			if err := writer.Exec(`DELETE FROM relay_user_auto_disable_logs WHERE id = 1`).Error; err != nil {
				return err
			}
			return seed(writer, 4, 1)
		}); err != nil {
			t.Fatal(err)
		}
	}); err != nil {
		t.Fatal(err)
	}

	ids := func(page RelayUserAutoDisableLogPage) []uint {
		result := make([]uint, 0, len(page.Items))
		for _, item := range page.Items {
			if item.AssociationEvidenceJSON != "{}" || item.ReasonsJSON != "[]" || item.RiskScore != 81 || item.Threshold != 80 {
				t.Fatalf("legacy record changed after migration: id=%d", item.ID)
			}
			result = append(result, item.ID)
		}
		return result
	}
	preview, config, err := repo.ReadUserAutoDisableHistory(ctx, 1, 1, "", true)
	if err != nil || !replaced || config != "{}" || preview.Total != 3 || preview.HasMore || !reflect.DeepEqual(ids(preview), []uint{3, 2, 1}) {
		t.Fatalf("preview did not preserve the original snapshot: ids=%v total=%d more=%v err=%v", ids(preview), preview.Total, preview.HasMore, err)
	}
	page, _, err := repo.ReadUserAutoDisableHistory(ctx, 1, 2, "", false)
	if err != nil || page.Total != 3 || !page.HasMore || page.NextCursor == "" || !reflect.DeepEqual(ids(page), []uint{4, 3}) {
		t.Fatalf("new request did not see the committed replacement: ids=%v total=%d err=%v", ids(page), page.Total, err)
	}
	continuation, _, err := repo.ReadUserAutoDisableHistory(ctx, 1, 2, page.NextCursor, false)
	if err != nil || continuation.HasMore || !reflect.DeepEqual(ids(continuation), []uint{2}) {
		t.Fatalf("same-time cursor skipped or duplicated a row: ids=%v err=%v", ids(continuation), err)
	}
}
