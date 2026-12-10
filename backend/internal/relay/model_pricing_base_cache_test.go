package relay

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type pricingBaseCacheTransport struct {
	mu          sync.Mutex
	calls       map[string]int
	status      int
	invalid     bool
	block       <-chan struct{}
	started     chan struct{}
	bodyByModel map[string]string
}

func (t *pricingBaseCacheTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() == officialPricingCatalogURL {
		return pricingBaseCacheResponse(req, http.StatusOK, `{"gpt-image-1":{"mode":"image_generation","litellm_provider":"openai","input_cost_per_token":0.000001}}`), nil
	}
	if t.started != nil {
		select {
		case <-t.started:
		default:
			close(t.started)
		}
	}
	if t.block != nil {
		select {
		case <-t.block:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	model := req.URL.Query().Get("model")
	key := req.URL.Path + "|" + req.Header.Get("x-api-key") + "|" + model
	t.mu.Lock()
	if t.calls == nil {
		t.calls = make(map[string]int)
	}
	t.calls[key]++
	call := t.calls[key]
	status := t.status
	invalid := t.invalid
	body := t.bodyByModel[model]
	t.mu.Unlock()
	if status == 0 {
		status = http.StatusOK
	}
	if invalid {
		return pricingBaseCacheResponse(req, status, "invalid-json"), nil
	}
	if body == "" {
		body = fmt.Sprintf(`{"code":0,"data":{"found":true,"billing_mode":"token","mode":"chat","input_price":%d}}`, call)
	}
	return pricingBaseCacheResponse(req, status, body), nil
}

func pricingBaseCacheResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func newPricingBaseCacheService(transport *pricingBaseCacheTransport) *Service {
	return &Service{
		client:                 &http.Client{Transport: transport},
		adminReadInterval:      time.Nanosecond,
		publicPricingBaseCache: make(map[publicPricingBaseCacheKey]publicPricingBaseCacheEntry),
	}
}

func (t *pricingBaseCacheTransport) count(path, apiKey, model string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls[path+"|"+apiKey+"|"+model]
}

func setOfficialPricingForBaseCacheTest(t *testing.T, models map[string]remoteDefaultModelPricing) {
	t.Helper()
	officialPricingCatalog.Lock()
	oldModels, oldExpiry := officialPricingCatalog.models, officialPricingCatalog.expiresAt
	officialPricingCatalog.models = models
	officialPricingCatalog.expiresAt = time.Now().Add(time.Hour)
	officialPricingCatalog.Unlock()
	t.Cleanup(func() {
		officialPricingCatalog.Lock()
		officialPricingCatalog.models, officialPricingCatalog.expiresAt = oldModels, oldExpiry
		officialPricingCatalog.Unlock()
	})
}

func TestCachedDefaultModelPricingDetailedHitsAndForcedRefresh(t *testing.T) {
	transport := &pricingBaseCacheTransport{}
	service := newPricingBaseCacheService(transport)
	baseURL := "https://fixture.test/base/"

	first, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, "credential", []string{"alpha"})
	if failed["alpha"] != nil || first["alpha"].InputPrice == nil || *first["alpha"].InputPrice != 1 {
		t.Fatalf("first read = %#v, failures=%v", first, failed)
	}
	*first["alpha"].InputPrice = 99
	second, failed := service.cachedDefaultModelPricingDetailed(context.Background(), strings.TrimRight(baseURL, "/"), "credential", []string{"alpha"})
	if failed["alpha"] != nil || *second["alpha"].InputPrice != 1 {
		t.Fatalf("cache hit did not clone raw result: %#v, failures=%v", second, failed)
	}
	if got := transport.count("/base/api/v1/admin/channels/model-pricing", "credential", "alpha"); got != 1 {
		t.Fatalf("GET count after hit = %d, want 1", got)
	}

	freshCtx := context.WithValue(context.Background(), publicPricingBaseReuseKey{}, false)
	third, failed := service.cachedDefaultModelPricingDetailed(freshCtx, baseURL, "credential", []string{"alpha"})
	if failed["alpha"] != nil || *third["alpha"].InputPrice != 2 {
		t.Fatalf("forced read = %#v, failures=%v", third, failed)
	}
	fourth, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, "credential", []string{"alpha"})
	if failed["alpha"] != nil || *fourth["alpha"].InputPrice != 2 {
		t.Fatalf("forced read did not replace cache: %#v, failures=%v", fourth, failed)
	}
	if got := transport.count("/base/api/v1/admin/channels/model-pricing", "credential", "alpha"); got != 2 {
		t.Fatalf("GET count after forced refresh = %d, want 2", got)
	}
}

