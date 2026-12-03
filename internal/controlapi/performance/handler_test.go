package performance

import (
	"archive/zip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/controlapi/auth"
	"bybit_bot_liquidity/internal/momentum/backtest"
	"bybit_bot_liquidity/internal/momentum/model"
)

const run = "5af7d48ea42673847d2e953073a4288816ae2fba545627e11af1eb4f2bc85d6b"
const endpoint = "/api/v1/performance?mode=backtest&run=" + run + "&from=2025-07-07T00:00:00Z&to=2025-07-07T01:00:00Z"

type identityKey struct{}

// grant создаёт ранее аутентифицированного участника с одним точным разрешением.
func grant(t *testing.T, env auth.Environment, id string) auth.Principal {
	t.Helper()
	p, err := auth.NewServicePrincipal("report", "request", []auth.Grant{{Role: auth.RoleRead, ScopeType: auth.ScopeRun, Scope: auth.Scope{StrategyID: "momentum-v1", Environment: env, RunID: &id}}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// config подключает только серверный контекст, часы и каталог тестового прогона.
func config(dir string, now time.Time) Config {
	return Config{StrategyID: "momentum-v1", Directories: map[string]string{run: dir}, Now: func() time.Time { return now }, MaxSourceAge: time.Hour,
		Principal: func(ctx context.Context) (auth.Principal, bool) {
			p, ok := ctx.Value(identityKey{}).(auth.Principal)
			return p, ok
		}}
}

// request подменяет HTTP-транспорт и пытается заявить полномочия через заголовок.
func request(t *testing.T, h http.Handler, p *auth.Principal, method, path string, want int) map[string]any {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("X-Principal", "admin")
	req.AddCookie(&http.Cookie{Name: "role", Value: "admin"})
	if p != nil {
		req = req.WithContext(context.WithValue(req.Context(), identityKey{}, *p))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != want || w.Header().Get("Cache-Control") != "private, no-store" || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	if w.Code == 405 && w.Header().Get("Allow") != "GET" {
		t.Fatal(w.Header())
	}
	var v map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestHTTPPolicyAndValidation проверяет авторизацию, область и синтаксис до чтения.
func TestHTTPPolicyAndValidation(t *testing.T) {
	cfg := config(filepath.Join(t.TempDir(), "missing"), time.Now())
	h, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	allowed := grant(t, auth.EnvironmentBacktest, run)
	other := grant(t, auth.EnvironmentBacktest, strings.Repeat("0", 64))
	invalid := auth.Principal{}
	for _, tc := range []struct {
		p            *auth.Principal
		method, path string
		status       int
	}{
		{nil, "GET", endpoint, 401}, {&invalid, "GET", endpoint, 401}, {&other, "GET", endpoint, 403},
		{&allowed, "DELETE", endpoint, 405}, {&allowed, "GET", "/other", 404},
		{&allowed, "GET", endpoint + "&role=admin", 400}, {&allowed, "GET", endpoint + "&mode=paper", 400},
		{&allowed, "GET", strings.Replace(endpoint, run, "../secret", 1), 400},
		{&allowed, "GET", strings.Replace(endpoint, "from=", "start=", 1), 400},
		{&allowed, "GET", strings.Replace(endpoint, "01:00:00Z", "invalid", 1), 400},
		{&allowed, "GET", strings.Replace(endpoint, "T00:", "T02:", 1), 400},
		{&allowed, "GET", strings.Replace(endpoint, "mode=backtest", "mode=live", 1), 400},
		{&allowed, "GET", endpoint, 503},
	} {
		request(t, h, tc.p, tc.method, tc.path, tc.status)
	}
}

// TestHTTPPublishedReplay проверяет полный ответ на журнале воспроизводимого часового прогона.
func TestHTTPPublishedReplay(t *testing.T) {
	a, err := zip.OpenReader("../../momentum/report/testdata/replay-period.zip")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	dir := t.TempDir()
	if err = os.CopyFS(dir, a); err != nil {
		t.Fatal(err)
	}
	s, err := backtest.ReadPerformanceSource(t.Context(), dir, "momentum-v1", run)
	if err != nil {
		t.Fatal(err)
	}
	now := s.SourceLoadedAt.Add(time.Hour)
	cfg := config(dir, now)
	cfg.Now = func() time.Time { return now }
	h, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	delete(cfg.Directories, run)
	p := grant(t, auth.EnvironmentBacktest, run)
	v := request(t, h, &p, "GET", endpoint, 200)
	source := v["source"].(map[string]any)
	eq := v["equity"].(map[string]any)
	initial := eq["initial"].(map[string]any)["equity_usdt"].(map[string]any)
	if initial["numerator"] != "9000" || initial["denominator"] != "1" || len(eq["observations"].([]any)) != 2 || source["stale"] != false || source["source_loaded_at"] != s.SourceLoadedAt.Format(time.RFC3339Nano) {
		t.Fatal(v)
	}
	if v["scope"].(map[string]any)["run"] != run || v["period"].(map[string]any)["from"] != "2025-07-07T00:00:00Z" || len(v["simulated_fills"].(map[string]any)["observations"].([]any)) != 3 {
		t.Fatal(v)
	}
	for _, k := range []string{"fees_usdt", "observed_funding_usdt", "hourly_drawdown", "pnl_usdt", "return_ratio"} {
		if v[k].(map[string]any)["value"] == nil {
			t.Fatal(k, v)
		}
	}
	if f := v["funding_usdt"].(map[string]any); f["value"] != nil || f["reason"] == "" {
		t.Fatal(f)
	}
	gap := strings.NewReplacer("T00:00:00Z", "T00:10:00Z", "T01:00:00Z", "T00:20:00Z").Replace(endpoint)
	v = request(t, h, &p, "GET", gap, 200)
	if v["equity"].(map[string]any)["reason"] != "no_hourly_samples" || v["hourly_drawdown"].(map[string]any)["value"] != nil || len(v["simulated_fills"].(map[string]any)["observations"].([]any)) != 0 {
		t.Fatal(v)
	}
	now = now.Add(time.Nanosecond)
	v = request(t, h, &p, "GET", strings.Replace(endpoint, "T01:", "T00:", 1), 200)
	if v["source"].(map[string]any)["stale"] != true || v["pnl_usdt"].(map[string]any)["reason"] != "empty_period" || v["pnl_usdt"].(map[string]any)["value"] != nil {
		t.Fatal(v)
	}
	for _, mode := range []auth.Environment{auth.EnvironmentPaper, auth.EnvironmentTestnet} {
		principal := grant(t, mode, run)
		request(t, h, &principal, "GET", strings.Replace(endpoint, "backtest", strings.ToLower(string(mode)), 1), 503)
	}
	now = s.SourceLoadedAt.Add(-time.Second)
	request(t, h, &p, "GET", endpoint, 503)
	now = s.SourceLoadedAt
	if err = os.WriteFile(filepath.Join(dir, "journal.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	v = request(t, h, &p, "GET", endpoint, 503)
	if len(v) != 1 || v["error"] != "source_unavailable" {
		t.Fatal(v)
	}
}

// TestExactRatioAndRegistry проверяет дробный знаменатель и допустимые каталоги.
func TestExactRatioAndRegistry(t *testing.T) {
	d, err := model.ParseCanonicalRatio("1", "3")
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(wireAmount(d))
	if err != nil || string(b) != `{"numerator":"1","denominator":"3"}` {
		t.Fatal(string(b), err)
	}
	if _, err = NewHandler(config("relative", time.Now())); err == nil {
		t.Fatal("relative directory")
	}
	cfg := config(t.TempDir(), time.Now())
	cfg.MaxSourceAge = 0
	if _, err = NewHandler(cfg); err == nil {
		t.Fatal("missing freshness policy")
	}
}
