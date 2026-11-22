package api

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestAccessIPAndDomainNormalization(t *testing.T) {
	got, _, err := normalizeIPRules([]string{" 192.0.2.15 ", "192.0.2.135/24", "::ffff:192.0.2.15", "2001:DB8::7/48", "::ffff:198.51.100.1/120"})
	want := []string{"192.0.2.15", "192.0.2.0/24", "2001:db8::/48", "198.51.100.0/24"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("normalized IPs: %v %v", got, err)
	}
	for _, bad := range []string{"", "example.com", "192.0.2.1:443", "192.0.2.256", "2001:db8::/129", "fe80::1%eth0", "::ffff:192.0.2.0/80", "192.0.2.0/24\r\nother"} {
		if _, _, err := normalizeIPRules([]string{bad}); err == nil {
			t.Errorf("accepted IP %q", bad)
		}
	}
	if _, _, err := normalizeIPRules(make([]string, 201)); err == nil {
		t.Fatal("accepted excessive IP rules")
	}
	domains, err := normalizeDomainRules([]string{" Admin.Example.COM. ", "*.EXAMPLE.com", "admin.example.com", "127.0.0.1", "2001:DB8::1"})
	if err != nil || !reflect.DeepEqual(domains, []string{"admin.example.com", "*.example.com", "127.0.0.1", "2001:db8::1"}) {
		t.Fatalf("normalized domains: %v %v", domains, err)
	}
	for _, bad := range []string{"", "*", "*.com", "https://example.com", "example.com:443", "example.com/path", "user@example.com", "a..example.com", "-a.example.com", "example.com\nother", "*.192.0.2.1", "*.2001:db8::1", "例子.com"} {
		if _, err := normalizeDomainRules([]string{bad}); err == nil {
			t.Errorf("accepted domain %q", bad)
		}
	}
	if _, err := normalizeDomainRules(make([]string, 201)); err == nil {
		t.Fatal("accepted excessive domains")
	}
	for _, item := range []struct{ raw, want string }{{"ADMIN.Example.com.:8443", "admin.example.com"}, {"[2001:DB8::1]:443", "2001:db8::1"}, {"[::1]", "::1"}, {"::ffff:192.0.2.1", "192.0.2.1"}} {
		got, ok := requestDomain(item.raw)
		if !ok || got != item.want {
			t.Errorf("Host %q => %q %v", item.raw, got, ok)
		}
	}
	for _, bad := range []string{"", " example.com", "example.com:", "example.com:0", "example.com:65536", "example.com:http", "example.com/path", "example.com@other", "example.com\\other", "example.com\r\nX-Test:yes"} {
		if _, ok := requestDomain(bad); ok {
			t.Errorf("accepted Host %q", bad)
		}
	}
	if matchDomain("example.com", []string{"*.example.com"}) != "" || matchDomain("notexample.com", []string{"*.example.com"}) != "" || matchDomain("a.b.example.com", []string{"*.example.com"}) == "" {
		t.Fatal("wildcard scope is unsafe")
	}
}

func TestAccessPolicyBlacklistsTakePrecedenceAndScope(t *testing.T) {
	settings := defaultAccessSettings()
	settings.IPAllowlist = []string{"192.0.2.0/24", "2001:db8::/48"}
	settings.IPBlocklist = []string{"192.0.2.7", "2001:db8::7"}
	settings.DomainAllowlist = []string{"admin.example.com"}
	settings.DomainBlocklist = []string{"blocked.example.com", "*.evil.example"}
	cfg, err := compileAccessSettings(settings)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		ip, domain string
		admin      bool
		reason     string
	}{
		{"192.0.2.8", "admin.example.com", true, ""},
		{"::ffff:192.0.2.7", "admin.example.com", true, "ip_blocklist"},
		{"2001:db8::7", "admin.example.com", false, "ip_blocklist"},
		{"192.0.2.8", "blocked.example.com", false, "domain_blocklist"},
		{"192.0.2.8", "sub.evil.example", false, "domain_blocklist"},
		{"198.51.100.1", "admin.example.com", true, "ip_not_allowed"},
		{"192.0.2.8", "public.example.com", true, "domain_not_allowed"},
		{"198.51.100.1", "public.example.com", false, ""},
		{"unknown", "admin.example.com", true, "ip_not_allowed"},
		{"192.0.2.8", "", false, "invalid_host"},
	} {
		got := cfg.decide(test.ip, test.domain, test.admin)
		if got.Reason != test.reason {
			t.Errorf("%+v => %+v", test, got)
		}
	}
	settings.WhitelistScope = "all"
	cfg, _ = compileAccessSettings(settings)
	if cfg.decide("198.51.100.1", "public.example.com", false).Reason != "ip_not_allowed" {
		t.Fatal("all-scope did not protect public resources")
	}
	settings.BlockingEnabled = false
	cfg, _ = compileAccessSettings(settings)
	if cfg.decide("192.0.2.7", "blocked.example.com", true).Reason != "" {
		t.Fatal("disabled ACL still blocked")
	}
	for _, mutate := range []func(*AccessSettings){func(s *AccessSettings) { s.RetentionDays = 0 }, func(s *AccessSettings) { s.RetentionDays = 366 }, func(s *AccessSettings) { s.MaxRecords = 999 }, func(s *AccessSettings) { s.MaxRecords = 1000001 }, func(s *AccessSettings) { s.WhitelistScope = "public" }} {
		bad := defaultAccessSettings()
		mutate(&bad)
		if _, err := compileAccessSettings(bad); err == nil {
			t.Errorf("accepted invalid settings: %+v", bad)
		}
	}
}

