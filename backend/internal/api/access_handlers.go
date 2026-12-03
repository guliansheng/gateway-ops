package api

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/channelstats"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

const (
	accessWarningWindow    = 5 * time.Minute
	accessWarningThreshold = int64(120)
	accessWarningLimit     = 50
)

type accessSettingsView struct {
	AccessSettings
	CurrentIP     string            `json:"current_ip"`
	CurrentDomain string            `json:"current_domain"`
	PolicyError   string            `json:"policy_error,omitempty"`
	Writer        accessWriterStats `json:"writer"`
}

type accessWarningsView struct {
	Warnings      []storage.AccessWarning `json:"warnings"`
	Threshold     int64                   `json:"threshold"`
	WindowSeconds int                     `json:"window_seconds"`
	GeneratedAt   time.Time               `json:"generated_at"`
}

func (s *AccessSecurity) view(c *gin.Context) accessSettingsView {
	cfg, invalid := s.policy.snapshot()
	domain, _ := requestDomain(c.Request.Host)
	view := accessSettingsView{AccessSettings: cloneAccessSettings(cfg.settings),
		CurrentIP: normalizedClientIP(c.ClientIP()), CurrentDomain: domain, Writer: s.writer.stats()}
	if invalid {
		view.PolicyError = "已保存的访问策略无法读取，当前按拒绝访问处理；请由主机管理员修复策略"
	}
	return view
}

// Pointers make false, zero and empty arrays distinguishable from omitted/null
// fields, so a partial PUT can never inadvertently disable access controls.
type accessSettingsInput struct {
	LoggingEnabled  *bool     `json:"logging_enabled"`
	RecordPublic    *bool     `json:"record_public"`
	RetentionDays   *int      `json:"retention_days"`
	MaxRecords      *int      `json:"max_records"`
	BlockingEnabled *bool     `json:"blocking_enabled"`
	WhitelistScope  *string   `json:"whitelist_scope"`
	IPAllowlist     *[]string `json:"ip_allowlist"`
	IPBlocklist     *[]string `json:"ip_blocklist"`
	DomainAllowlist *[]string `json:"domain_allowlist"`
	DomainBlocklist *[]string `json:"domain_blocklist"`
}

func (in accessSettingsInput) settings() (AccessSettings, error) {
	if in.LoggingEnabled == nil || in.RecordPublic == nil || in.RetentionDays == nil || in.MaxRecords == nil ||
		in.BlockingEnabled == nil || in.WhitelistScope == nil || in.IPAllowlist == nil || in.IPBlocklist == nil ||
		in.DomainAllowlist == nil || in.DomainBlocklist == nil {
		return AccessSettings{}, errors.New("请提供完整的访问设置；名单必须为数组，空数组表示不限制")
	}
	return AccessSettings{LoggingEnabled: *in.LoggingEnabled, RecordPublic: *in.RecordPublic,
		RetentionDays: *in.RetentionDays, MaxRecords: *in.MaxRecords, BlockingEnabled: *in.BlockingEnabled,
		WhitelistScope: *in.WhitelistScope, IPAllowlist: *in.IPAllowlist, IPBlocklist: *in.IPBlocklist,
		DomainAllowlist: *in.DomainAllowlist, DomainBlocklist: *in.DomainBlocklist}, nil
}

