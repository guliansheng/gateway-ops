package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These fixtures never open a socket. Each transport returns synthetic admin
// pages, including the out-of-order snapshots that OFFSET recovery must reject.
type monitorRecoveryTransport func(*http.Request) (*http.Response, error)

func (transport monitorRecoveryTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func monitorRecoveryResponse(request *http.Request, status int, data any) (*http.Response, error) {
	payload, err := json.Marshal(map[string]any{"code": 0, "data": data})
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewReader(payload)),
		Request:    request,
	}, nil
}

type monitorRecoveryCloseBody struct {
	io.ReadCloser
	onClose func()
	once    sync.Once
}

func (body *monitorRecoveryCloseBody) Close() error {
	err := body.ReadCloser.Close()
	body.once.Do(body.onClose)
	return err
}

func monitorRecoveryTrack(active, peak *atomic.Int32) func() {
	current := active.Add(1)
	for old := peak.Load(); current > old && !peak.CompareAndSwap(old, current); old = peak.Load() {
	}
	return func() { active.Add(-1) }
}

func monitorRecoveryWait(ctx context.Context, signal <-chan struct{}) error {
	select {
	case <-signal:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func monitorRecoveryErrorPage(now time.Time, number, total, first, count int) remoteRequestErrorPage {
	page := remoteRequestErrorPage{Page: number, PageSize: monitorWindowErrorPageSize, Total: int64(total), Pages: (total + monitorWindowErrorPageSize - 1) / monitorWindowErrorPageSize}
	for index := first; index < first+count; index++ {
		id := int64(index + 1)
		page.Items = append(page.Items, remoteRequestError{
			ID: id, GroupID: 6, RequestID: fmt.Sprintf("fixture-error-%d", id),
			CreatedAt:  now.Add(-time.Duration(id) * time.Millisecond).Format(time.RFC3339Nano),
			ErrorOwner: "provider", ErrorPhase: "upstream", StatusCode: 502, Message: "fixture upstream failure",
		})
	}
	return page
}

func monitorRecoveryCheckErrorQuery(t *testing.T, request *http.Request, since, now time.Time) {
	t.Helper()
	query := request.URL.Query()
	if request.URL.Path != "/api/v1/admin/ops/request-errors" ||
		query.Get("start_time") != since.Format(time.RFC3339Nano) || query.Get("end_time") != now.Format(time.RFC3339Nano) ||
		query.Get("start_date") != "" || query.Get("end_date") != "" ||
		query.Get("group_id") != "6" || query.Get("page_size") != strconv.Itoa(monitorWindowErrorPageSize) ||
		query.Get("sort_by") != "created_at" || query.Get("sort_order") != "desc" {
		t.Error("error pages changed the fixed interval or pagination contract")
	}
}

func TestMonitorPagesRecoveryErrorsKeepFixedTimeFiltersAndThreePageLookahead(t *testing.T) {
	now := time.Date(2026, 11, 30, 3, 0, 0, 123, time.UTC)
	since := now.Add(-90 * time.Minute)
	const total = 2500
	var active, peak, tailArrivals atomic.Int32
	var calls [6]atomic.Int32
	release := make(chan struct{})
	transport := monitorRecoveryTransport(func(request *http.Request) (*http.Response, error) {
		defer monitorRecoveryTrack(&active, &peak)()
		monitorRecoveryCheckErrorQuery(t, request, since, now)
		number, err := strconv.Atoi(request.URL.Query().Get("page"))
		if err != nil || number < 1 || number > 5 {
			return nil, fmt.Errorf("unexpected fixture error page %d", number)
		}
		calls[number].Add(1)
		if number >= 3 {
			// All three speculative pages must have started before any can finish.
			// A sequential implementation times out instead of passing by timing.
			if tailArrivals.Add(1) == monitorPageLookahead {
				close(release)
			}
			if err := monitorRecoveryWait(request.Context(), release); err != nil {
				return nil, err
			}
		}
		page := monitorRecoveryErrorPage(now, number, total, (number-1)*monitorWindowErrorPageSize, monitorWindowErrorPageSize)
		return monitorRecoveryResponse(request, http.StatusOK, page)
	})
	service := &Service{client: &http.Client{Transport: transport}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	events, err := service.fetchMonitorInterval(ctx, "https://fixture.invalid", "fixture-key", 6, monitorFetchErrors, since, now)
	if err != nil || len(events) != total || peak.Load() != monitorPageLookahead || active.Load() != 0 || len(service.monitorPageSlots) != 0 {
		t.Fatalf("fixed error interval/lookahead: events=%d peak=%d active=%d slots=%d err=%v", len(events), peak.Load(), active.Load(), len(service.monitorPageSlots), err)
	}
	for index, event := range events {
		if event.rowID != int64(index+1) {
			t.Fatalf("error lookahead lost/reordered row %d: %d", index+1, event.rowID)
		}
	}
	for number := 1; number <= 5; number++ {
		if calls[number].Load() != 1 {
			t.Fatalf("error page %d requested %d times", number, calls[number].Load())
		}
	}
}

func TestMonitorPagesRecoveryQuotaDiscardsCompletedAndInFlightSpeculativePages(t *testing.T) {
	now := time.Date(2026, 11, 30, 3, 0, 0, 123, time.UTC)
	since := now.Add(-90 * time.Minute)
	const oldTotal, inserted = 2500, 100
	var active, peak atomic.Int32
	var calls [7]atomic.Int32
	capturedFourth := make(chan struct{})
	startedFifth := make(chan struct{})
	canceledFifth := make(chan struct{})
	transport := monitorRecoveryTransport(func(request *http.Request) (*http.Response, error) {
		defer monitorRecoveryTrack(&active, &peak)()
		monitorRecoveryCheckErrorQuery(t, request, since, now)
		number, err := strconv.Atoi(request.URL.Query().Get("page"))
		if err != nil || number < 1 || number > 6 {
			return nil, fmt.Errorf("unexpected fixture recovery page %d", number)
		}
		attempt := calls[number].Add(1)
		if number == 3 && attempt == 1 {
			// Ensure page four is already decoded and page five is still in flight
			// when this page establishes the shared source cooldown.
			if err := monitorRecoveryWait(request.Context(), capturedFourth); err != nil {
				return nil, err
			}
			if err := monitorRecoveryWait(request.Context(), startedFifth); err != nil {
				return nil, err
			}
			response, err := monitorRecoveryResponse(request, http.StatusTooManyRequests, nil)
			if err == nil {
				response.Header.Set("Retry-After", "1")
			}
			return response, err
		}
		if number == 5 && attempt == 1 {
			close(startedFifth)
			<-request.Context().Done()
			close(canceledFifth)
			return nil, request.Context().Err()
		}
		if number == 4 && attempt == 1 {
			page := monitorRecoveryErrorPage(now, number, oldTotal, (number-1)*monitorWindowErrorPageSize, monitorWindowErrorPageSize)
			response, err := monitorRecoveryResponse(request, http.StatusOK, page)
			if err == nil {
				response.Body = &monitorRecoveryCloseBody{ReadCloser: response.Body, onClose: func() { close(capturedFourth) }}
			}
			return response, err
		}
		if number >= 4 {
			select {
			case <-canceledFifth:
			default:
				t.Error("resumed interval started a new OFFSET before canceling/joining old speculative work")
			}
		}
		total, first := oldTotal, (number-1)*monitorWindowErrorPageSize
		if number >= 3 {
			// A synthetic late insertion shifts the new OFFSET backwards by 100.
			// Already consumed pages stay valid. Old page four would silently omit
			// old IDs 1401..1500 despite valid descending timestamps and totals.
			total += inserted
			first -= inserted
		}
		count := min(monitorWindowErrorPageSize, oldTotal-first)
		page := monitorRecoveryErrorPage(now, number, total, first, count)
		return monitorRecoveryResponse(request, http.StatusOK, page)
	})
	service := &Service{client: &http.Client{Transport: transport}}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	started := time.Now()
	events, err := service.fetchMonitorInterval(ctx, "https://fixture.invalid", "fixture-key", 6, monitorFetchErrors, since, now)
	if err != nil || len(events) != oldTotal || time.Since(started) < time.Second || active.Load() != 0 || len(service.monitorPageSlots) != 0 {
		t.Fatalf("quota recovery: events=%d active=%d slots=%d elapsed=%v err=%v", len(events), active.Load(), len(service.monitorPageSlots), time.Since(started), err)
	}
	for index, event := range events {
		if event.rowID != int64(index+1) {
			t.Fatalf("resumed OFFSET lost old row %d: %d", index+1, event.rowID)
		}
	}
	for number, want := range map[int]int32{1: 1, 2: 1, 3: 2, 4: 2, 5: 2, 6: 1} {
		if calls[number].Load() != want {
			t.Fatalf("resumed page %d: requests=%d want=%d", number, calls[number].Load(), want)
		}
	}
	select {
	case <-canceledFifth:
	default:
		t.Fatal("in-flight speculative page was not canceled and joined")
	}
}

func TestMonitorPagesRecoveryUsagePostCutoffInsertionNeverReadsLaterOffsetEarly(t *testing.T) {
	now := time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC)
	since := now.Add(-90 * time.Minute)
	const oldTotal, inserted = 5500, 100
	oldRows := make([]remoteUsage, 0, oldTotal)
	for index := 0; index < oldTotal; index++ {
		id := int64(index + 1)
		oldRows = append(oldRows, remoteUsage{ID: id, GroupID: 6, RequestID: fmt.Sprintf("fixture-usage-%d", id), CreatedAt: now.Add(-time.Duration(id) * time.Millisecond).Format(time.RFC3339Nano)})
	}
	newRows := make([]remoteUsage, 0, oldTotal+inserted)
	for index := 0; index < inserted; index++ {
		id := int64(oldTotal + index + 1)
		newRows = append(newRows, remoteUsage{ID: id, GroupID: 6, RequestID: fmt.Sprintf("fixture-after-cutoff-%d", id), CreatedAt: now.Add(time.Duration(inserted-index) * time.Millisecond).Format(time.RFC3339Nano)})
	}
	newRows = append(newRows, oldRows...)
	var active, peak atomic.Int32
	var calls [7]atomic.Int32
	var changed, thirdConsumed, early atomic.Bool
	earlyRequest := make(chan struct{}, 1)
	transport := monitorRecoveryTransport(func(request *http.Request) (*http.Response, error) {
		defer monitorRecoveryTrack(&active, &peak)()
		query := request.URL.Query()
		if request.URL.Path != "/api/v1/admin/usage" || query.Get("timezone") != "UTC" ||
			query.Get("start_date") != since.Format("2006-01-02") || query.Get("end_date") != now.Format("2006-01-02") ||
			query.Get("start_time") != "" || query.Get("end_time") != "" || query.Get("page_size") != strconv.Itoa(monitorWindowPageSize) {
			t.Error("usage pages changed the UTC date-filter contract")
		}
		number, err := strconv.Atoi(query.Get("page"))
		if err != nil || number < 1 || number > 6 {
			return nil, fmt.Errorf("unexpected fixture usage page %d", number)
		}
		calls[number].Add(1)
		if number > 3 && !thirdConsumed.Load() {
			early.Store(true)
			select {
			case earlyRequest <- struct{}{}:
			default:
			}
		}
		if number == 3 {
			// Allow a buggy three-page lookahead to expose its old page-four
			// snapshot. Sequential readers merely wait for this bounded gate.
			timer := time.NewTimer(100 * time.Millisecond)
			select {
			case <-earlyRequest:
			case <-timer.C:
			case <-request.Context().Done():
				timer.Stop()
				return nil, request.Context().Err()
			}
			timer.Stop()
			changed.Store(true)
		}
		rows := oldRows
		if changed.Load() {
			rows = newRows
		}
		first := (number - 1) * monitorWindowPageSize
		last := min(number*monitorWindowPageSize, len(rows))
		page := remoteUsagePage{Items: rows[first:last], Page: number, PageSize: monitorWindowPageSize, Total: len(rows), Pages: (len(rows) + monitorWindowPageSize - 1) / monitorWindowPageSize}
		response, err := monitorRecoveryResponse(request, http.StatusOK, page)
		if err == nil && number == 3 {
			response.Body = &monitorRecoveryCloseBody{ReadCloser: response.Body, onClose: func() { thirdConsumed.Store(true) }}
		}
		return response, err
	})
	service := &Service{client: &http.Client{Transport: transport}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	events, err := service.fetchMonitorInterval(ctx, "https://fixture.invalid", "fixture-key", 6, monitorFetchUsage, since, now)
	if err != nil || len(events) != oldTotal || early.Load() || peak.Load() != 1 || active.Load() != 0 || len(service.monitorPageSlots) != 0 {
		t.Fatalf("usage OFFSET insertion: events=%d early=%v peak=%d active=%d slots=%d err=%v", len(events), early.Load(), peak.Load(), active.Load(), len(service.monitorPageSlots), err)
	}
	for index, event := range events {
		if event.rowID != int64(index+1) || event.createdAt.After(now) {
			t.Fatalf("post-cutoff insertion lost/reordered old row %d: id=%d", index+1, event.rowID)
		}
	}
	for number := 1; number <= 6; number++ {
		if calls[number].Load() != 1 {
			t.Fatalf("usage page %d requested %d times", number, calls[number].Load())
		}
	}
}