func TestAccessPolicyPersistBeforePublishAndSelfLockProtection(t *testing.T) {
	store := &frameMemoryStore{}
	p := newAccessPolicy(store, nil)
	settings := defaultAccessSettings()
	settings.IPBlocklist = []string{"198.51.100.7"}
	if err := p.save(settings, "192.0.2.1", "admin.example.com"); err != nil {
		t.Fatal(err)
	}
	recovered := newAccessPolicy(store, nil)
	cfg, invalid := recovered.snapshot()
	if invalid || cfg.decide("198.51.100.7", "admin.example.com", true).Reason != "ip_blocklist" {
		t.Fatal("saved policy not durable")
	}
	copied := cloneAccessSettings(cfg.settings)
	copied.IPBlocklist[0] = "192.0.2.1"
	if cfg.decide("192.0.2.1", "admin.example.com", true).Reason != "" {
		t.Fatal("view mutated live settings")
	}
	for _, change := range []func(*AccessSettings){func(s *AccessSettings) { s.IPBlocklist = []string{"192.0.2.0/24"} }, func(s *AccessSettings) { s.IPAllowlist = []string{"198.51.100.7"} }, func(s *AccessSettings) { s.DomainBlocklist = []string{"*.example.com"} }, func(s *AccessSettings) { s.DomainAllowlist = []string{"other.example.com"} }} {
		bad := defaultAccessSettings()
		change(&bad)
		old := store.value
		if err := p.save(bad, "192.0.2.1", "admin.example.com"); err == nil || old != store.value {
			t.Fatal("self-lock policy persisted")
		}
	}
	store.err = errors.New("private database details")
	if err := p.save(defaultAccessSettings(), "192.0.2.1", "admin.example.com"); err == nil {
		t.Fatal("ignored persistence failure")
	}
	cfg, _ = p.snapshot()
	if cfg.decide("198.51.100.7", "admin.example.com", true).Reason != "ip_blocklist" {
		t.Fatal("failed save modified active policy")
	}
}

func TestAccessPolicyUnreadableValueFailsClosed(t *testing.T) {
	for _, raw := range []string{"broken", "null", "{}", `{"blocking_enabled":false}`, `{"retention_days":0}`} {
		p := newAccessPolicy(&frameMemoryStore{value: raw, found: true}, nil)
		_, invalid := p.snapshot()
		if !invalid {
			t.Errorf("policy %q failed open", raw)
		}
	}
	p := newAccessPolicy(&frameMemoryStore{err: errors.New("unavailable")}, nil)
	_, invalid := p.snapshot()
	if !invalid {
		t.Fatal("storage read failed open")
	}
	for _, store := range []frameSettingsStore{nil, &frameMemoryStore{}} {
		p := newAccessPolicy(store, nil)
		cfg, invalid := p.snapshot()
		if invalid || !cfg.settings.LoggingEnabled || cfg.settings.RecordPublic || cfg.decide("192.0.2.1", "admin.example.com", true).Reason != "" {
			t.Fatal("first-start defaults incorrect")
		}
	}
}

func TestAccessPolicyReadsDoNotWaitForDatabaseSave(t *testing.T) {
	raw, _ := json.Marshal(defaultAccessSettings())
	store := &blockingFrameStore{frameMemoryStore: frameMemoryStore{value: string(raw), found: true}, entered: make(chan struct{}), release: make(chan struct{})}
	p := newAccessPolicy(store, nil)
	settings := defaultAccessSettings()
	settings.IPBlocklist = []string{"198.51.100.1"}
	done := make(chan error, 1)
	go func() { done <- p.save(settings, "192.0.2.1", "admin.example.com") }()
	defer func() {
		close(store.release)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-store.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("save never reached storage")
	}
	read := make(chan accessDecision, 1)
	go func() { cfg, _ := p.snapshot(); read <- cfg.decide("198.51.100.1", "admin.example.com", true) }()
	select {
	case got := <-read:
		if got.Reason != "" {
			t.Fatal("uncommitted settings visible")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request blocked on policy write")
	}
}