// These reads/writes belong only in the authenticated management API group.
func registerAccessSettings(g *gin.RouterGroup, s *AccessSecurity) {
	g.GET("/access-settings", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"data": s.view(c)})
	})
	g.PUT("/access-settings", func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 256<<10)
		var input accessSettingsInput
		if err := c.ShouldBindJSON(&input); err != nil {
			fail(c, http.StatusBadRequest, errors.New("访问设置必须是有效 JSON"))
			return
		}
		settings, err := input.settings()
		if err != nil {
			fail(c, http.StatusBadRequest, err)
			return
		}
		cfg, err := compileAccessSettings(settings)
		if err != nil {
			fail(c, http.StatusBadRequest, err)
			return
		}
		domain, _ := requestDomain(c.Request.Host)
		ip := normalizedClientIP(c.ClientIP())
		if cfg.decide(ip, domain, true).Reason != "" {
			fail(c, http.StatusBadRequest, errors.New("此策略会封锁您当前的 IP 或访问域名，已拒绝保存；请先保留当前来源的访问权限"))
			return
		}
		if s.policy.store == nil {
			fail(c, http.StatusServiceUnavailable, errors.New("访问策略存储不可用"))
			return
		}
		if err := s.policy.save(settings, ip, domain); err != nil {
			fail(c, http.StatusInternalServerError, err)
			return
		}
		s.writer.requestPrune()
		c.JSON(http.StatusOK, gin.H{"data": s.view(c)})
	})
	g.GET("/access-logs", func(c *gin.Context) {
		filter, err := parseAccessLogFilter(c)
		if err != nil {
			fail(c, http.StatusBadRequest, err)
			return
		}
		if s.logs == nil {
			fail(c, http.StatusServiceUnavailable, errors.New("访问记录存储不可用"))
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		defer cancel()
		page, err := s.logs.List(ctx, filter)
		if err != nil {
			fail(c, http.StatusServiceUnavailable, errors.New("无法读取访问记录，请稍后重试"))
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": page})
	})
	g.GET("/access-warnings", func(c *gin.Context) {
		if s.logs == nil {
			fail(c, http.StatusServiceUnavailable, errors.New("访问记录存储不可用"))
			return
		}
		generatedAt := time.Now().UTC()
		ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		defer cancel()
		warnings, err := s.logs.RecentWarnings(ctx, generatedAt.Add(-accessWarningWindow), accessWarningThreshold, accessWarningLimit)
		if err != nil {
			fail(c, http.StatusServiceUnavailable, errors.New("无法读取频繁访问预警，请稍后重试"))
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": accessWarningsView{Warnings: warnings, Threshold: accessWarningThreshold,
			WindowSeconds: int(accessWarningWindow.Seconds()), GeneratedAt: generatedAt}})
	})
}

func parseAccessLogFilter(c *gin.Context) (storage.AccessLogFilter, error) {
	f := storage.AccessLogFilter{Scope: c.DefaultQuery("scope", "admin"), Kind: c.DefaultQuery("kind", "all"),
		Outcome: c.DefaultQuery("outcome", "all"), Source: c.DefaultQuery("source", "all"),
		IP: c.Query("ip"), Fingerprint: strings.ToLower(c.Query("fingerprint")), Search: strings.TrimSpace(c.Query("q"))}
	validChoice := func(value string, choices ...string) bool {
		for _, choice := range choices {
			if choice == value {
				return true
			}
		}
		return false
	}
	if !validChoice(f.Scope, "admin", "public", "all") || !validChoice(f.Kind, "all", "page", "login_page", "api", "login_attempt", "asset") ||
		!validChoice(f.Outcome, "all", "allowed", "blocked", "unauthorized", "login_failed", "login_success", "rate_limited", "error") ||
		!validChoice(f.Source, "all", "http", "browser") {
		return f, errors.New("访问记录筛选条件无效")
	}
	if f.IP != "" {
		addr, err := netip.ParseAddr(f.IP)
		if err != nil || addr.Zone() != "" {
			return f, errors.New("IP 筛选请输入完整 IPv4 或 IPv6 地址")
		}
		f.IP = addr.Unmap().String()
	}
	if f.Fingerprint != "" && !fingerprintPattern.MatchString(f.Fingerprint) {
		return f, errors.New("设备指纹筛选必须为 64 位十六进制摘要")
	}
	if len(f.Search) > 128 {
		return f, errors.New("搜索内容最多 128 字节")
	}
	for key, target := range map[string]**time.Time{"from": &f.From, "to": &f.To} {
		if raw := c.Query(key); raw != "" {
			value, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return f, errors.New("时间筛选必须使用带时区的 RFC3339 格式")
			}
			*target = &value
		}
	}
	if rawRange := c.Query("range"); rawRange != "" {
		if !channelstats.ValidRange(rawRange) || f.From != nil || f.To != nil {
			return f, errors.New("时间范围无效，且不能与自定义时间同时使用")
		}
		since, until, _ := channelstats.BoundsAt(time.Now(), rawRange)
		if !since.IsZero() {
			f.From = &since
		}
		if !until.IsZero() {
			f.To, f.ToExclusive = &until, true
		}
	}
	if f.From != nil && f.To != nil && f.To.Before(*f.From) {
		return f, errors.New("结束时间不可早于开始时间")
	}
	var err error
	f.Page, err = strconv.Atoi(c.DefaultQuery("page", "1"))
	if err != nil || f.Page < 1 || f.Page > 1000000 {
		return f, errors.New("页码必须为 1–1000000")
	}
	f.PageSize, err = strconv.Atoi(c.DefaultQuery("page_size", "20"))
	if err != nil || f.PageSize < 1 || f.PageSize > 100 {
		return f, errors.New("每页记录数必须为 1–100")
	}
	return f, nil
}

