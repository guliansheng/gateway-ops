package storage

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"
)

// AccessLog intentionally excludes request bodies, query strings, cookies and
// authorization headers. Browser-provided metadata is an unverified clue only.
type AccessLog struct {
	ID                uint      `gorm:"primaryKey" json:"id"`
	OccurredAt        time.Time `gorm:"not null;index:idx_access_occurred_at;index:idx_access_scope_at,priority:2" json:"occurred_at"`
	Scope             string    `gorm:"size:16;not null;index:idx_access_scope_at,priority:1" json:"scope"`
	Kind              string    `gorm:"size:24;not null" json:"kind"`
	Source            string    `gorm:"size:16;not null" json:"source"`
	ClientIP          string    `gorm:"size:64;not null;index:idx_access_client_ip" json:"client_ip"`
	PeerIP            string    `gorm:"size:64;not null" json:"peer_ip"`
	Domain            string    `gorm:"size:253;not null" json:"domain"`
	Method            string    `gorm:"size:16;not null" json:"method"`
	Path              string    `gorm:"size:2048;not null" json:"path"`
	StatusCode        int       `gorm:"not null" json:"status_code"`
	Outcome           string    `gorm:"size:24;not null;index:idx_access_outcome" json:"outcome"`
	BlockReason       string    `gorm:"size:64;not null;default:''" json:"block_reason,omitempty"`
	MatchedRule       string    `gorm:"size:253;not null;default:''" json:"matched_rule,omitempty"`
	AuthStatus        string    `gorm:"size:24;not null" json:"auth_status"`
	AuthSubject       string    `gorm:"size:128;not null;default:''" json:"auth_subject,omitempty"`
	AttemptUsername   string    `gorm:"size:128;not null;default:''" json:"attempt_username,omitempty"`
	Fingerprint       string    `gorm:"size:64;not null;index:idx_access_fingerprint" json:"fingerprint"`
	FingerprintSource string    `gorm:"size:16;not null" json:"fingerprint_source"`
	UserAgent         string    `gorm:"size:1024;not null" json:"user_agent"`
	Browser           string    `gorm:"size:64;not null" json:"browser"`
	OS                string    `gorm:"size:64;not null" json:"os"`
	Device            string    `gorm:"size:24;not null" json:"device"`
	AcceptLanguage    string    `gorm:"size:128;not null" json:"accept_language"`
	Timezone          string    `gorm:"size:64;not null;default:''" json:"timezone,omitempty"`
	Screen            string    `gorm:"size:32;not null;default:''" json:"screen,omitempty"`
	OriginDomain      string    `gorm:"size:253;not null;default:''" json:"origin_domain,omitempty"`
	RefererDomain     string    `gorm:"size:253;not null;default:''" json:"referer_domain,omitempty"`
	DurationMS        int64     `gorm:"not null" json:"duration_ms"`
}

func (AccessLog) TableName() string { return "access_logs" }

type AccessLogFilter struct {
	Scope, Kind, Outcome, Source string
	IP, Fingerprint, Search      string
	From, To                     *time.Time
	ToExclusive                  bool
	Page, PageSize               int
}

type AccessLogStats struct {
	Total              int64 `json:"total"`
	Blocked            int64 `json:"blocked"`
	Unauthorized       int64 `json:"unauthorized"`
	UniqueIPs          int64 `json:"unique_ips"`
	UniqueFingerprints int64 `json:"unique_fingerprints"`
}

type AccessLogPage struct {
	Items    []AccessLog    `json:"items"`
	Total    int64          `json:"total"`
	Page     int            `json:"page"`
	PageSize int            `json:"page_size"`
	Stats    AccessLogStats `json:"stats"`
}

type AccessWarningPath struct {
	Path     string `json:"path"`
	Requests int64  `json:"requests"`
}

type AccessWarning struct {
	ClientIP      string              `json:"client_ip"`
	TotalRequests int64               `json:"total_requests"`
	PageRequests  int64               `json:"page_requests"`
	APIRequests   int64               `json:"api_requests"`
	UniquePaths   int64               `json:"unique_paths"`
	FirstSeen     time.Time           `json:"first_seen"`
	LastSeen      time.Time           `json:"last_seen"`
	TopPaths      []AccessWarningPath `gorm:"-" json:"top_paths"`
}

type accessWarningPathRow struct {
	ClientIP string `gorm:"column:client_ip"`
	Path     string `gorm:"column:path"`
	Requests int64  `gorm:"column:requests"`
}

type AccessLogs struct{ db *gorm.DB }

func NewAccessLogs(db *gorm.DB) *AccessLogs { return &AccessLogs{db: db} }

func (s *AccessLogs) Insert(ctx context.Context, records []AccessLog) error {
	if len(records) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).CreateInBatches(records, 128).Error
}

func accessLogQuery(db *gorm.DB, f AccessLogFilter) *gorm.DB {
	q := db.Model(&AccessLog{})
	if f.Scope != "all" {
		scope := f.Scope
		if scope == "" {
			scope = "admin"
		}
		q = q.Where("scope = ?", scope)
	}
	for column, value := range map[string]string{"kind": f.Kind, "outcome": f.Outcome, "source": f.Source} {
		if value != "" && value != "all" {
			q = q.Where(column+" = ?", value)
		}
	}
	if f.IP != "" {
		q = q.Where("client_ip = ?", f.IP)
	}
	if f.Fingerprint != "" {
		q = q.Where("fingerprint = ?", f.Fingerprint)
	}
	if f.From != nil {
		q = q.Where("occurred_at >= ?", *f.From)
	}
	if f.To != nil {
		if f.ToExclusive {
			q = q.Where("occurred_at < ?", *f.To)
		} else {
			q = q.Where("occurred_at <= ?", *f.To)
		}
	}
	if f.Search != "" {
		// Parameterization prevents SQL injection; escaping keeps a search for
		// '%' or '_' literal rather than turning it into a full-table wildcard.
		term := "%" + strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(f.Search) + "%"
		q = q.Where("(path ILIKE ? OR domain ILIKE ? OR user_agent ILIKE ? OR auth_subject ILIKE ? OR attempt_username ILIKE ? OR fingerprint ILIKE ?)", term, term, term, term, term, term)
	}
	return q
}