func TestCachedDefaultModelPricingDetailedUsesRawForFallbackAndPreservesZeroNil(t *testing.T) {
	setOfficialPricingForBaseCacheTest(t, map[string]remoteDefaultModelPricing{
		"fallback": {Found: true, InputPrice: floatPointer(9), Source: "official_catalog"},
	})
	transport := &pricingBaseCacheTransport{bodyByModel: map[string]string{
		"fallback": `{"code":0,"data":{"found":false,"mode":"chat"}}`,
		"zero":     `{"code":0,"data":{"found":true,"billing_mode":"token","input_price":0}}`,
	}}
	service := newPricingBaseCacheService(transport)
	baseURL := "https://fixture.test/raw"
	first, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, "credential", []string{"fallback"})
	if failed["fallback"] != nil || first["fallback"].InputPrice == nil || *first["fallback"].InputPrice != 9 {
		t.Fatalf("fallback first read = %#v, failures=%v", first, failed)
	}
	// Change the catalog after the GET. A derived fallback cached as raw would
	// incorrectly keep 9; a raw cache hit must now resolve the new catalog value.
	officialPricingCatalog.Lock()
	officialPricingCatalog.models["fallback"] = remoteDefaultModelPricing{Found: true, InputPrice: floatPointer(11), Source: "official_catalog"}
	officialPricingCatalog.Unlock()
	second, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, "credential", []string{"fallback"})
	if failed["fallback"] != nil || second["fallback"].InputPrice == nil || *second["fallback"].InputPrice != 11 {
		t.Fatalf("raw cache did not reapply fallback: %#v, failures=%v", second, failed)
	}
	if got := transport.count("/raw/api/v1/admin/channels/model-pricing", "credential", "fallback"); got != 1 {
		t.Fatalf("fallback cache GET count = %d, want 1", got)
	}

	zero, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, "credential", []string{"zero"})
	if failed["zero"] != nil || zero["zero"].InputPrice == nil || *zero["zero"].InputPrice != 0 || zero["zero"].OutputPrice != nil {
		t.Fatalf("nil versus explicit zero was not preserved: %#v, failures=%v", zero, failed)
	}
	*zero["zero"].InputPrice = 7
	hit, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, "credential", []string{"zero"})
	if failed["zero"] != nil || hit["zero"].InputPrice == nil || *hit["zero"].InputPrice != 0 || hit["zero"].OutputPrice != nil {
		t.Fatalf("zero cache clone changed: %#v, failures=%v", hit, failed)
	}
}

func TestCachedDefaultModelPricingDetailedKeyIsolation(t *testing.T) {
	setOfficialPricingForBaseCacheTest(t, map[string]remoteDefaultModelPricing{})
	transport := &pricingBaseCacheTransport{}
	service := newPricingBaseCacheService(transport)
	baseA := "https://fixture.test/root/a/"
	baseB := "https://fixture.test/root/b"
	for _, test := range []struct {
		base, key, model string
		images           bool
	}{
		{baseA, "key-a", "model", false},
		{baseB, "key-a", "model", false},
		{baseA, "key-b", "model", false},
		{baseA, "key-a", "model ", false},
		{baseA, "key-a", "model", true},
	} {
		if _, failed := service.cachedDefaultModelPricingDetailed(context.Background(), test.base, test.key, []string{test.model}, test.images); len(failed) != 0 {
			t.Fatalf("isolated read failed for %#v: %v", test, failed)
		}
	}
	if _, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseA, "key-a", []string{"model"}, false); len(failed) != 0 {
		t.Fatal(failed)
	}
	if got := transport.count("/root/a/api/v1/admin/channels/model-pricing", "key-a", "model"); got != 2 {
		t.Fatalf("same path/credential/model/image variants did not isolate correctly: %d", got)
	}
	for _, test := range []struct {
		path, key, model string
	}{
		{"/root/b/api/v1/admin/channels/model-pricing", "key-a", "model"},
		{"/root/a/api/v1/admin/channels/model-pricing", "key-b", "model"},
		{"/root/a/api/v1/admin/channels/model-pricing", "key-a", "model "},
	} {
		if got := transport.count(test.path, test.key, test.model); got != 1 {
			t.Fatalf("isolated key %#v count=%d, want 1", test, got)
		}
	}
}

