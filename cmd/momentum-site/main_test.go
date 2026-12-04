package main

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

const fixtureRun = "5af7d48ea42673847d2e953073a4288816ae2fba545627e11af1eb4f2bc85d6b"

// TestPrivateSiteListener проверяет реальный локальный HTTP, фиксированный grant и завершение listener.
func TestPrivateSiteListener(t *testing.T) {
	z, err := zip.OpenReader("../../internal/momentum/report/testdata/replay-period.zip")
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	dir := t.TempDir()
	if err = os.CopyFS(dir, z); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	done := make(chan error, 1)
	go func() {
		err := serve(ctx, []string{"-listen", "127.0.0.1:0", "-strategy", "momentum-v1", "-run", fixtureRun, "-report-dir", dir, "-max-source-age", "24h"}, "fixture-access", writer)
		writer.CloseWithError(err)
		done <- err
	}()
	url, err := bufio.NewReader(reader).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(url)
	api := "/api/v1/performance?mode=backtest&run=" + fixtureRun + "&from=2025-07-07T00:00:00Z&to=2025-07-07T01:00:00Z"
	for _, tc := range []struct {
		path, pass string
		status     int
	}{{api, "", 401}, {"/", "typo", 401}, {api, "fixture-access", 200}, {strings.Replace(api, fixtureRun, strings.Repeat("a", 64), 1), "fixture-access", 403}, {strings.Replace(api, "backtest", "paper", 1), "fixture-access", 403}} {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, base+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("X-Principal", "admin")
		if tc.pass != "" {
			r.SetBasicAuth("operator", tc.pass)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != tc.status || resp.Header.Get("Cache-Control") != "private, no-store" || strings.Contains(string(raw), "fixture-access") {
			t.Fatal(tc.status, resp.StatusCode, err)
		}
		if tc.status == 401 && !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic ") {
			t.Fatal("missing challenge")
		}
		if tc.status == 200 {
			var report struct {
				Scope  struct{ Run, Mode string }
				Equity struct{ Observations []json.RawMessage }
			}
			if json.Unmarshal(raw, &report) != nil || report.Scope.Run != fixtureRun || report.Scope.Mode != "backtest" || len(report.Equity.Observations) == 0 {
				t.Fatal("unexpected report")
			}
		}
	}
	cancel()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("listener did not stop")
	}
}

// TestPrivateSiteGuards исключает внешний bind, ошибочную область и пароль по умолчанию.
func TestPrivateSiteGuards(t *testing.T) {
	for _, addr := range []string{":8090", "0.0.0.0:8090", "[::]:8090", "localhost:8090", "192.168.1.1:8090"} {
		if _, err := parseSite([]string{"-listen", addr}); err == nil {
			t.Fatal(addr)
		}
	}
	cfg := siteConfig{strategy: "momentum-v1", run: fixtureRun, directory: t.TempDir(), maxAge: time.Hour}
	if _, err := privateReport(cfg, ""); err == nil {
		t.Fatal("empty password")
	}
	cfg.directory = "relative"
	if _, err := privateReport(cfg, "fixture-access"); err == nil {
		t.Fatal("relative directory")
	}
}
