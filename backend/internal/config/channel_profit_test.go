package config

import "testing"

func TestLoadChannelProfitCooldownDefaultAndEnvironmentOverride(t *testing.T) {
	const key = "GATEWAYOPS_NOTIFICATIONS_CHANNELPROFITNEGATIVECOOLDOWNMINUTES"
	// Empty inherited/Compose values retain the configured 60-minute default.
	t.Setenv(key, "")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Notifications.ChannelProfitNegativeCooldownMinutes != 60 {
		t.Fatalf("default cooldown=%d", cfg.Notifications.ChannelProfitNegativeCooldownMinutes)
	}
	t.Setenv(key, "120")
	cfg, err = Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Notifications.ChannelProfitNegativeCooldownMinutes != 120 {
		t.Fatalf("environment override cooldown=%d", cfg.Notifications.ChannelProfitNegativeCooldownMinutes)
	}
}
