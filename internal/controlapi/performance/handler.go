// Package performance выдаёт статистику одного разрешённого модельного прогона.
package performance

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"bybit_bot_liquidity/internal/controlapi/auth"
	"bybit_bot_liquidity/internal/momentum/backtest"
	"bybit_bot_liquidity/internal/momentum/report"
)

// Config задаёт доверенные зависимости сервера. Directories индексируется идентификатором запуска.
type Config struct {
	StrategyID   string
	Directories  map[string]string
	Principal    func(context.Context) (auth.Principal, bool)
	Now          func() time.Time
	MaxSourceAge time.Duration
}

type handler struct{ cfg Config }

// NewHandler фиксирует реестр и политику свежести до первого HTTP-запроса.
func NewHandler(cfg Config) (http.Handler, error) {
	if strings.TrimSpace(cfg.StrategyID) != cfg.StrategyID || cfg.StrategyID == "" || cfg.Now == nil || cfg.Principal == nil || cfg.MaxSourceAge <= 0 {
		return nil, errors.New("invalid performance configuration")
	}
	cfg.Directories = maps.Clone(cfg.Directories)
	for run, dir := range cfg.Directories {
		if !validRun(run) || !filepath.IsAbs(dir) {
			return nil, errors.New("invalid performance registry")
		}
	}
	return handler{cfg}, nil
}

// validRun проверяет канонический SHA-256, применяемый для идентичности запуска.
func validRun(id string) bool {
	if len(id) != 64 || id != strings.ToLower(id) {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// reject отправляет только фиксированный код ошибки без внутренних путей и причин отказа.
func reject(w http.ResponseWriter, code int, reason string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": reason})
}

// ServeHTTP аутентифицирует запрос из серверного контекста и читает источник после авторизации.
func (h handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.Path != "/api/v1/performance" {
		reject(w, 404, "not_found")
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		reject(w, 405, "method_not_allowed")
		return
	}
	principal, ok := h.cfg.Principal(r.Context())
	if !ok || principal.Kind() == "" {
		reject(w, 401, "unauthenticated")
		return
	}
	env, id, from, to, ok := parseQuery(r)
	if !ok {
		reject(w, 400, "invalid_request")
		return
	}
	_, err := principal.Authorize("get_performance", auth.Scope{StrategyID: h.cfg.StrategyID, Environment: env, RunID: &id})
	if err != nil {
		reject(w, 403, "forbidden")
		return
	}
	dir, ok := h.cfg.Directories[id]
	if env != auth.EnvironmentBacktest || !ok {
		reject(w, 503, "source_unavailable")
		return
	}
	src, err := backtest.ReadPerformanceSource(r.Context(), dir, h.cfg.StrategyID, id)
	if err != nil {
		reject(w, 503, "source_unavailable")
		return
	}
	now := h.cfg.Now().UTC()
	if now.IsZero() || src.SourceLoadedAt.After(now) {
		reject(w, 503, "source_unavailable")
		return
	}
	p, err := report.ProjectPerformancePeriod(src, from, to)
	if err != nil {
		reject(w, 503, "source_unavailable")
		return
	}
	body, err := json.Marshal(view(p, now.Sub(src.SourceLoadedAt) > h.cfg.MaxSourceAge))
	if err != nil || r.Context().Err() != nil {
		reject(w, 503, "source_unavailable")
		return
	}
	_, _ = w.Write(body)
}

// parseQuery принимает ровно четыре параметра запроса и приводит период к UTC.
func parseQuery(r *http.Request) (auth.Environment, string, time.Time, time.Time, bool) {
	var zero time.Time
	if len(r.URL.RawQuery) > 4096 || r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
		return "", "", zero, zero, false
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q) != 4 {
		return "", "", zero, zero, false
	}
	for _, key := range []string{"mode", "run", "from", "to"} {
		if len(q[key]) != 1 {
			return "", "", zero, zero, false
		}
	}
	var env auth.Environment
	switch q.Get("mode") {
	case "backtest":
		env = auth.EnvironmentBacktest
	case "paper":
		env = auth.EnvironmentPaper
	case "testnet":
		env = auth.EnvironmentTestnet
	default:
		return "", "", zero, zero, false
	}
	id := q.Get("run")
	from, a := time.Parse(time.RFC3339Nano, q.Get("from"))
	to, b := time.Parse(time.RFC3339Nano, q.Get("to"))
	return env, id, from.UTC(), to.UTC(), validRun(id) && a == nil && b == nil && !from.IsZero() && !to.IsZero() && !to.Before(from)
}