func TestCachedDefaultModelPricingDetailedTTLStartsAtGETAndDoesNotRenewOnHit(t *testing.T) {
	transport := &pricingBaseCacheTransport{}
	service := newPricingBaseCacheService(transport)
	baseURL, apiKey, model := "https://fixture.test/ttl", "key", "model"
	if _, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, apiKey, []string{model}); len(failed) != 0 {
		t.Fatal(failed)
	}
	key := pricingBaseCacheKey(baseURL, apiKey, model, false)
	service.publicPricingBaseMu.Lock()
	entry := service.publicPricingBaseCache[key]
	oldCompletion := entry.completed
	service.publicPricingBaseMu.Unlock()
	if time.Since(oldCompletion) < 0 || time.Since(oldCompletion) > time.Second {
		t.Fatalf("completion timestamp not captured at GET completion: %v", oldCompletion)
	}
	if _, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, apiKey, []string{model}); len(failed) != 0 {
		t.Fatal(failed)
	}
	service.publicPricingBaseMu.Lock()
	if got := service.publicPricingBaseCache[key].completed; !got.Equal(oldCompletion) {
		service.publicPricingBaseMu.Unlock()
		t.Fatalf("cache hit renewed completion: old=%v new=%v", oldCompletion, got)
	}
	service.publicPricingBaseCache[key] = entry
	service.publicPricingBaseCache[key] = publicPricingBaseCacheEntry{pricing: entry.pricing, completed: time.Now().Add(-publicPricingBaseCacheTTL), bytes: entry.bytes}
	service.publicPricingBaseMu.Unlock()
	if _, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, apiKey, []string{model}); len(failed) != 0 {
		t.Fatal(failed)
	}
	if got := transport.count("/ttl/api/v1/admin/channels/model-pricing", apiKey, model); got != 2 {
		t.Fatalf("expired entry did not trigger GET: %d", got)
	}
}

func TestCachedDefaultModelPricingDetailedFailuresAndForcedFailureEviction(t *testing.T) {
	transport := &pricingBaseCacheTransport{}
	service := newPricingBaseCacheService(transport)
	baseURL, apiKey, model := "https://fixture.test/failure", "key", "model"
	transport.status = http.StatusInternalServerError
	if _, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, apiKey, []string{model}); failed[model] == nil {
		t.Fatal("HTTP failure was not returned")
	}
	transport.mu.Lock()
	transport.status = http.StatusOK
	transport.mu.Unlock()
	if _, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, apiKey, []string{model}); len(failed) != 0 {
		t.Fatal(failed)
	}
	if got := transport.count("/failure/api/v1/admin/channels/model-pricing", apiKey, model); got != 2 {
		t.Fatalf("failed GET was cached: %d", got)
	}

	transport.mu.Lock()
	transport.status = http.StatusTooManyRequests
	transport.mu.Unlock()
	if _, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, apiKey, []string{"rate"}); failed["rate"] == nil {
		t.Fatal("429 was not returned")
	}
	service.monitorSourceMu.Lock()
	service.monitorSourceCooldowns = nil
	service.monitorSourceMu.Unlock()
	transport.mu.Lock()
	transport.status = http.StatusOK
	transport.mu.Unlock()
	if _, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, apiKey, []string{"rate"}); len(failed) != 0 {
		t.Fatal(failed)
	}
	if got := transport.count("/failure/api/v1/admin/channels/model-pricing", apiKey, "rate"); got != 2 {
		t.Fatalf("429 result was cached: %d", got)
	}

	transport.mu.Lock()
	transport.invalid = true
	transport.mu.Unlock()
	if _, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, apiKey, []string{"invalid"}); failed["invalid"] == nil {
		t.Fatal("invalid JSON was not returned")
	}
	transport.mu.Lock()
	transport.invalid = false
	transport.mu.Unlock()
	if _, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, apiKey, []string{"invalid"}); len(failed) != 0 {
		t.Fatal(failed)
	}

	// Populate a valid old value, then force a failing refresh. The exact key
	// must be removed, so the next normal read performs a third GET.
	transport.mu.Lock()
	transport.status = http.StatusOK
	transport.mu.Unlock()
	if _, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, apiKey, []string{"evict"}); len(failed) != 0 {
		t.Fatal(failed)
	}
	transport.mu.Lock()
	transport.status = http.StatusInternalServerError
	transport.mu.Unlock()
	forceCtx := context.WithValue(context.Background(), publicPricingBaseReuseKey{}, false)
	if _, failed := service.cachedDefaultModelPricingDetailed(forceCtx, baseURL, apiKey, []string{"evict"}); failed["evict"] == nil {
		t.Fatal("forced failure was not returned")
	}
	transport.mu.Lock()
	transport.status = http.StatusOK
	transport.mu.Unlock()
	if _, failed := service.cachedDefaultModelPricingDetailed(context.Background(), baseURL, apiKey, []string{"evict"}); len(failed) != 0 {
		t.Fatal(failed)
	}
	if got := transport.count("/failure/api/v1/admin/channels/model-pricing", apiKey, "evict"); got != 3 {
		t.Fatalf("forced failure retained old cache entry: %d GETs, want 3", got)
	}
}

