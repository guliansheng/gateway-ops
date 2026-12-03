package relay

import (
	"sort"
	"time"
)

// latestMonitorItems selects a tiny recent window without copying and sorting
// every usage row. Equal timestamps keep input order, as a stable full sort did.
// A min-heap keeps the scan O(n log limit); only the retained items are sorted.
func latestMonitorItems[T any](items []T, limit int, timestamp func(T) time.Time) []T {
	if limit <= 0 || len(items) == 0 {
		return nil
	}
	limit = min(limit, len(items))
	indices := make([]int, 0, limit)
	older := func(left, right int) bool {
		a, b := timestamp(items[left]), timestamp(items[right])
		return a.Before(b) || (a.Equal(b) && left > right)
	}
	for index := range items {
		if len(indices) < limit {
			indices = append(indices, index)
			for child := len(indices) - 1; child > 0; {
				parent := (child - 1) / 2
				if !older(indices[child], indices[parent]) {
					break
				}
				indices[parent], indices[child] = indices[child], indices[parent]
				child = parent
			}
			continue
		}
		if !older(indices[0], index) {
			continue
		}
		indices[0] = index
		for parent := 0; ; {
			child := parent*2 + 1
			if child >= len(indices) {
				break
			}
			if right := child + 1; right < len(indices) && older(indices[right], indices[child]) {
				child++
			}
			if !older(indices[child], indices[parent]) {
				break
			}
			indices[parent], indices[child] = indices[child], indices[parent]
			parent = child
		}
	}
	sort.Slice(indices, func(left, right int) bool { return older(indices[right], indices[left]) })
	result := make([]T, len(indices))
	for index, source := range indices {
		result[index] = items[source]
	}
	return result
}
