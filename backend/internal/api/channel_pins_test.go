package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/auth"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestDecodeChannelPinInputStrict(t *testing.T) {
	for _, raw := range []string{
		`{}`, `{"pinned":null}`, `{"pinned":"true"}`, `{"pinned":true,"pinned":false}`,
		`{"pinned":true,"only_if_unset":null}`, `{"pinned":true,"unknown":1}`, `[]`, `null`,
		`{"pinned":true} {}`, `{"pinned":true,}`, `{"pinned":true,"only_if_unset":true,"only_if_unset":false}`,
	} {
		if _, err := decodeChannelPinInput([]byte(raw)); err == nil {
			t.Errorf("accepted invalid JSON %s", raw)
		}
	}
	for raw, want := range map[string]channelPinInput{
		`{"pinned":true}`:                       {pinned: true},
		`{"only_if_unset":true,"pinned":false}`: {pinned: false, onlyIfUnset: true},
	} {
		got, err := decodeChannelPinInput([]byte(raw))
		if err != nil || got != want {
			t.Errorf("decode %s = %#v, %v; want %#v", raw, got, err, want)
		}
	}
}

func TestStrictChannelPinID(t *testing.T) {
	for _, raw := range []string{"", "0", "+1", "-1", " 1", "1.0", "1e2", "18446744073709551616", "9007199254740992"} {
		if _, err := strictChannelPinID(raw); err == nil {
			t.Errorf("accepted invalid ID %q", raw)
		}
	}
	for _, raw := range []string{"1", "0002", "9007199254740991"} {
		if _, err := strictChannelPinID(raw); err != nil {
			t.Errorf("rejected valid decimal ID %q: %v", raw, err)
		}
	}
}

func TestChannelPinRouteRequiresAuthAndNoStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerChannels(r.Group("/api"), nil)
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/api/channels/1/pin", `{"pinned":true}`, http.StatusServiceUnavailable},
		{"/api/channels/1/pin?ignored=1", `{"pinned":true}`, http.StatusBadRequest},
		{"/api/channels/9007199254740992/pin", `{"pinned":true}`, http.StatusBadRequest},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, tc.path, strings.NewReader(tc.body)))
		if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s status=%d cache=%q body=%s", tc.path, w.Code, w.Header().Get("Cache-Control"), w.Body.String())
		}
	}
}

type pinAPIStep struct {
	contains string
	columns  []string
	values   [][]driver.Value
	err      error
}
type pinAPIScript struct {
	t              *testing.T
	steps          []pinAPIStep
	queries, execs int
}
type pinAPIConnector struct{ script *pinAPIScript }
type pinAPIConn struct{ script *pinAPIScript }
type pinAPIRows struct {
	columns []string
	values  [][]driver.Value
}

func (c pinAPIConnector) Connect(context.Context) (driver.Conn, error) {
	return pinAPIConn{c.script}, nil
}
func (pinAPIConnector) Driver() driver.Driver { return pinAPIDriver{} }

type pinAPIDriver struct{}

