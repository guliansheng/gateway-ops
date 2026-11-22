package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	pathpkg "path"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/auth"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

const accessRecordKey = "gatewayops.access_record"

var (
	fingerprintPattern = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
	timezonePattern    = regexp.MustCompile(`^[A-Za-z0-9_+/-]{1,64}$`)
	screenPattern      = regexp.MustCompile(`^[0-9]{1,5}x[0-9]{1,5}@[0-9]{1,2}(?:\.[0-9]{1,3})?$`)
)

type accessLogsStore interface {
	Insert(context.Context, []storage.AccessLog) error
	List(context.Context, storage.AccessLogFilter) (storage.AccessLogPage, error)
	RecentWarnings(context.Context, time.Time, int64, int) ([]storage.AccessWarning, error)
	Prune(context.Context, int, int) error
}

type accessWriterStats struct {
	Pending     int    `json:"pending"`
	Dropped     uint64 `json:"dropped"`
	WriteErrors uint64 `json:"write_errors"`
	Suppressed  uint64 `json:"suppressed"`
}

// AccessSecurity owns an immutable cached policy and a bounded asynchronous
// audit writer. Close it after the HTTP server has drained during shutdown.
type AccessSecurity struct {
	policy *accessPolicy
	logs   accessLogsStore
	auth   *auth.Service
	writer *accessLogWriter
}

func newAccessSecurity(settings frameSettingsStore, logs accessLogsStore, authSvc *auth.Service, log *slog.Logger) *AccessSecurity {
	s := &AccessSecurity{policy: newAccessPolicy(settings, log), logs: logs, auth: authSvc}
	if logs != nil {
		s.writer = newAccessLogWriter(logs, s.policy, log)
	}
	return s
}

func (s *AccessSecurity) Close(ctx context.Context) error {
	if s == nil || s.writer == nil {
		return nil
	}
	return s.writer.close(ctx)
}

type accessLogWriter struct {
	store       accessLogsStore
	policy      *accessPolicy
	log         *slog.Logger
	queue       chan storage.AccessLog
	stop        chan struct{}
	done        chan struct{}
	prune       chan struct{}
	once        sync.Once
	enqueueMu   sync.Mutex
	closed      atomic.Bool
	pending     atomic.Int64
	dropped     atomic.Uint64
	writeErrors atomic.Uint64
	suppressed  atomic.Uint64
	budget      accessAuditBudget
}

func newAccessLogWriter(store accessLogsStore, policy *accessPolicy, log *slog.Logger) *accessLogWriter {
	w := &accessLogWriter{store: store, policy: policy, log: log,
		queue: make(chan storage.AccessLog, 4096), stop: make(chan struct{}),
		done: make(chan struct{}), prune: make(chan struct{}, 1)}
	go w.run()
	return w
}

func (w *accessLogWriter) enqueue(record storage.AccessLog) {
	w.enqueueMu.Lock()
	defer w.enqueueMu.Unlock()
	if w.closed.Load() {
		w.dropped.Add(1)
		return
	}
	allowed, priority := w.budget.allow(record, time.Now())
	// Keep capacity for rate-budgeted login attempts and authenticated HTTP events.
	if !allowed || (!priority && len(w.queue) >= cap(w.queue)-512) {
		w.suppressed.Add(1)
		return
	}
	select {
	case w.queue <- record:
	default:
		w.dropped.Add(1)
	}
}

func (w *accessLogWriter) stats() accessWriterStats {
	if w == nil {
		return accessWriterStats{}
	}
	return accessWriterStats{Pending: len(w.queue) + int(w.pending.Load()), Dropped: w.dropped.Load(), WriteErrors: w.writeErrors.Load(), Suppressed: w.suppressed.Load()}
}

func (w *accessLogWriter) requestPrune() {
	if w == nil {
		return
	}
	select {
	case w.prune <- struct{}{}:
	default:
	}
}

