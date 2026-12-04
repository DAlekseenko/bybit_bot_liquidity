package main

import (
	"embed"
	"html/template"
	"net/http"
	"time"

	"bybit_bot_liquidity/internal/momentum/backtest"
)

//go:embed page.html site.css site.js
var siteFiles embed.FS

// reportScreen отдаёт экран и встроенные файлы за той же проверкой доступа, что и API.
func reportScreen(cfg siteConfig, api http.Handler) (http.Handler, error) {
	page, err := template.ParseFS(siteFiles, "page.html")
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/api/v1/performance", api)
	assets := http.FileServerFS(siteFiles)
	mux.Handle("GET /site.css", assets)
	mux.Handle("GET /site.js", assets)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		src, err := backtest.ReadPerformanceSource(r.Context(), cfg.directory, cfg.strategy, cfg.run)
		if err != nil {
			http.Error(w, "Данные прогона недоступны", http.StatusServiceUnavailable)
			return
		}
		view := struct{ Run, Start, End string }{cfg.run, src.Start.UTC().Format(time.RFC3339Nano), src.End.UTC().Format(time.RFC3339Nano)}
		if err := page.ExecuteTemplate(w, "page.html", view); err != nil {
			return
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.URL.Path != "/api/v1/performance" {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "Доступен только GET", http.StatusMethodNotAllowed)
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}