type accessPageLimiter struct {
	mu      sync.Mutex
	clients map[string]commentWindow
	global  commentWindow
}

func (l *accessPageLimiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.global.start.IsZero() || !now.Before(l.global.start.Add(time.Minute)) {
		l.global = commentWindow{start: now}
		for key, entry := range l.clients {
			if !now.Before(entry.start.Add(time.Minute)) {
				delete(l.clients, key)
			}
		}
	}
	entry := l.clients[ip]
	if entry.start.IsZero() || !now.Before(entry.start.Add(time.Minute)) {
		entry = commentWindow{start: now}
	}
	if entry.count >= 60 || l.global.count >= 1200 {
		return false
	}
	if _, exists := l.clients[ip]; !exists && len(l.clients) >= 4096 {
		return false
	}
	entry.count++
	l.global.count++
	l.clients[ip] = entry
	return true
}

// Telemetry may report an anonymous login page, but cannot read logs or change
// policy. Browser claims never supply IP, identity, status or authorization.
// The separate public endpoint cannot be used to disguise management paths.
func registerAccessEvents(r *gin.Engine, s *AccessSecurity) {
	limiter := &accessPageLimiter{clients: make(map[string]commentWindow)}
	handler := func(public bool) gin.HandlerFunc {
		return func(c *gin.Context) {
			if !limiter.allow(normalizedClientIP(c.ClientIP()), time.Now()) {
				c.Header("Retry-After", "60")
				c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "页面访问上报过于频繁"})
				return
			}
			domain, _ := requestDomain(c.Request.Host)
			if c.GetHeader("Sec-Fetch-Site") == "cross-site" || (c.GetHeader("Origin") != "" && headerDomain(c.GetHeader("Origin")) != domain) {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "页面访问上报来源无效"})
				return
			}
			if c.Request.ContentLength > 4096 {
				c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"error": "页面访问上报内容过大"})
				return
			}
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
			var input struct {
				Path     string `json:"path"`
				PageType string `json:"page_type"`
			}
			if err := c.ShouldBindJSON(&input); err != nil {
				var tooLarge *http.MaxBytesError
				status := http.StatusBadRequest
				if errors.As(err, &tooLarge) {
					status = http.StatusRequestEntityTooLarge
				}
				fail(c, status, errors.New("页面访问上报必须是有效且有界的 JSON"))
				return
			}
			if len(input.Path) == 0 || len(input.Path) > 2048 || !strings.HasPrefix(input.Path, "/") ||
				strings.ContainsAny(input.Path, "?#\\%\r\n\x00") || strings.HasPrefix(input.Path, "//") ||
				(input.PageType != "admin" && input.PageType != "login" && input.PageType != "public") {
				fail(c, http.StatusBadRequest, errors.New("页面路径或页面类型无效；不得包含查询、片段或编码路径"))
				return
			}
			scope, kind := classifyAccess(input.Path, "", http.MethodGet)
			if kind == "api" || kind == "asset" || input.Path == "/healthz" || (scope == "public") != public ||
				(public && input.PageType != "public") || (!public && input.PageType == "public") {
				fail(c, http.StatusBadRequest, errors.New("该上报端点与页面范围不符"))
				return
			}
			if !public && input.PageType == "login" {
				kind = "login_page"
			}
			if value, exists := c.Get(accessRecordKey); exists {
				if record, ok := value.(*storage.AccessLog); ok {
					record.Path, record.Scope, record.Kind, record.Source = input.Path, scope, kind, "browser"
				}
			}
			c.Status(http.StatusNoContent)
		}
	}
	r.POST("/api/access-events", handler(false))
	r.POST("/api/public/access-events", handler(true))
}
