package storage

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestChannelSiteAliasHostNormalization(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
	}{
		{"bare domain", " Example.COM. ", "example.com"},
		{"HTTPS default port", "https://EXAMPLE.com.:443/api/v1?model=x#fragment", "example.com"},
		{"HTTP default port", "http://example.com:80/", "example.com"},
		{"nondefault port", "https://example.com:8443/v1", "example.com:8443"},
		{"HTTP nondefault port", "http://example.com:443/", "example.com:443"},
		{"bare explicit 443 is retained", "example.com:443", "example.com:443"},
		{"bare explicit 80 is retained", "example.com:80", "example.com:80"},
		{"zero padded port", "https://example.com:08443", "example.com:8443"},
		{"Unicode domain", "https://BÜCHER.de./v1", "xn--bcher-kva.de"},
		{"punycode domain", "xn--bcher-kva.de", "xn--bcher-kva.de"},
		{"IPv4", "https://127.0.0.1:443/v1", "127.0.0.1"},
		{"IPv6", "https://[::1]:443/v1", "[::1]"},
		{"IPv6 nondefault port", "https://[::1]:8443/v1", "[::1]:8443"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ChannelSiteHost(tc.raw)
			if err != nil || got != tc.want {
				t.Fatalf("ChannelSiteHost(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
			}
		})
	}
	for _, raw := range []string{
		"", " ", "*.example.com", "https://user:password@example.com", "https://user@example.com",
		"https://example.com:0", "https://example.com:65536", "https://example.com:bad", "https://-bad.example.com",
		"https://bad-.example.com", "https://bad..example.com", "https://bad_name.example.com", "ftp://example.com",
		"https:///missing-host", "https://" + strings.Repeat("a", 64) + ".example.com", strings.Repeat("a", 513),
	} {
		t.Run("reject/"+raw, func(t *testing.T) {
			if got, err := ChannelSiteHost(raw); !errors.Is(err, ErrInvalidSiteAliases) {
				t.Fatalf("invalid host %q accepted as %q, err=%v", raw, got, err)
			}
		})
	}
}

func TestNormalizeChannelSiteAliasesCanonicalArray(t *testing.T) {
	input := []string{" HTTPS://API.Example.com.:443/ ", "api.example.com", "example.com", " ", "BÜCHER.de", "xn--bcher-kva.de", "api.example.com:8443", "http://api.example.com:80"}
	before := append([]string(nil), input...)
	got, err := NormalizeChannelSiteAliases("https://example.com/api", input)
	want := []string{"api.example.com", "api.example.com:8443", "xn--bcher-kva.de"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("canonical aliases = %#v, %v; want %#v", got, err, want)
	}
	if !reflect.DeepEqual(input, before) {
		t.Fatalf("normalization mutated caller input: before=%v after=%v", before, input)
	}
	for _, input := range [][]string{nil, {}, {" ", "https://example.com:443/"}} {
		got, err := NormalizeChannelSiteAliases("https://example.com", input)
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("empty aliases must be a non-nil JSON array: %#v, %v", got, err)
		}
	}
}

func TestNormalizeChannelSiteAliasesIsIdempotent(t *testing.T) {
	initial, err := NormalizeChannelSiteAliases("https://primary.example", []string{"http://api.example.com:443/", "https://api.example.com:80/", "api.example.com:8443", "BÜCHER.de"})
	if err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 3; pass++ {
		next, err := NormalizeChannelSiteAliases("https://primary.example", initial)
		if err != nil || !reflect.DeepEqual(next, initial) {
			t.Fatalf("normalization pass %d changed canonical aliases: before=%v after=%v err=%v", pass, initial, next, err)
		}
		initial = next
	}
}

func TestNormalizeChannelSiteAliasesRejectsBroadOrNonRootURLs(t *testing.T) {
	for _, raw := range []string{
		"*.example.com", ".example.com", "https://api.example.com/v1", "https://api.example.com/%2F",
		"https://api.example.com?key=x", "https://api.example.com?", "https://api.example.com/#frag",
		"https://user:pass@api.example.com", "https://user@api.example.com", "//api.example.com", "mailto:user@example.com",
	} {
		t.Run(raw, func(t *testing.T) {
			if got, err := NormalizeChannelSiteAliases("https://example.com", []string{raw}); !errors.Is(err, ErrInvalidSiteAliases) {
				t.Fatalf("unsafe alias %q accepted as %v, err=%v", raw, got, err)
			}
		})
	}
	aliases := make([]string, MaxChannelSiteAliases+1)
	for i := range aliases {
		aliases[i] = fmt.Sprintf("api%02d.example.com", i)
	}
	if _, err := NormalizeChannelSiteAliases("https://example.com", aliases[:MaxChannelSiteAliases]); err != nil {
		t.Fatalf("exact alias cap rejected: %v", err)
	}
	if _, err := NormalizeChannelSiteAliases("https://example.com", aliases); !errors.Is(err, ErrInvalidSiteAliases) {
		t.Fatalf("alias cap was not enforced: %v", err)
	}
}

