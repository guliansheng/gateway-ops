package relay

import "github.com/guliansheng/gateway-ops/internal/storage"

func (s *Service) channelMetricRates(channels []storage.Channel) (map[uint][]storage.RateSnapshot, error) {
	if s.rates == nil {
		return map[uint][]storage.RateSnapshot{}, nil
	}
	ids := make([]uint, 0, len(channels))
	for _, channel := range channels {
		ids = append(ids, channel.ID)
	}
	return s.rates.ListByChannels(ids)
}

func (s *Service) channelMetricSnapshots(stations []storage.RelayStation) (map[uint][]storage.RelayAccount, map[uint][]storage.RelayAccountCostOverride, error) {
	ids := make([]uint, 0, len(stations))
	for _, station := range stations {
		ids = append(ids, station.ID)
	}
	// Keep the existing error precedence while replacing 2*station-count
	// database round trips with two scoped reads.
	overrides, err := s.stations.ListCostOverridesForStations(ids)
	if err != nil {
		return nil, nil, err
	}
	accounts, err := s.stations.ListAccountsForStations(ids)
	return accounts, overrides, err
}
