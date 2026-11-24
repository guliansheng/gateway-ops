package notify

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

// These fixtures have no HTTP implementation: even successful sends stay local.
type profitNotificationStore struct {
	channels        []storage.NotificationChannel
	logs            []storage.NotificationLog
	listErr, logErr error
}

func (r *profitNotificationStore) ListEnabledChannels() ([]storage.NotificationChannel, error) {
	return r.channels, r.listErr
}
func (r *profitNotificationStore) AppendLog(log *storage.NotificationLog) error {
	r.logs = append(r.logs, *log)
	return r.logErr
}

type profitCooldownStore struct {
	mu       sync.Mutex
	now      time.Time
	last     map[string]time.Time
	calls    int
	err      error
	duration time.Duration
}

func (r *profitCooldownStore) TryClaimCooldown(id uint, event storage.NotificationEvent, duration time.Duration) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.duration = duration
	if r.err != nil {
		return false, r.err
	}
	key := fmt.Sprintf("%d/%s", id, event)
	if r.last == nil {
		r.last = map[string]time.Time{}
	}
	if last, ok := r.last[key]; ok && !last.Before(r.now.Add(-duration)) {
		return false, nil
	}
	r.last[key] = r.now
	return true, nil
}

type profitTestNotifier struct{ send func(Message) error }

func (n profitTestNotifier) Type() storage.NotificationChannelType {
	return storage.NotificationChannelType("profit_fixture")
}
func (n profitTestNotifier) Send(_ context.Context, msg Message) error { return n.send(msg) }
func profitTestCipher(t *testing.T) *crypto.Cipher {
	t.Helper()
	c, err := crypto.NewCipher("offline-profit-fixture")
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func registerProfitTestNotifier(t *testing.T, send func(Message) error) {
	t.Helper()
	kind := storage.NotificationChannelType("profit_fixture")
	Register(kind, func(string) (Notifier, error) { return profitTestNotifier{send: send}, nil })
	t.Cleanup(func() { mu.Lock(); delete(registry, kind); mu.Unlock() })
}
func profitNotifyChannel(id uint, subscriptions string) storage.NotificationChannel {
	return storage.NotificationChannel{ID: id, Name: "offline", Type: storage.NotificationChannelType("profit_fixture"), Enabled: true, Subscriptions: subscriptions}
}
func profitEvent(id uint, rangeName string) Message {
	return Message{Event: storage.EventChannelProfitNegative, ChannelID: id, Subject: "渠道负收益", Body: "profit=-1", Extra: map[string]any{"range": rangeName}}
}

func TestProfitDispatchSubscriptionsPersistentCooldownAndFanout(t *testing.T) {
	sends := 0
	registerProfitTestNotifier(t, func(Message) error { sends++; return nil })
	repo := &profitNotificationStore{channels: []storage.NotificationChannel{
		profitNotifyChannel(1, `[{"channel_id":7,"mode":"all"}]`),
		profitNotifyChannel(2, `[{"channel_id":8,"mode":"all"}]`),
		profitNotifyChannel(3, `[{"channel_id":7,"mode":"groups","groups":["ignored-for-profit"]}]`),
		profitNotifyChannel(4, ""),
	}}
	cooldown := &profitCooldownStore{now: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)}
	d := NewDispatcherWithCooldown(repo, profitTestCipher(t), nil, Policy{}, cooldown)
	if err := d.Dispatch(context.Background(), profitEvent(7, "today")); err != nil {
		t.Fatal(err)
	}
	if sends != 3 || len(repo.logs) != 3 || cooldown.calls != 1 || cooldown.duration != time.Hour {
		t.Fatalf("sends=%d logs=%d claims=%d duration=%v", sends, len(repo.logs), cooldown.calls, cooldown.duration)
	}
	for _, log := range repo.logs {
		if !log.Success || log.Event != storage.EventChannelProfitNegative || log.ErrorMessage != "" {
			t.Fatalf("log=%+v", log)
		}
	}
	// A new dispatcher has no process-local state. Range switches still use the
	// same durable upstream-channel/event key and cannot reset the cooldown.
	d = NewDispatcherWithCooldown(repo, profitTestCipher(t), nil, Policy{}, cooldown)
	if err := d.Dispatch(context.Background(), profitEvent(7, "30d")); err != nil {
		t.Fatal(err)
	}
	if sends != 3 || len(repo.logs) != 3 {
		t.Fatal("cooldown bypassed after restart/range switch")
	}
	cooldown.now = cooldown.now.Add(time.Hour + time.Second)
	if err := d.Dispatch(context.Background(), profitEvent(7, "all")); err != nil {
		t.Fatal(err)
	}
	if sends != 6 {
		t.Fatalf("cooldown did not expire: %d", sends)
	}
	if err := d.Dispatch(context.Background(), profitEvent(8, "today")); err != nil {
		t.Fatal(err)
	}
	if sends != 8 {
		t.Fatalf("different channel shares cooldown: %d", sends)
	}
}

