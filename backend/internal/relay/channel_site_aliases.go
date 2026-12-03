package relay

import "github.com/guliansheng/gateway-ops/internal/storage"

// An alias is an explicitly configured complete host, not a suffix rule.
// Primary URLs retain their existing API path-boundary matching semantics;
// aliases identify domains and accept any API path on that exact host/port.
func channelMatchesAccountBaseURL(channel storage.Channel, accountBaseURL string) bool {
	if channelSiteMatchesAccountBaseURL(channel.SiteURL, accountBaseURL) {
		return true
	}
	accountHost, err := storage.ChannelSiteHost(accountBaseURL)
	if err != nil {
		return false
	}
	aliases, err := storage.NormalizeChannelSiteAliases(channel.SiteURL, channel.SiteAliases)
	if err != nil {
		return false
	}
	for _, alias := range aliases {
		if alias == accountHost {
			return true
		}
	}
	return false
}
