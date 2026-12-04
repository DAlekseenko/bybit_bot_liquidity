package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/backtest"
	"bybit_bot_liquidity/internal/momentum/data"
	"bybit_bot_liquidity/internal/momentum/history"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// TestFundingCoverageCLI замораживает реальные строки PostgreSQL и повторяет отчёт без базы.
func TestFundingCoverageCLI(t *testing.T) {
	db := testJournal(t)
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(storage.MigrateMomentumPostgres(ctx, db))
	must(storage.RegisterDataset(ctx, db, "testnet", "coverage"))
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	rate, err := model.ParseRate("0.1")
	must(err)
	tx, err := db.BeginTx(ctx, nil)
	must(err)
	defer tx.Rollback()
	key := storage.FundingStream{Environment: "testnet", DatasetID: "coverage", Symbol: "BTCUSDT"}
	page := model.FundingPage{Environment: key.Environment, Source: "bybit_v5", Category: "linear", Symbol: key.Symbol, Endpoint: "https://api-testnet.bybit.com/v5/market/funding/history", StartTime: start, EndTime: end, ServerTime: end, Events: []model.FundingEvent{{FundingTime: start.Add(5*time.Hour + 30*time.Minute), Rate: rate}, {FundingTime: start, Rate: model.Zero()}}}
	must(storage.AppendFundingPage(ctx, tx, key, page))
	must(tx.Commit())
	root := t.TempDir()
	schedule, assumptions, output := filepath.Join(root, "schedule.csv"), filepath.Join(root, "model"), filepath.Join(root, "frozen")
	must(os.WriteFile(schedule, []byte("BTCUSDT,2026-10-01T00:00:00Z\nBTCUSDT,2026-10-01T03:47:00Z\n"), 0600))
	must(os.WriteFile(assumptions, []byte("fixture"), 0600))
	args := []string{"freeze-dataset", "-environment", "testnet", "-dataset", "coverage", "-symbols", "ETHUSDT,HYPEUSDT,BTCUSDT", "-start", "2026-10-01T00:00:00Z", "-end", "2026-10-02T00:00:00Z", "-loaded-at", "2026-10-03T00:00:00Z", "-assumptions", assumptions, "-assumptions-format", "test/v1", "-output", output, "-timeout", "30s", "-funding-schedule", schedule}
	var out bytes.Buffer
	must(run(args, &out, rejectedTransport{t}))
	sha := strings.TrimSpace(out.String())
	t.Setenv("MOMENTUM_POSTGRES_DSN", "")
	args = []string{"freeze-dataset", "funding-coverage", "-input", output, "-environment", "testnet", "-dataset", "coverage", "-sha256", sha}
	out.Reset()
	must(run(args, &out, rejectedTransport{t}))
	var got struct {
		SHA     string `json:"manifest_sha256"`
		Streams []data.FundingEvidenceRow
	}
	must(json.Unmarshal(out.Bytes(), &got))
	if got.SHA != sha || len(got.Streams) != 3 {
		t.Fatalf("report: %+v", got)
	}
	row := got.Streams[0]
	if row.Symbol != "BTCUSDT" || row.Status != "compared" || len(row.Expected) != 2 || len(row.Missing) != 1 || len(row.Unexpected) != 1 || row.Missing[0].Format(time.RFC3339) != "2026-10-01T03:47:00Z" || row.Unexpected[0].Format(time.RFC3339) != "2026-10-01T05:30:00Z" || got.Streams[1].Status != "unknown" || got.Streams[2].Status != "unknown" {
		t.Fatalf("coverage: %+v", got)
	}
	args[len(args)-1] = strings.Repeat("0", 64)
	if err := run(args, io.Discard, rejectedTransport{t}); !errors.Is(err, backtest.ErrFrozenDataset) {
		t.Fatal("неверный pin", err)
	}

	// Проверяем согласованный по SHA, но экономически противоречивый архив.
	sel := data.ManifestSelector{Environment: "testnet", DatasetID: "coverage", SHA256: sha}
	f, err := backtest.LoadFrozenDataset(ctx, os.DirFS(output), sel)
	must(err)
	ev := data.DatasetEvidenceInput{Source: f.Manifest.Source, Range: f.Manifest.Range, HistoricalMargin: data.HistoricalMarginEvidence{Status: "unknown", Reason: "historical_margin_rules_not_supplied"}}
	for _, s := range f.Manifest.Streams {
		r := data.StreamEvidence{Kind: s.Kind, Symbol: s.Symbol, Range: s.Range, IntervalCode: s.IntervalCode, ContentSHA256: s.Content.SHA256, Status: "gap"}
		if s.Kind == "funding" {
			r.Status, r.Reason = "unknown", "expected_funding_schedule_not_supplied"
			if s.Symbol == "BTCUSDT" {
				r.Status, r.Reason = "compared", ""
				r.Funding = &data.FundingComparisonEvidence{Expected: row.Expected, Coverage: model.FundingCoverage{}}
			}
		}
		ev.Streams = append(ev.Streams, r)
	}
	raw, h, err := data.EncodeDatasetEvidence(ev)
	must(err)
	f.Artifacts[h] = raw
	ref := data.ManifestArtifact{Format: data.DatasetEvidenceFormat, SHA256: h}
	delete(f.Artifacts, f.Manifest.MarginEvidence.SHA256)
	f.Manifest.MarginEvidence = ref
	for i := range f.Manifest.Streams {
		f.Manifest.Streams[i].Coverage = ref
	}
	manifest, wrong, err := data.EncodeManifest(f.Manifest)
	must(err)
	bad := filepath.Join(root, "bad")
	must(os.MkdirAll(filepath.Join(bad, "objects"), 0700))
	for hash, payload := range f.Artifacts {
		must(os.WriteFile(filepath.Join(bad, "objects", hash+".bin"), payload, 0600))
	}
	must(os.WriteFile(filepath.Join(bad, "manifest.json"), manifest, 0600))
	args[3], args[len(args)-1] = bad, wrong
	out.Reset()
	if err := run(args, &out, rejectedTransport{t}); !errors.Is(err, data.ErrDatasetEvidence) || out.Len() != 0 {
		t.Fatal("противоречивое сравнение", err, out.String())
	}
	// Старый непрозрачный формат не получает результата нового сравнения.
	for i := range f.Manifest.Streams {
		f.Manifest.Streams[i].Coverage.Format = "legacy/coverage-v1"
	}
	manifest, old, err := data.EncodeManifest(f.Manifest)
	must(err)
	must(os.WriteFile(filepath.Join(bad, "manifest.json"), manifest, 0600))
	args[len(args)-1] = old
	out.Reset()
	must(run(args, &out, rejectedTransport{t}))
	must(json.Unmarshal(out.Bytes(), &got))
	if got.SHA != old || len(got.Streams) != 3 {
		t.Fatal("старый архив не прочитан")
	}
	for _, r := range got.Streams {
		if r.Status != "unknown" || r.Reason != "opaque_coverage_format" {
			t.Fatal("неверная классификация старого архива", r)
		}
	}

}

// TestFundingScheduleInvalid отклоняет пустой, повторный и не принадлежащий окну ввод.
func TestFundingScheduleInvalid(t *testing.T) {
	start := time.Unix(0, 0).UTC()
	req := history.FreezeRequest{Symbols: []string{"BTCUSDT"}, Range: data.ManifestRange{Start: start, End: start.Add(time.Hour)}}
	file := filepath.Join(t.TempDir(), "schedule")
	for _, s := range []string{"", "BTCUSDT", "BTCUSDT,1970-01-01T01:00:00Z", "BTCUSDT,1970-01-01T00:00:00.0001Z", "FOREIGNUSDT,1970-01-01T00:00:00Z", "BTCUSDT,1970-01-01T00:00:00Z\nBTCUSDT,1970-01-01T00:00:00Z"} {
		if err := os.WriteFile(file, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readFundingSchedule(file, req); !errors.Is(err, history.ErrHistoryCaptureArgument) {
			t.Fatal("расписание принято", s, err)
		}
	}
}
