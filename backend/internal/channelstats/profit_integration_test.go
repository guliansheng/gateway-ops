package channelstats

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/notify"
	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

// The integration fixture exercises the actual service and dispatcher together;
// its notifier cannot perform HTTP, SMTP, or any other external IO.
type profitChainStore struct {
	logs    []storage.NotificationLog
	claimed map[uint]bool
}

func (s *profitChainStore) ListEnabledChannels() ([]storage.NotificationChannel, error) {
	return []storage.NotificationChannel{
		{ID: 1, Type: "channelstats_profit_chain_fixture", Subscriptions: `[{"channel_id":7,"mode":"all"}]`},
		{ID: 2, Type: "channelstats_profit_chain_fixture", Subscriptions: `[{"channel_id":8,"mode":"all"}]`},
	}, nil
}
func (s *profitChainStore) AppendLog(log *storage.NotificationLog) error {
	s.logs = append(s.logs, *log)
	return nil
}
func (s *profitChainStore) TryClaimCooldown(id uint, event storage.NotificationEvent, duration time.Duration) (bool, error) {
	if event != storage.EventChannelProfitNegative || duration != time.Hour {
		return false, errors.New("unexpected profit cooldown contract")
	}
	if s.claimed[id] {
		return false, nil
	}
	s.claimed[id] = true
	return true, nil
}

type profitChainNotifier struct{ send func(notify.Message) error }

func (n profitChainNotifier) Type() storage.NotificationChannelType {
	return "channelstats_profit_chain_fixture"
}
func (n profitChainNotifier) Send(_ context.Context, message notify.Message) error {
	return n.send(message)
}

func TestProfitAlertServiceDispatchAuditSubscriptionAndCooldownChain(t *testing.T) {
	store := &profitChainStore{claimed: map[uint]bool{}}
	var sent []notify.Message
	var sendErr error
	notify.Register("channelstats_profit_chain_fixture", func(string) (notify.Notifier, error) {
		return profitChainNotifier{send: func(message notify.Message) error { sent = append(sent, message); return sendErr }}, nil
	})
	cipher, err := crypto.NewCipher("profit-chain-offline-fixture")
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := notify.NewDispatcherWithCooldown(store, cipher, nil, notify.Policy{}, store)
	f := &fixture{channels: []storage.Channel{{ID: 7, MonitorEnabled: true, RechargeMultiplier: 0.1}}, consumption: map[uint]float64{7: 30}, usage: map[uint]relay.ChannelUsageTotal{7: {UserCharge: 2, MatchedAccountCount: 1, Complete: true}}}
	service := New(f, f, f, f, dispatcher, nil)
	for _, rangeName := range []string{"today", "7d"} {
		result, err := service.CheckProfitAlerts(context.Background(), rangeName)
		if err != nil || result.CheckedCount != 1 || result.NegativeCount != 1 || result.DispatchErrorCount != 0 {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	}
	if len(sent) != 1 || len(store.logs) != 1 || !store.logs[0].Success || sent[0].ChannelID != 7 || sent[0].Extra["consumption_amount"] != float64(3) {
		t.Fatalf("sent=%+v logs=%+v", sent, store.logs)
	}
	// Once the durable store permits another attempt, delivery failure reaches
	// both the API-facing count and the audit record; neither claims success.
	store.claimed[7] = false
	sendErr = errors.New("offline delivery fixture failure")
	result, err := service.CheckProfitAlerts(context.Background(), "30d")
	if err != nil || result.NegativeCount != 1 || result.DispatchErrorCount != 1 || len(store.logs) != 2 || store.logs[1].Success || store.logs[1].ErrorMessage == "" {
		t.Fatalf("result=%+v err=%v logs=%+v", result, err, store.logs)
	}
}