func TestProfitDispatchNoMatchingSubscriptionDoesNotClaim(t *testing.T) {
	repo := &profitNotificationStore{channels: []storage.NotificationChannel{profitNotifyChannel(1, `[{"channel_id":9,"mode":"all"}]`)}}
	cooldown := &profitCooldownStore{}
	d := NewDispatcherWithCooldown(repo, nil, nil, Policy{}, cooldown)
	if err := d.Dispatch(context.Background(), profitEvent(7, "today")); err != nil {
		t.Fatal(err)
	}
	if cooldown.calls != 0 || len(repo.logs) != 0 {
		t.Fatal("unmatched subscription claimed cooldown or logged a send")
	}
}

func TestProfitDispatchFailClosedAndNeverLogsSendFailureAsSuccess(t *testing.T) {
	registerProfitTestNotifier(t, func(Message) error { return errors.New("fixture delivery failed") })
	for _, tc := range []struct {
		name                         string
		cooldownErr, listErr, logErr error
		wantLogs                     int
	}{
		{"cooldown storage failure", errors.New("cooldown offline"), nil, nil, 0},
		{"subscription storage failure", nil, errors.New("subscriptions offline"), nil, 0},
		{"delivery failure", nil, nil, nil, 1},
		{"delivery and audit failure", nil, nil, errors.New("audit offline"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &profitNotificationStore{channels: []storage.NotificationChannel{profitNotifyChannel(1, "")}, listErr: tc.listErr, logErr: tc.logErr}
			cooldown := &profitCooldownStore{err: tc.cooldownErr, now: time.Now()}
			d := NewDispatcherWithCooldown(repo, profitTestCipher(t), nil, Policy{SendMaxAttempts: 1}, cooldown)
			err := d.Dispatch(context.Background(), profitEvent(7, "today"))
			if err == nil || len(repo.logs) != tc.wantLogs {
				t.Fatalf("err=%v logs=%v", err, repo.logs)
			}
			for _, log := range repo.logs {
				if log.Success || !strings.Contains(log.ErrorMessage, "fixture delivery failed") {
					t.Fatalf("false success: %+v", log)
				}
			}
			if tc.logErr != nil && !strings.Contains(err.Error(), "audit offline") {
				t.Fatalf("audit error hidden: %v", err)
			}
		})
	}
}

func TestProfitDispatchAuditFailureIsReturnedAfterSuccessfulSend(t *testing.T) {
	registerProfitTestNotifier(t, func(Message) error { return nil })
	repo := &profitNotificationStore{channels: []storage.NotificationChannel{profitNotifyChannel(1, "")}, logErr: errors.New("audit offline")}
	d := NewDispatcherWithCooldown(repo, profitTestCipher(t), nil, Policy{}, &profitCooldownStore{now: time.Now()})
	if err := d.Dispatch(context.Background(), profitEvent(7, "today")); err == nil || !strings.Contains(err.Error(), "audit offline") {
		t.Fatalf("err=%v", err)
	}
}

func TestProfitDispatchConcurrentChecksUseAtomicClaim(t *testing.T) {
	// Both dispatchers share the durable claim boundary. Only one proceeds to
	// the local send function, even for simultaneous API/scheduler checks.
	var sends int
	var sendsMu sync.Mutex
	registerProfitTestNotifier(t, func(Message) error { sendsMu.Lock(); sends++; sendsMu.Unlock(); return nil })
	cooldown := &profitCooldownStore{now: time.Now()}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			repo := &profitNotificationStore{channels: []storage.NotificationChannel{profitNotifyChannel(1, "")}}
			d := NewDispatcherWithCooldown(repo, profitTestCipher(t), nil, Policy{}, cooldown)
			if err := d.Dispatch(context.Background(), profitEvent(7, "today")); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if sends != 1 {
		t.Fatalf("concurrent sends=%d", sends)
	}
}

func TestProfitNotificationLabel(t *testing.T) {
	if got := notificationTitle(Message{Event: storage.EventChannelProfitNegative, Subject: "渠道负收益"}); got != "📉 渠道负收益" {
		t.Fatalf("title=%q", got)
	}
}
