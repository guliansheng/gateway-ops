package storage

import (
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestChannelProfitCooldownUsesDurableAtomicChannelEventKey(t *testing.T) {
	before := time.Now()
	repo, _ := newDegradationSQL(t, degradationSQLStep{
		contains: "INSERT INTO notification_cooldowns",
		check: func(query string, args []driver.NamedValue) {
			for _, fragment := range []string{"ON CONFLICT (channel_id, event) DO UPDATE", "last_sent_at = EXCLUDED.last_sent_at", "WHERE notification_cooldowns.last_sent_at <"} {
				if !strings.Contains(query, fragment) {
					t.Errorf("cooldown SQL missing %q", fragment)
				}
			}
			if len(args) != 5 || args[0].Value != int64(7) || args[1].Value != "channel_profit_negative" {
				t.Fatalf("cooldown key args=%+v", args)
			}
			now, ok := args[2].Value.(time.Time)
			if !ok || now.Before(before) || now.After(time.Now()) {
				t.Fatalf("claim time=%v", args[2].Value)
			}
			threshold, ok := args[4].Value.(time.Time)
			if !ok || now.Sub(threshold) != time.Hour {
				t.Fatalf("cooldown threshold=%v", args[4].Value)
			}
		},
	})
	claimed, err := NewNotifications(repo.db).TryClaimCooldown(7, EventChannelProfitNegative, time.Hour)
	if err != nil || !claimed {
		t.Fatalf("claimed=%v err=%v", claimed, err)
	}
}

func TestChannelProfitCooldownStorageErrorDoesNotClaim(t *testing.T) {
	repo, _ := newDegradationSQL(t, degradationSQLStep{contains: "INSERT INTO notification_cooldowns", err: errors.New("offline database failure")})
	claimed, err := NewNotifications(repo.db).TryClaimCooldown(7, EventChannelProfitNegative, time.Hour)
	if claimed || err == nil {
		t.Fatalf("claimed=%v err=%v", claimed, err)
	}
}
