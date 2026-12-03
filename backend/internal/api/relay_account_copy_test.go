package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/auth"
	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func accountCopyHandlerFixture(t *testing.T, steps ...degradationAPISQLStep) *gin.Engine {
	t.Helper()
	state := &degradationAPISQL{t: t, steps: steps}
	sqlDB := sql.OpenDB(degradationAPIConnector{state: state})
	t.Cleanup(func() {
		_ = sqlDB.Close()
		if len(state.steps) != 0 {
			t.Errorf("%d SQL steps not consumed", len(state.steps))
		}
	})
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := crypto.NewCipher("offline-copy-handler")
	if err != nil {
		t.Fatal(err)
	}
	deps := &Deps{Relay: relay.NewService(storage.NewRelayStations(db), cipher)}
	return accountCopyHandlerRouter(deps)
}

func accountCopyHandlerRouter(deps *Deps) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/relay-stations/:id/accounts/copy", func(c *gin.Context) { copyRelayStationAccounts(c, deps) })
	return r
}

func TestRelayAccountCopyHandlerStrictValidation(t *testing.T) {
	for _, body := range []string{
		``, `null`, `[]`, `{}`, `{"account_ids":[],"target_station_ids":[2]}`, `{"account_ids":[11],"target_station_ids":[]}`,
		`{"account_ids":[11,11],"target_station_ids":[2]}`, `{"account_ids":[11],"target_station_ids":[2,2]}`, `{"account_ids":[11],"target_station_ids":[1]}`,
		`{"account_ids":[0],"target_station_ids":[2]}`, `{"account_ids":[11],"target_station_ids":[0]}`, `{"account_ids":[-1],"target_station_ids":[2]}`,
		`{"account_ids":[11.5],"target_station_ids":[2]}`, `{"account_ids":["11"],"target_station_ids":[2]}`, `{"account_ids":[11],"target_station_ids":[-1]}`,
		`{"account_ids":null,"target_station_ids":[2]}`, `{"account_ids":[11],"target_station_ids":null}`, `{"account_ids":[11],"account_ids":[12],"target_station_ids":[2]}`,
		`{"account_ids":[11],"target_station_ids":[2],"group_ids":[9]}`, `{"account_ids":[11],"target_station_ids":[2]} {}`,
		`{"account_ids":[11],"target_station_ids":[2]}` + strings.Repeat(" ", accountCopyRequestBodyLimit),
	} {
		t.Run(body[:min(len(body), 70)], func(t *testing.T) {
			w := httptest.NewRecorder()
			r := accountCopyHandlerRouter(nil)
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/relay-stations/1/accounts/copy", strings.NewReader(body)))
			if w.Code != http.StatusBadRequest || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
	for _, id := range []string{"x", "0", "-1", "18446744073709551616"} {
		w := httptest.NewRecorder()
		accountCopyHandlerRouter(nil).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/relay-stations/"+id+"/accounts/copy", strings.NewReader(`{"account_ids":[11],"target_station_ids":[2]}`)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("invalid station %s status=%d", id, w.Code)
		}
	}
}

func TestRelayAccountCopyHandlerUnavailableAndReadErrorsAreSanitized(t *testing.T) {
	const marker = "private-handler-db-credentials"
	for _, tc := range []struct {
		name   string
		router func(*testing.T) *gin.Engine
		status int
	}{
		{"nil deps", func(*testing.T) *gin.Engine { return accountCopyHandlerRouter(nil) }, 503},
		{"nil service", func(*testing.T) *gin.Engine { return accountCopyHandlerRouter(&Deps{}) }, 503},
		{"database failure", func(t *testing.T) *gin.Engine {
			return accountCopyHandlerFixture(t, degradationAPISQLStep{contains: `FROM "relay_stations"`, err: errors.New(marker)})
		}, 503},
		{"unmanaged station", func(t *testing.T) *gin.Engine {
			return accountCopyHandlerFixture(t, degradationAPISQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}})
		}, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			tc.router(t).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/relay-stations/1/accounts/copy", strings.NewReader(`{"account_ids":[11],"target_station_ids":[2]}`)))
			if w.Code != tc.status || strings.Contains(w.Body.String(), marker) {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}

func TestRelayAccountCopyHandlerReturnsPerPairFailures(t *testing.T) {
	cipher, err := crypto.NewCipher("offline-copy-handler")
	if err != nil {
		t.Fatal(err)
	}
	key, err := cipher.Encrypt("fixture-only-private-key")
	if err != nil {
		t.Fatal(err)
	}
	r := accountCopyHandlerFixture(t,
		degradationAPISQLStep{contains: `FROM "relay_stations"`, columns: []string{"id", "name", "base_url", "api_key_cipher"}, rows: [][]driver.Value{{int64(1), "source", "https://source.test", key}, {int64(2), "target", "https://target.test", key}}},
		degradationAPISQLStep{contains: `FROM "relay_accounts"`, columns: []string{"external_id", "name", "type"}, rows: [][]driver.Value{{int64(11), "oauth account", "oauth"}}},
	)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/relay-stations/1/accounts/copy", strings.NewReader(`{"account_ids":[11],"target_station_ids":[2]}`)))
	var body struct {
		Data relay.CopyAccountsResult `json:"data"`
	}
	if json.Unmarshal(w.Body.Bytes(), &body) != nil || w.Code != http.StatusOK || body.Data.Requested != 1 || body.Data.Failed != 1 || body.Data.Succeeded != 0 || len(body.Data.Results) != 1 || body.Data.Results[0].Error == "" || body.Data.Results[0].SourceAccountExternalID != 11 || body.Data.Results[0].TargetStationName != "target" {
		t.Fatalf("wrong result status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "fixture-only-private-key") {
		t.Fatal("credential exposed")
	}
}

func TestRelayAccountCopyRequiresManagementAuthentication(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, err := auth.New("fixture-admin", "copy-auth-test-value", "copy-auth-test-signing-secret", time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	_ = r.SetTrustedProxies(nil)
	access := Register(r, &Deps{Auth: svc})
	defer access.Close(context.Background())
	for _, authorization := range []string{"", "Bearer invalid-copy-test-token"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/relay-stations/1/accounts/copy", strings.NewReader(`{"account_ids":[11],"target_station_ids":[2]}`))
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated copy status=%d body=%s", w.Code, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/public/relay-stations/1/accounts/copy", strings.NewReader(`{"account_ids":[11],"target_station_ids":[2]}`)))
	if w.Code != http.StatusNotFound {
		t.Errorf("copy unexpectedly exposed publicly: %d", w.Code)
	}
}
