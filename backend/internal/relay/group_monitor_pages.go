package relay

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The fixed-cutoff errors endpoint can use a small lookahead, consumed and
// validated strictly in order. Usage remains sequential because live OFFSET
// positions can move. All groups/ranges share the service-wide HTTP cap.
const monitorPageLookahead = 3

type monitorWindowRow struct {
	id              int64
	groupID         int64
	requestID       string
	clientRequestID string
	stamp           string
}

type monitorIntervalPage struct {
	events                             []monitorEvent
	rows                               []monitorWindowRow
	total, pages, pageNumber, pageSize int
	resumed                            bool
}

type monitorIntervalPageResult struct {
	page monitorIntervalPage
	err  error
}

type monitorPendingPage struct {
	result <-chan monitorIntervalPageResult
	cancel context.CancelFunc
	done   <-chan struct{}
}

type monitorIntervalPages struct {
	ctx     context.Context
	cancel  context.CancelFunc
	service *Service
	baseURL string
	key     string
	path    string
	query   url.Values
	groupID int64
	kind    monitorFetchKind
	pending map[int]monitorPendingPage
	workers sync.WaitGroup
}

func newMonitorIntervalPages(ctx context.Context, service *Service, baseURL, key, path string, query url.Values, groupID int64, kind monitorFetchKind) *monitorIntervalPages {
	loadCtx, cancel := context.WithCancel(ctx)
	return &monitorIntervalPages{ctx: loadCtx, cancel: cancel, service: service, baseURL: baseURL, key: key, path: path, query: query, groupID: groupID, kind: kind, pending: make(map[int]monitorPendingPage)}
}

func (p *monitorIntervalPages) start(pageNumber int) {
	if pageNumber > monitorWindowPageLimit(p.ctx) || p.ctx.Err() != nil {
		return
	}
	if _, exists := p.pending[pageNumber]; exists {
		return
	}
	result := make(chan monitorIntervalPageResult, 1)
	done := make(chan struct{})
	pageCtx, cancel := context.WithCancel(p.ctx)
	p.pending[pageNumber] = monitorPendingPage{result: result, cancel: cancel, done: done}
	p.workers.Add(1)
	go func() {
		defer p.workers.Done()
		defer close(done)
		defer cancel()
		query := make(url.Values, len(p.query)+1)
		for key, values := range p.query {
			query[key] = append([]string(nil), values...)
		}
		query.Set("page", strconv.Itoa(pageNumber))
		endpoint := strings.TrimRight(p.baseURL, "/") + p.path + "?" + query.Encode()
		page, err := p.load(pageCtx, endpoint)
		result <- monitorIntervalPageResult{page: page, err: err}
	}()
}

func (p *monitorIntervalPages) next(pageNumber int) (monitorIntervalPage, error) {
	if err := p.ctx.Err(); err != nil {
		return monitorIntervalPage{}, err
	}
	p.start(pageNumber)
	pending := p.pending[pageNumber]
	select {
	case result := <-pending.result:
		pending.cancel()
		<-pending.done
		delete(p.pending, pageNumber)
		if result.page.resumed {
			// OFFSET positions can move during a quota wait. Never consume
			// speculative pages captured before the current page resumed.
			p.discardPending()
		}
		return result.page, result.err
	case <-p.ctx.Done():
		return monitorIntervalPage{}, p.ctx.Err()
	}
}

func (p *monitorIntervalPages) prefetch(pageNumber, count int) {
	for offset := 1; offset <= count; offset++ {
		p.start(pageNumber + offset)
	}
}

func (p *monitorIntervalPages) discardPending() {
	for _, pending := range p.pending {
		pending.cancel()
	}
	for number, pending := range p.pending {
		<-pending.done
		delete(p.pending, number)
	}
}

func (p *monitorIntervalPages) close() {
	p.cancel()
	p.workers.Wait()
}

func (p *monitorIntervalPages) load(ctx context.Context, endpoint string) (result monitorIntervalPage, resultErr error) {
	budget := monitorBudgetFor(ctx)
	var conversionStarted time.Time
	defer func() {
		if !conversionStarted.IsZero() {
			budget.addActive(conversionStarted)
		}
		if resultErr == nil {
			resultErr = budget.check()
		}
	}()
	if p.kind == monitorFetchUsage {
		var page monitorRemotePage[monitorRemoteUsage]
		if err := p.service.getMonitorPage(ctx, endpoint, p.key, &page); err != nil {
			return result, err
		}
		conversionStarted = time.Now()
		result.resumed = page.resumed
		result.total, result.pages, result.pageNumber, result.pageSize = page.Total, page.Pages, page.Page, page.PageSize
		result.rows = make([]monitorWindowRow, 0, len(page.Items.values))
		matching := make([]remoteUsage, 0, len(page.Items.values))
		for _, item := range page.Items.values {
			result.rows = append(result.rows, monitorWindowRow{item.ID, item.GroupID, item.RequestID, item.ClientRequestID, item.CreatedAt})
			if p.groupID == monitorAllGroups || item.GroupID == 0 || item.GroupID == p.groupID {
				matching = append(matching, item.usage())
			}
		}
		result.events = usageMonitorEvents(matching)
	} else {
		var page monitorRemotePage[remoteRequestError]
		if err := p.service.getMonitorPage(ctx, endpoint, p.key, &page); err != nil {
			return result, err
		}
		conversionStarted = time.Now()
		result.resumed = page.resumed
		result.total, result.pages, result.pageNumber, result.pageSize = int(page.Total), page.Pages, page.Page, page.PageSize
		result.rows = make([]monitorWindowRow, 0, len(page.Items.values))
		for _, item := range page.Items.values {
			result.rows = append(result.rows, monitorWindowRow{item.ID, item.GroupID, item.RequestID, item.ClientRequestID, item.CreatedAt})
		}
		result.events = errorMonitorEvents(page.Items.values, p.groupID)
	}
	// This is charged in the loader because the rows were actually fetched,
	// even if the page later becomes speculative and is discarded after a 429.
	if err := budget.claimRows(len(result.rows)); err != nil {
		return monitorIntervalPage{}, err
	}
	return result, nil
}