func (pinAPIDriver) Open(string) (driver.Conn, error) { return nil, errors.New("unexpected Open") }
func (c pinAPIConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (pinAPIConn) Close() error              { return nil }
func (pinAPIConn) Begin() (driver.Tx, error) { return pinAPITx{}, nil }

type pinAPITx struct{}

func (pinAPITx) Commit() error                                { return nil }
func (pinAPITx) Rollback() error                              { return nil }
func (c pinAPIConn) CheckNamedValue(*driver.NamedValue) error { return nil }
func (c pinAPIConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	s := c.script.next(q, args)
	c.script.queries++
	return pinAPIRows{columns: s.columns, values: s.values}, s.err
}
func (c pinAPIConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	s := c.script.next(q, args)
	c.script.execs++
	if s.err != nil {
		return nil, s.err
	}
	return driver.RowsAffected(1), nil
}
func (s *pinAPIScript) next(q string, args []driver.NamedValue) pinAPIStep {
	s.t.Helper()
	if len(s.steps) == 0 {
		s.t.Fatalf("unexpected SQL: %s args=%#v", q, args)
	}
	step := s.steps[0]
	s.steps = s.steps[1:]
	if !strings.Contains(q, step.contains) {
		s.t.Fatalf("SQL %q does not contain %q", q, step.contains)
	}
	return step
}
func (r pinAPIRows) Columns() []string { return r.columns }
func (r pinAPIRows) Close() error      { return nil }
func (r pinAPIRows) Next(dest []driver.Value) error {
	if len(r.values) == 0 {
		return io.EOF
	}
	copy(dest, r.values[0])
	r.values = r.values[1:]
	return nil
}
func newPinAPIEngine(t *testing.T, steps ...pinAPIStep) (*gin.Engine, *pinAPIScript, string) {
	t.Helper()
	state := &pinAPIScript{t: t, steps: steps}
	sqldb := sql.OpenDB(pinAPIConnector{state})
	t.Cleanup(func() {
		_ = sqldb.Close()
		if len(state.steps) > 0 {
			t.Errorf("%d SQL steps not consumed", len(state.steps))
		}
	})
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqldb}), &gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := auth.New("admin", "correct-horse-battery", "pin-test-signing-secret", time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Use(svc.Middleware())
	registerChannels(r.Group("/api"), &Deps{Channels: storage.NewChannels(db), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	token, _, err := svc.Login("127.0.0.1", "admin", "correct-horse-battery")
	if err != nil {
		t.Fatal(err)
	}
	return r, state, token
}
func pinRequest(r *gin.Engine, token, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/channels/7/pin", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

func TestChannelPinAPIAuthorizedStrictInvalidZeroSQLAndAck(t *testing.T) {
	for _, body := range []string{"", `{}`, `{"pinned":null}`, `{"pinned":true,"pinned":false}`, `{"pinned":true,"bad":0}`, `{"pinned":true} {}`, strings.Repeat(" ", 1025)} {
		r, state, _ := newPinAPIEngine(t)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/api/channels/7/pin", strings.NewReader(body)))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("unauth body=%q status=%d", body, w.Code)
		}
		// Rebuild with auth per invalid request, and assert the DB script remains untouched.
		r2, state2, token := newPinAPIEngine(t)
		w = pinRequest(r2, token, body)
		if w.Code != http.StatusBadRequest || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("invalid body status=%d cache=%q", w.Code, w.Header().Get("Cache-Control"))
		}
		if state2.queries+state2.execs != 0 {
			t.Errorf("invalid request executed SQL: %+v", state2)
		}
		_ = state
	}
}

func TestChannelPinAPIWritesOnlyPinAndReturnsSafeErrors(t *testing.T) {
	for _, tc := range []struct {
		label      string
		step       pinAPIStep
		wantStatus int
		wantBody   string
	}{
		{"success", pinAPIStep{contains: `FOR UPDATE`, columns: []string{"id", "pinned"}, values: [][]driver.Value{{int64(7), nil}}}, http.StatusOK, `{"data":{"id":7,"pinned":true}}`},
		{"missing", pinAPIStep{contains: `FROM "channels"`, columns: []string{"id", "pinned"}, values: nil}, http.StatusNotFound, ""},
		{"db-error", pinAPIStep{contains: `FROM "channels"`, columns: []string{"id", "pinned"}, err: errors.New("secret db detail")}, http.StatusServiceUnavailable, ""},
	} {
		steps := []pinAPIStep{tc.step}
		if tc.label == "success" {
			steps = append(steps, pinAPIStep{contains: `UPDATE "channels"`, err: nil})
		}
		r, state, token := newPinAPIEngine(t, steps...)
		w := pinRequest(r, token, `{"pinned":true}`)
		if w.Code != tc.wantStatus || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s status=%d cache=%q body=%s", tc.label, w.Code, w.Header().Get("Cache-Control"), w.Body.String())
		}
		if tc.wantBody != "" && !strings.Contains(w.Body.String(), tc.wantBody) {
			t.Errorf("%s response %s want %s", tc.label, w.Body.String(), tc.wantBody)
		}
		if strings.Contains(w.Body.String(), "secret db detail") {
			t.Errorf("leaked db error: %s", w.Body.String())
		}
		if tc.label == "success" && state.execs != 1 {
			t.Errorf("pin request executed %d updates", state.execs)
		}
	}
}
