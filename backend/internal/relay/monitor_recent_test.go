package relay

import (
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"testing"
	"time"
)

func TestLatestMonitorItemsMatchesStableSort(t *testing.T) {
	type item struct {
		index int
		at    time.Time
	}
	random := rand.New(rand.NewSource(42))
	items := make([]item, 50_000)
	for index := range items {
		// Many tied timestamps exercise stable selection at the boundary.
		items[index] = item{index: index, at: time.Unix(int64(random.Intn(1000)), 0)}
	}
	original := append([]item(nil), items...)
	ordered := append([]item(nil), items...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].at.After(ordered[j].at) })
	for _, limit := range []int{0, 1, 20, 60, 250, len(items) + 1} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			got := latestMonitorItems(items, limit, func(value item) time.Time { return value.at })
			want := ordered[:min(limit, len(items))]
			if len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
				t.Fatalf("selection differs from stable sort at limit %d", limit)
			}
		})
	}
	if !reflect.DeepEqual(original, items) {
		t.Fatal("recent selection mutated shared events")
	}
	if got := latestMonitorItems([]item(nil), 60, func(value item) time.Time { return value.at }); len(got) != 0 {
		t.Fatal("empty input returned samples")
	}
}

func TestCacheRateUsesAllSampleWeightsRegardlessOfOrder(t *testing.T) {
	samples := make([]cacheRateSample, 60)
	for index := range samples {
		samples[index] = cacheRateSample{promptTokens: 300_000}
		if index < 20 {
			samples[index].readTokens = 300_000
		}
	}
	for pass := 0; pass < 2; pass++ {
		summary := summarizeCacheRateSamples(samples, true)
		if summary.ReadTokens != 6_000_000 || summary.PromptTokens != 18_000_000 || summary.Rate == nil || *summary.Rate != float64(1)/3 {
			t.Fatalf("whole-window cache sample weights changed: %+v", summary)
		}
		for left, right := 0, len(samples)-1; left < right; left, right = left+1, right-1 {
			samples[left], samples[right] = samples[right], samples[left]
		}
	}
}

func BenchmarkMonitorRecentSelection(b *testing.B) {
	random := rand.New(rand.NewSource(42))
	events := make([]monitorEvent, 50_000)
	for index := range events {
		events[index] = monitorEvent{rowID: int64(index), createdAt: time.Unix(int64(random.Intn(5400)), 0), success: true}
	}
	b.Run("stable_full_sort", func(b *testing.B) {
		b.ReportAllocs()
		for index := 0; index < b.N; index++ {
			ordered := append([]monitorEvent(nil), events...)
			sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].createdAt.After(ordered[j].createdAt) })
			if len(ordered[:groupMonitorLimit]) != groupMonitorLimit {
				b.Fatal("missing events")
			}
		}
	})
	b.Run("bounded_recent", func(b *testing.B) {
		b.ReportAllocs()
		for index := 0; index < b.N; index++ {
			if len(latestMonitorItems(events, groupMonitorLimit, func(event monitorEvent) time.Time { return event.createdAt })) != groupMonitorLimit {
				b.Fatal("missing events")
			}
		}
	})
}