func TestChannelSiteAliasOwnershipIsExactAndIncludesPausedChannels(t *testing.T) {
	channels := []Channel{
		{ID: 1, Name: "FlowNode", SiteURL: "https://flownode.eu.cc", SiteAliases: []string{"https://api.flownode.eu.cc:443/"}, MonitorEnabled: false},
		{ID: 2, Name: "Canvas", SiteURL: "https://canvas.flownode.eu.cc", SiteAliases: []string{"xn--bcher-kva.de"}, MonitorEnabled: true},
	}
	for _, tc := range []struct {
		name     string
		id       uint
		site     string
		aliases  []string
		conflict bool
	}{
		{"paused primary is owned", 3, "https://new.example", []string{"flownode.eu.cc"}, true},
		{"paused alias is owned", 3, "https://new.example", []string{"API.FLOWNODE.EU.CC."}, true},
		{"new primary cannot steal alias", 3, "https://api.flownode.eu.cc", nil, true},
		{"Unicode and punycode alias collide", 3, "https://new.example", []string{"bücher.de"}, true},
		{"own domains may be preserved", 1, channels[0].SiteURL, channels[0].SiteAliases, false},
		{"sibling is independent", 3, "https://new.example", []string{"other.flownode.eu.cc"}, false},
		{"lookalike suffix is independent", 3, "https://new.example", []string{"flownode.eu.cc.evil.test"}, false},
		{"nondefault port is independent", 3, "https://new.example", []string{"api.flownode.eu.cc:8443"}, false},
		{"legacy duplicate primaries remain ambiguous", 3, channels[0].SiteURL, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			aliases, err := NormalizeChannelSiteAliases(tc.site, tc.aliases)
			if err != nil {
				t.Fatal(err)
			}
			err = validateSiteAliasOwnership(channels, tc.id, tc.site, aliases)
			if errors.Is(err, ErrSiteAliasConflict) != tc.conflict || err != nil && !errors.Is(err, ErrSiteAliasConflict) {
				t.Fatalf("ownership error = %v; conflict=%v", err, tc.conflict)
			}
		})
	}
}

func TestSuggestedChannelSiteAliasesRequiresStrongAccountEvidence(t *testing.T) {
	flow := Channel{ID: 1, Name: "FlowNode", SiteURL: "https://flownode.eu.cc"}
	canvas := Channel{ID: 2, Name: "Canvas", SiteURL: "https://canvas.flownode.eu.cc"}
	xin := Channel{ID: 3, Name: "XinAI", SiteURL: "https://xinai.example.com"}
	other := Channel{ID: 4, Name: "Other", SiteURL: "https://other.example.net"}
	for _, tc := range []struct {
		name     string
		channels []Channel
		accounts []ChannelSiteAliasAccount
		want     map[uint][]string
	}{
		{"FlowNode existing root and child are not moved", []Channel{flow, canvas}, []ChannelSiteAliasAccount{
			{StationID: 1, ExternalID: 11, Name: "FlowNode", BaseURL: flow.SiteURL, LinkedChannelIDs: []uint{2}},
			{StationID: 1, ExternalID: 12, Name: "Canvas", BaseURL: canvas.SiteURL, LinkedChannelIDs: []uint{1}},
		}, map[uint][]string{}},
		{"FlowNode shared root cannot imply a unique owner", []Channel{flow, canvas}, []ChannelSiteAliasAccount{
			{StationID: 1, ExternalID: 11, Name: "FlowNode (#11)", BaseURL: "https://api.flownode.eu.cc/v1"},
		}, map[uint][]string{}},
		{"explicit FlowNode and Canvas owners disambiguate new endpoints", []Channel{flow, canvas}, []ChannelSiteAliasAccount{
			{StationID: 1, ExternalID: 11, BaseURL: "https://api.flownode.eu.cc/v1", LinkedChannelIDs: []uint{1}},
			{StationID: 1, ExternalID: 12, BaseURL: "https://api.canvas.flownode.eu.cc/v1", LinkedChannelIDs: []uint{2}},
		}, map[uint][]string{1: {"api.flownode.eu.cc"}, 2: {"api.canvas.flownode.eu.cc"}}},
		{"XinAI exact annotated normalized name and root", []Channel{xin, other}, []ChannelSiteAliasAccount{
			{StationID: 1, ExternalID: 11, Name: " XIN-AI（账号 #11） ", BaseURL: "https://API.XINAI.EXAMPLE.COM.:443/v1"},
			{StationID: 2, ExternalID: 12, Name: "XinAI [secondary]", BaseURL: "https://api.xinai.example.com/v2"},
		}, map[uint][]string{3: {"api.xinai.example.com"}}},
		{"Chinese exact annotated name", []Channel{{ID: 3, Name: "新AI", SiteURL: xin.SiteURL}}, []ChannelSiteAliasAccount{
			{StationID: 1, ExternalID: 11, Name: "新 AI【账号 11】", BaseURL: "https://api.xinai.example.com"},
		}, map[uint][]string{3: {"api.xinai.example.com"}}},
		{"nameless or merely similar unlinked accounts cannot seed", []Channel{xin}, []ChannelSiteAliasAccount{
			{StationID: 1, ExternalID: 11, BaseURL: "https://nameless.xinai.example.com"},
			{StationID: 1, ExternalID: 12, Name: "XinAI Plus", BaseURL: "https://similar.xinai.example.com"},
			{StationID: 1, ExternalID: 13, Name: "Another", BaseURL: "https://other.xinai.example.com"},
		}, map[uint][]string{}},
		{"exact name cannot imply cross-root ownership", []Channel{xin}, []ChannelSiteAliasAccount{
			{StationID: 1, ExternalID: 11, Name: "XinAI", BaseURL: "https://api.example.net"},
		}, map[uint][]string{}},
		{"explicit binding permits cross-root owner without account name", []Channel{xin}, []ChannelSiteAliasAccount{
			{StationID: 1, ExternalID: 11, BaseURL: "https://api.example.net/v1", LinkedChannelIDs: []uint{3, 3}},
		}, map[uint][]string{3: {"api.example.net"}}},
		{"cross-station same host conflicting owners veto", []Channel{xin, other}, []ChannelSiteAliasAccount{
			{StationID: 1, ExternalID: 11, BaseURL: "https://shared.example.org/v1", LinkedChannelIDs: []uint{3}},
			{StationID: 2, ExternalID: 11, BaseURL: "https://SHARED.EXAMPLE.ORG.:443/v2", LinkedChannelIDs: []uint{4}},
		}, map[uint][]string{}},
		{"explicit contradiction vetoes inferred same-root owner", []Channel{xin, other}, []ChannelSiteAliasAccount{
			{StationID: 1, ExternalID: 11, Name: "XinAI", BaseURL: "https://api.xinai.example.com/v1"},
			{StationID: 2, ExternalID: 11, BaseURL: "https://api.xinai.example.com/v2", LinkedChannelIDs: []uint{4}},
		}, map[uint][]string{}},
		{"one account with conflicting bindings vetoes host", []Channel{xin, other}, []ChannelSiteAliasAccount{
			{StationID: 1, ExternalID: 11, BaseURL: "https://api.example.org", LinkedChannelIDs: []uint{3}},
			{StationID: 2, ExternalID: 12, BaseURL: "https://api.example.org", LinkedChannelIDs: []uint{3, 4}},
		}, map[uint][]string{}},
		{"missing explicit target vetoes inferred owner", []Channel{xin}, []ChannelSiteAliasAccount{
			{StationID: 1, ExternalID: 11, Name: "XinAI", BaseURL: "https://api.xinai.example.com"},
			{StationID: 2, ExternalID: 11, BaseURL: "https://api.xinai.example.com", LinkedChannelIDs: []uint{99}},
		}, map[uint][]string{}},
		{"invalid account host cannot seed", []Channel{xin}, []ChannelSiteAliasAccount{
			{StationID: 1, ExternalID: 11, Name: "XinAI", BaseURL: "https://user:pass@api.xinai.example.com", LinkedChannelIDs: []uint{3}},
		}, map[uint][]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SuggestedChannelSiteAliases(tc.channels, tc.accounts); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("suggestions = %#v; want %#v", got, tc.want)
			}
		})
	}
}

