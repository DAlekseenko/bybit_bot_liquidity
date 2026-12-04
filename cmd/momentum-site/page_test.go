package main

import (
	"archive/zip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// TestPrivatePortfolioScreen проверяет HTML и статические ресурсы за общим доступом и сравнивает экранный источник с JSON.
func TestPrivatePortfolioScreen(t *testing.T) {
	const runID = "5af7d48ea42673847d2e953073a4288816ae2fba545627e11af1eb4f2bc85d6b"
	z, err := zip.OpenReader("../../internal/momentum/report/testdata/replay-period.zip")
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	dir := t.TempDir()
	if err = os.CopyFS(dir, z); err != nil {
		t.Fatal(err)
	}
	h, err := privateReport(siteConfig{strategy: "momentum-v1", run: runID, directory: dir, maxAge: time.Hour}, "screen-fixture")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/", "/site.css", "/site.js", "/api/v1/performance"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != 401 || strings.Contains(w.Body.String(), runID) {
			t.Fatal(path, w.Code)
		}
	}
	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.SetBasicAuth("operator", "screen-fixture")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, method := range []string{http.MethodHead, http.MethodPost} {
		r := httptest.NewRequest(method, "/site.js", nil)
		r.SetBasicAuth("operator", "screen-fixture")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 405 || w.Header().Get("Allow") != "GET" {
			t.Fatal(method, w.Code)
		}
	}
	page := get("/")
	if page.Code != 200 || !strings.Contains(page.Body.String(), "Статистика портфеля") || !strings.Contains(page.Body.String(), runID) ||
		!strings.Contains(page.Body.String(), `data-start="2025-07-07T00:00:00Z"`) || !strings.Contains(page.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatal("invalid screen", page.Code)
	}
	for _, path := range []string{"/site.css", "/site.js"} {
		if w := get(path); w.Code != 200 || w.Body.Len() == 0 || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatal(path, w.Code)
		}
	}
	for _, path := range []string{"/unlisted", "/page.html", "/objects/", "/site.js/extra"} {
		if w := get(path); w.Code != 404 {
			t.Fatal(path, w.Code)
		}
	}
	url := "/api/v1/performance?mode=backtest&run=" + runID + "&from=2025-07-07T00:00:00Z&to=2025-07-07T01:00:00Z"
	body := get(url)
	var data struct {
		Scope   struct{ Run string }
		Equity  struct{ Observations []json.RawMessage }
		Funding struct {
			Available bool
			Reason    string
		} `json:"funding_usdt"`
	}
	if body.Code != 200 || json.Unmarshal(body.Body.Bytes(), &data) != nil || data.Scope.Run != runID || len(data.Equity.Observations) == 0 || data.Funding.Available || data.Funding.Reason == "" {
		t.Fatal("report mismatch", body.Code)
	}
	if w := get(strings.Replace(url, "backtest", "testnet", 1)); w.Code != 403 {
		t.Fatal("mode isolation", w.Code)
	}
}