func TestCachedDefaultModelPricingDetailedCancellationIsNotCached(t *testing.T) {
	started := make(chan struct{})
	block := make(chan struct{})
	transport := &pricingBaseCacheTransport{started: started, block: block}
	service := newPricingBaseCacheService(transport)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_, failed := service.cachedDefaultModelPricingDetailed(ctx, "https://fixture.test/cancel", "key", []string{"model"})
		if failed["model"] == nil {
			t.Errorf("canceled read returned no error")
		}
		close(done)
	}()
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("canceled pricing read did not finish")
	}
	transport.mu.Lock()
	transport.block = nil
	transport.started = nil
	transport.mu.Unlock()
	if _, failed := service.cachedDefaultModelPricingDetailed(context.Background(), "https://fixture.test/cancel", "key", []string{"model"}); len(failed) != 0 {
		t.Fatal(failed)
	}
	if got := transport.count("/cancel/api/v1/admin/channels/model-pricing", "key", "model"); got != 1 {
		t.Fatalf("canceled read was cached or counted incorrectly: %d", got)
	}
}

func TestPublicPricingBaseCacheCapacityIsBounded(t *testing.T) {
	service := &Service{}
	now := time.Now()
	for i := 0; i < publicPricingBaseCacheEntries; i++ {
		service.storePublicPricingBase(pricingBaseCacheKey("https://fixture.test/cap", "key", fmt.Sprintf("model-%04d", i), false), remoteDefaultModelPricing{Found: true, InputPrice: floatPointer(float64(i))}, now.Add(time.Duration(i)*time.Nanosecond))
	}
	firstKey := pricingBaseCacheKey("https://fixture.test/cap", "key", "model-0000", false)
	if len(service.publicPricingBaseCache) != publicPricingBaseCacheEntries || service.publicPricingBaseBytes > publicPricingBaseCacheMaxSize {
		t.Fatalf("cache bounds exceeded: entries=%d bytes=%d", len(service.publicPricingBaseCache), service.publicPricingBaseBytes)
	}
	service.storePublicPricingBase(pricingBaseCacheKey("https://fixture.test/cap", "key", "model-overflow", false), remoteDefaultModelPricing{Found: true, InputPrice: floatPointer(1)}, now.Add(time.Duration(publicPricingBaseCacheEntries+1)*time.Nanosecond))
	if len(service.publicPricingBaseCache) != publicPricingBaseCacheEntries {
		t.Fatalf("cache entry bound changed after overflow: %d", len(service.publicPricingBaseCache))
	}
	if _, ok := service.publicPricingBaseCache[firstKey]; ok {
		t.Fatal("oldest entry was not evicted")
	}
	before := service.publicPricingBaseBytes
	hugeModel := strings.Repeat("x", publicPricingBaseCacheMaxSize)
	service.storePublicPricingBase(pricingBaseCacheKey("https://fixture.test/cap", "key", hugeModel, false), remoteDefaultModelPricing{Found: true, InputPrice: floatPointer(1)}, now.Add(time.Duration(publicPricingBaseCacheEntries+2)*time.Nanosecond))
	if service.publicPricingBaseBytes != before {
		t.Fatal("oversized entry changed bounded cache bytes")
	}
}

func TestCachedPricingBaseReuseKeyDefaultsToTrue(t *testing.T) {
	if !cachedPricingBaseReuseEnabled(context.Background()) {
		t.Fatal("missing reuse key should enable reuse")
	}
	if cachedPricingBaseReuseEnabled(context.WithValue(context.Background(), publicPricingBaseReuseKey{}, false)) {
		t.Fatal("explicit false should disable reuse")
	}
	if !cachedPricingBaseReuseEnabled(context.WithValue(context.Background(), publicPricingBaseReuseKey{}, true)) {
		t.Fatal("explicit true should enable reuse")
	}
}