func (s *AccessLogs) List(ctx context.Context, f AccessLogFilter) (AccessLogPage, error) {
	if f.Page < 1 {
		f.Page = 1
	}
	if f.PageSize < 1 || f.PageSize > 100 {
		f.PageSize = 20
	}
	out := AccessLogPage{Items: []AccessLog{}, Page: f.Page, PageSize: f.PageSize}
	q := accessLogQuery(s.db.WithContext(ctx), f)
	err := q.Select(`COUNT(*) AS total,
		COALESCE(SUM(CASE WHEN outcome = 'blocked' THEN 1 ELSE 0 END), 0) AS blocked,
		COALESCE(SUM(CASE WHEN status_code = 401 THEN 1 ELSE 0 END), 0) AS unauthorized,
		COUNT(DISTINCT NULLIF(client_ip, '')) AS unique_ips,
		COUNT(DISTINCT NULLIF(fingerprint, '')) AS unique_fingerprints`).Scan(&out.Stats).Error
	if err != nil {
		return out, err
	}
	out.Total = out.Stats.Total
	err = accessLogQuery(s.db.WithContext(ctx), f).Order("occurred_at DESC, id DESC").
		Offset((f.Page - 1) * f.PageSize).Limit(f.PageSize).Find(&out.Items).Error
	return out, err
}

// RecentWarnings aggregates management page and API requests by trusted client
// IP. It returns only sources over the caller-selected threshold and the three
// most frequently requested paths for each source.
func (s *AccessLogs) RecentWarnings(ctx context.Context, since time.Time, threshold int64, limit int) ([]AccessWarning, error) {
	if threshold < 1 {
		threshold = 120
	}
	if limit < 1 || limit > 100 {
		limit = 50
	}
	kinds := []string{"page", "login_page", "api", "login_attempt"}
	warnings := make([]AccessWarning, 0)
	err := s.db.WithContext(ctx).Model(&AccessLog{}).
		Select(`client_ip, COUNT(*) AS total_requests,
			COALESCE(SUM(CASE WHEN kind IN ('page', 'login_page') THEN 1 ELSE 0 END), 0) AS page_requests,
			COALESCE(SUM(CASE WHEN kind IN ('api', 'login_attempt') THEN 1 ELSE 0 END), 0) AS api_requests,
			COUNT(DISTINCT path) AS unique_paths,
			MIN(occurred_at) AS first_seen, MAX(occurred_at) AS last_seen`).
		Where("scope = ? AND occurred_at >= ? AND client_ip <> '' AND client_ip <> ? AND kind IN ?", "admin", since, "unknown", kinds).
		Group("client_ip").Having("COUNT(*) >= ?", threshold).
		Order("total_requests DESC, last_seen DESC").Limit(limit).Scan(&warnings).Error
	if err != nil || len(warnings) == 0 {
		return warnings, err
	}

	ips := make([]string, 0, len(warnings))
	for i := range warnings {
		ips = append(ips, warnings[i].ClientIP)
		warnings[i].TopPaths = make([]AccessWarningPath, 0, 3)
	}
	var paths []accessWarningPathRow
	err = s.db.WithContext(ctx).Raw(`SELECT client_ip, path, requests FROM (
			SELECT client_ip, path, COUNT(*) AS requests,
				ROW_NUMBER() OVER (PARTITION BY client_ip ORDER BY COUNT(*) DESC, path ASC) AS path_rank
			FROM access_logs
			WHERE scope = ? AND occurred_at >= ? AND client_ip IN ? AND kind IN ?
			GROUP BY client_ip, path
		) AS ranked WHERE path_rank <= ? ORDER BY client_ip, path_rank`, "admin", since, ips, kinds, 3).Scan(&paths).Error
	if err != nil {
		return nil, err
	}
	byIP := make(map[string]int, len(warnings))
	for i := range warnings {
		byIP[warnings[i].ClientIP] = i
	}
	for _, path := range paths {
		if index, ok := byIP[path.ClientIP]; ok {
			warnings[index].TopPaths = append(warnings[index].TopPaths, AccessWarningPath{Path: path.Path, Requests: path.Requests})
		}
	}
	return warnings, nil
}

// Prune is bounded even after a long downtime. The writer calls it periodically
// and after policy saves; successive calls converge to both retention limits.
func (s *AccessLogs) Prune(ctx context.Context, retentionDays, maxRecords int) error {
	cutoff := time.Now().UTC().AddDate(0, 0, -retentionDays)
	if err := s.db.WithContext(ctx).Exec(`DELETE FROM access_logs WHERE id IN
		(SELECT id FROM access_logs WHERE occurred_at < ? ORDER BY occurred_at, id LIMIT 10000)`, cutoff).Error; err != nil {
		return err
	}
	return s.db.WithContext(ctx).Exec(`DELETE FROM access_logs WHERE id IN
		(SELECT id FROM access_logs ORDER BY id DESC OFFSET ? LIMIT 10000)`, maxRecords).Error
}
