package relay

import (
	"context"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

type channelFinancialMetricInputs struct {
	stations   []storage.RelayStation
	candidates []storage.Channel
	rates      map[uint][]storage.RateSnapshot
	accounts   map[uint][]storage.RelayAccount
	overrides  map[uint][]storage.RelayAccountCostOverride
	history    map[uint][]storage.RelayAccountFinancialBinding
}

// Legacy read views use the same short local projection lock as the fresh
// collector. Endpoints and account attribution stay frozen through upstream I/O.
func (s *Service) readChannelFinancialMetricInputs(ctx context.Context, requested []storage.Channel, bindings bool) (channelFinancialMetricInputs, error) {
	s.accountFinancialMu.Lock()
	defer s.accountFinancialMu.Unlock()
	var input channelFinancialMetricInputs
	var err error
	input.stations, err = s.stations.List()
	if err != nil {
		return input, err
	}
	ids := make([]uint, 0, len(input.stations))
	for _, station := range input.stations {
		if err := s.checkAccountFinancialSource(station); err != nil {
			return input, err
		}
		ids = append(ids, station.ID)
	}
	if bindings {
		input.candidates, err = s.channelBindingCandidates(ctx, requested)
		if err != nil {
			return input, err
		}
		input.rates, err = s.channelMetricRates(input.candidates)
		if err != nil {
			return input, err
		}
		input.accounts, input.overrides, err = s.channelMetricSnapshots(input.stations)
	} else {
		input.accounts, err = s.stations.ListAccountsForStations(ids)
	}
	if err != nil {
		return input, err
	}
	input.history, err = s.stationFinancialHistory(ctx, ids)
	return input, err
}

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