func (w *accessLogWriter) close(ctx context.Context) error {
	w.once.Do(func() {
		w.enqueueMu.Lock()
		w.closed.Store(true)
		close(w.stop)
		w.enqueueMu.Unlock()
	})
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *accessLogWriter) run() {
	defer close(w.done)
	flushTick := time.NewTicker(500 * time.Millisecond)
	pruneTick := time.NewTicker(time.Minute)
	defer flushTick.Stop()
	defer pruneTick.Stop()
	batch := make([]storage.AccessLog, 0, 128)
	lastError := time.Time{}
	savedSincePrune := 0
	reportError := func(err error) {
		w.writeErrors.Add(1)
		if w.log != nil && time.Since(lastError) >= time.Minute {
			w.log.Error("access audit persistence failed; inspect dropped/write_errors in access settings", "err", err)
			lastError = time.Now()
		}
	}
	prune := func() {
		cfg, invalid := w.policy.snapshot()
		if invalid {
			return // never delete history using defaults from an unreadable policy
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := w.store.Prune(ctx, cfg.settings.RetentionDays, cfg.settings.MaxRecords); err != nil {
			reportError(err)
		}
		savedSincePrune = 0
	}
	flush := func() {
		if len(batch) == 0 {
			return
		}
		w.pending.Store(int64(len(batch)))
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := w.store.Insert(ctx, batch)
		cancel()
		if err != nil {
			w.dropped.Add(uint64(len(batch)))
			reportError(err)
		} else {
			savedSincePrune += len(batch)
		}
		batch = batch[:0]
		w.pending.Store(0)
	}
	for {
		select {
		case record := <-w.queue:
			batch = append(batch, record)
			w.pending.Store(int64(len(batch)))
			if len(batch) >= 128 {
				flush()
			}
			if savedSincePrune >= 4096 {
				prune()
			}
		case <-flushTick.C:
			flush()
		case <-pruneTick.C:
			flush()
			prune()
		case <-w.prune:
			flush()
			prune()
		case <-w.stop:
			for {
				select {
				case record := <-w.queue:
					batch = append(batch, record)
					if len(batch) >= 128 {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

// safeAccessText bounds bytes without splitting UTF-8 or preserving log/control
// characters. It is NOT used to save request bodies or arbitrary header dumps.
func safeAccessText(raw string, max int) string {
	var out strings.Builder
	for _, ch := range raw {
		if ch < 32 || ch == 127 {
			continue
		}
		if out.Len()+utf8.RuneLen(ch) > max {
			break
		}
		out.WriteRune(ch)
	}
	return out.String()
}

func normalizedClientIP(raw string) string {
	addr, err := netip.ParseAddr(raw)
	if err != nil || addr.Zone() != "" {
		return "unknown"
	}
	return addr.Unmap().String()
}

func peerIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	return normalizedClientIP(host)
}

func headerDomain(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	host, _ := requestDomain(u.Host)
	return host
}

func accessDevice(ua string) (browser, os, device string) {
	v := strings.ToLower(ua)
	browser, os, device = "Unknown", "Unknown", "unknown"
	switch {
	case strings.Contains(v, "bot"), strings.Contains(v, "spider"), strings.Contains(v, "crawler"):
		browser, device = "Bot", "bot"
	case strings.Contains(v, "edg/") || strings.Contains(v, "edgios/") || strings.Contains(v, "edga/"):
		browser = "Edge"
	case strings.Contains(v, "firefox/") || strings.Contains(v, "fxios/"):
		browser = "Firefox"
	case strings.Contains(v, "opr/") || strings.Contains(v, "opera"):
		browser = "Opera"
	case strings.Contains(v, "chrome/") || strings.Contains(v, "crios/"):
		browser = "Chrome"
	case strings.Contains(v, "safari/"):
		browser = "Safari"
	case strings.Contains(v, "curl/"):
		browser = "curl"
	case strings.Contains(v, "wget/"):
		browser = "wget"
	}
	switch {
	case strings.Contains(v, "android"):
		os = "Android"
	case strings.Contains(v, "iphone") || strings.Contains(v, "ipad") || strings.Contains(v, "ipod"):
		os = "iOS"
	case strings.Contains(v, "windows"):
		os = "Windows"
	case strings.Contains(v, "macintosh") || strings.Contains(v, "mac os"):
		os = "macOS"
	case strings.Contains(v, "linux"):
		os = "Linux"
	}
	if device != "bot" {
		switch {
		case strings.Contains(v, "ipad") || strings.Contains(v, "tablet") || (os == "Android" && !strings.Contains(v, "mobile")):
			device = "tablet"
		case strings.Contains(v, "mobile") || strings.Contains(v, "iphone") || strings.Contains(v, "ipod"):
			device = "phone"
		case os != "Unknown":
			device = "desktop"
		}
	}
	return
}

func accessSubject(c *gin.Context, svc *auth.Service) (string, string) {
	if svc == nil {
		return "disabled", ""
	}
	token := ""
	if header := c.GetHeader("Authorization"); strings.HasPrefix(header, "Bearer ") {
		token = strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
	} else if cookie, err := c.Cookie("uh_token"); err == nil {
		token = cookie
	}
	if len(token) > 0 && len(token) <= 8192 {
		if subject, err := svc.Verify(token); err == nil {
			return "authenticated", safeAccessText(subject, 128)
		}
	}
	return "anonymous", ""
}

func noteAccessLogin(c *gin.Context, username string) {
	if value, exists := c.Get(accessRecordKey); exists {
		if record, ok := value.(*storage.AccessLog); ok {
			record.AttemptUsername = safeAccessText(username, 128)
		}
	}
}

func classifyAccess(path, route, method string) (scope, kind string) {
	scope, kind = "admin", "page"
	clean := pathpkg.Clean(path)
	if path != "/" && clean != strings.TrimSuffix(path, "/") {
		if strings.HasPrefix(clean, "/api/") {
			kind = "api"
		}
		return
	}
	if publicFramePath.MatchString(path) {
		return "public", "page"
	}
	if path == "/healthz" {
		return "public", "api"
	}
	if strings.HasPrefix(route, "/api/public/") {
		return "public", "api"
	}
	if path == "/api" || strings.HasPrefix(path, "/api/") {
		if path == "/api/auth/login" && method == http.MethodPost {
			return "admin", "login_attempt"
		}
		return "admin", "api"
	}
	if strings.HasPrefix(path, "/assets/") || path == "/favicon.ico" || path == "/favicon.svg" || path == "/robots.txt" || path == "/manifest.webmanifest" {
		return "public", "asset"
	}
	if path == "/login" || path == "/login/" {
		kind = "login_page"
	}
	return
}

func accessOutcome(record storage.AccessLog) string {
	if record.BlockReason != "" {
		return "blocked"
	}
	if record.StatusCode == http.StatusTooManyRequests {
		return "rate_limited"
	}
	if record.Kind == "login_attempt" {
		if record.StatusCode >= 200 && record.StatusCode < 300 {
			return "login_success"
		}
		if record.StatusCode == http.StatusUnauthorized {
			return "login_failed"
		}
	}
	if record.StatusCode == http.StatusUnauthorized {
		return "unauthorized"
	}
	if record.StatusCode >= 400 {
		return "error"
	}
	return "allowed"
}

func shouldRecordAccess(settings AccessSettings, record storage.AccessLog) bool {
	if record.BlockReason != "" {
		return true // blocked attempts remain visible even with normal audit off
	}
	if !settings.LoggingEnabled || record.Kind == "asset" || record.Path == "/healthz" {
		return false
	}
	return record.Scope == "admin" || settings.RecordPublic
}

func (s *AccessSecurity) middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		originalPath := c.Request.URL.Path // SPA FileServer may rewrite it later
		clientIP, remoteIP := normalizedClientIP(c.ClientIP()), peerIP(c.Request.RemoteAddr)
		clientAddr, _ := netip.ParseAddr(clientIP)
		peerAddr, _ := netip.ParseAddr(remoteIP)
		if originalPath == "/healthz" && peerAddr.IsLoopback() && clientAddr.IsLoopback() {
			c.Next()
			return
		}
		cfg, invalid := s.policy.snapshot()
		domain, _ := requestDomain(c.Request.Host)
		scope, kind := classifyAccess(originalPath, c.FullPath(), c.Request.Method)
		record := storage.AccessLog{OccurredAt: time.Now().UTC(), Scope: scope, Kind: kind, Source: "http",
			ClientIP: clientIP, PeerIP: remoteIP, Domain: domain, Method: safeAccessText(c.Request.Method, 16),
			Path: safeAccessText(originalPath, 2048), UserAgent: safeAccessText(c.Request.UserAgent(), 1024),
			AcceptLanguage: safeAccessText(c.GetHeader("Accept-Language"), 128),
			OriginDomain:   headerDomain(c.GetHeader("Origin")), RefererDomain: headerDomain(c.GetHeader("Referer"))}
		if domain == "" {
			record.Domain = safeAccessText(c.Request.Host, 253)
		}
		record.AuthStatus, record.AuthSubject = accessSubject(c, s.auth)
		record.Browser, record.OS, record.Device = accessDevice(record.UserAgent)
		record.Fingerprint = strings.ToLower(c.GetHeader("X-GatewayOps-Fingerprint"))
		if fingerprintPattern.MatchString(record.Fingerprint) {
			record.FingerprintSource = "browser"
		} else {
			sum := sha256.Sum256([]byte(record.UserAgent + "\x00" + record.AcceptLanguage + "\x00" +
				safeAccessText(c.GetHeader("Sec-CH-UA"), 256) + "\x00" + safeAccessText(c.GetHeader("Sec-CH-UA-Platform"), 128) + "\x00" + safeAccessText(c.GetHeader("Sec-CH-UA-Mobile"), 16)))
			record.Fingerprint, record.FingerprintSource = hex.EncodeToString(sum[:]), "headers"
		}
		if value := c.GetHeader("X-GatewayOps-Timezone"); timezonePattern.MatchString(value) {
			record.Timezone = value
		}
		if value := c.GetHeader("X-GatewayOps-Screen"); screenPattern.MatchString(value) {
			record.Screen = value
		}
		c.Set(accessRecordKey, &record)
		started := time.Now()
		defer func() {
			panicValue := recover()
			record.StatusCode = c.Writer.Status()
			if panicValue != nil {
				record.StatusCode = http.StatusInternalServerError
			}
			if subject, exists := c.Get("authSubject"); exists {
				if value, ok := subject.(string); ok {
					record.AuthStatus, record.AuthSubject = "authenticated", safeAccessText(value, 128)
				}
			}
			record.Outcome = accessOutcome(record)
			record.DurationMS = time.Since(started).Milliseconds()
			if s.writer != nil && shouldRecordAccess(cfg.settings, record) {
				s.writer.enqueue(record)
			}
			if panicValue != nil {
				panic(panicValue)
			}
		}()
		decision := cfg.decide(clientIP, domain, scope == "admin")
		if invalid {
			decision = accessDecision{Reason: "policy_unavailable"}
		}
		if decision.Reason != "" {
			record.BlockReason, record.MatchedRule = decision.Reason, decision.Rule
			c.Header("Cache-Control", "no-store")
			if kind == "api" || kind == "login_attempt" {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "访问已被安全策略拒绝", "code": "access_denied"})
			} else {
				c.String(http.StatusForbidden, "访问已被安全策略拒绝。请联系管理员。")
				c.Abort()
			}
			return
		}
		if kind == "page" || kind == "login_page" {
			c.Header("Cache-Control", "no-store")
		}
		c.Next()
	}
}