func TestSuggestedChannelSiteAliasesRespectsExistingAliasesAndDeterministicCap(t *testing.T) {
	channel := Channel{ID: 1, Name: "XinAI", SiteURL: "https://xinai.example.com", SiteAliases: []string{"existing.xinai.example.com"}}
	accounts := make([]ChannelSiteAliasAccount, 0, MaxChannelSiteAliases+10)
	for i := MaxChannelSiteAliases + 9; i >= 0; i-- {
		accounts = append(accounts, ChannelSiteAliasAccount{StationID: 1, ExternalID: int64(i + 1), Name: "XinAI (#fixture)", BaseURL: fmt.Sprintf("https://api%02d.xinai.example.com/v1", i)})
	}
	accounts = append(accounts, ChannelSiteAliasAccount{StationID: 2, ExternalID: 1, Name: "XinAI", BaseURL: "https://existing.xinai.example.com"})
	got := SuggestedChannelSiteAliases([]Channel{channel}, accounts)[channel.ID]
	want := make([]string, MaxChannelSiteAliases-1)
	for i := range want {
		want[i] = fmt.Sprintf("api%02d.xinai.example.com", i)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("bounded sorted suggestions = %v; want %v", got, want)
	}
	if _, err := NormalizeChannelSiteAliases(channel.SiteURL, append(append([]string(nil), channel.SiteAliases...), got...)); err != nil {
		t.Fatalf("bounded suggestions cannot be saved: %v", err)
	}
	if !reflect.DeepEqual(channel.SiteAliases, []string{"existing.xinai.example.com"}) {
		t.Fatal("suggestions mutated configured aliases")
	}
	for len(channel.SiteAliases) < MaxChannelSiteAliases {
		channel.SiteAliases = append(channel.SiteAliases, fmt.Sprintf("kept%02d.xinai.example.com", len(channel.SiteAliases)))
	}
	if got := SuggestedChannelSiteAliases([]Channel{channel}, accounts)[channel.ID]; len(got) != 0 {
		t.Fatalf("full channel exceeded alias cap: %v", got)
	}
}
