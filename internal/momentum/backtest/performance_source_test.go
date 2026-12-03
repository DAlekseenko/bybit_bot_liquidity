package backtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
)

// performanceCorpus публикует полный журнал реального replay штатным writer.
func performanceCorpus(t *testing.T) (BaselineReplayInput, BaselineReplayResult, ReplayBundle, string) {
	t.Helper()
	input, result := bundleFixture(t)
	// Нулевая позиция при первой оценке даёт нулевую проводку при любой ставке.
	first := &result.Points[0].Cycle.Prepared.Cutoff.FundingPostings[0]
	if !sameApplyDecimal(first.Position.Quantity, model.Zero()) || !sameApplyDecimal(first.CashDeltaUSDT, model.Zero()) {
		t.Fatal("fixture position")
	}
	first.Assessment.Event.Rate, _ = model.ParseCanonicalRatio("1", "3")
	bundle, err := BuildReplayBundle(input, result, "local/test")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "run")
	if err := WriteReplayBundle(t.Context(), dir, bundle); err != nil {
		t.Fatal(err)
	}
	return input, result, bundle, dir
}

// TestReadPerformanceSource сверяет точную арифметику, происхождение и хронологию одного прогона.
func TestReadPerformanceSource(t *testing.T) {
	in, result, bundle, dir := performanceCorpus(t)
	src, err := ReadPerformanceSource(t.Context(), dir, in.Config.Values().StrategyID, result.Identity.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var manifest replayRunManifest
	if !canonicalJSON(bundle.files["run.json"], &manifest) {
		t.Fatal("manifest")
	}
	if src.Mode != "backtest" || src.StrategyID != in.Config.Values().StrategyID || src.RunID != result.Identity.RunID || src.DatasetID != in.Dataset.Manifest.Source.DatasetID ||
		src.SourceEnvironment != in.Dataset.Manifest.Source.Environment || !src.SourceLoadedAt.Equal(in.Dataset.Manifest.LoadedAt) || src.JournalSHA256 != manifest.JournalSHA256 ||
		src.ConfigSHA256 != result.Identity.ConfigSHA256 || src.ModelSHA256 != result.Identity.ModelSHA256 || src.DatasetSHA256 != result.Identity.DatasetSHA256 ||
		!src.Start.Equal(in.Start) || !src.End.Equal(in.End) || src.FundingCoverage != "unknown" ||
		len(src.Equity) != manifest.Counts.EquitySampleCount || len(src.Fills) != manifest.Counts.SimulatedFillCount || len(src.Funding) != manifest.Counts.FundingAssessmentCount {
		t.Fatal("source mismatch")
	}
	first := src.Funding[0]
	n, d, err := first.Rate.CanonicalRatio()
	if err != nil || n != "1" || d != "3" || first.Role != "funding" || src.Equity[0].Order != 0 || src.Equity[0].Role != "initial" ||
		!src.Equity[0].At.Equal(first.At) || first.Order >= src.Equity[1].Order || src.Equity[1].Role != "pretrade" ||
		!src.Fills[0].At.Equal(first.At) || src.Fills[0].Order <= src.Equity[1].Order || src.Fills[0].Order >= src.Equity[2].Order {
		t.Fatal("lost same-hour order or ratio")
	}
	fill := src.Fills[0]
	fact := result.Points[0].Cycle.Batch.Postings[0]
	if fill.ExecutionID != fact.Fill.ExecutionID || fill.Symbol != fact.Fill.Symbol || fill.Side != fact.Fill.Side || !sameApplyDecimal(fill.Quantity, fact.Fill.Quantity) ||
		!sameApplyDecimal(fill.FeeUSDT, fact.Fill.FeeUSDT) || !sameApplyDecimal(fill.ExecutionPrice, fact.Fill.ExecutionPrice) || !sameApplyDecimal(fill.RealizedPnLUSDT, fact.RealizedPnLUSDT) {
		t.Fatal("fill mismatch")
	}
}

// performanceChecksums пересчитывает каталог для тестов несогласованных внутренних pins.
func performanceChecksums(t *testing.T, dir string) {
	t.Helper()
	var sums strings.Builder
	for _, name := range replayFileNames() {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&sums, "%s  %s\n", journalDigest(raw), name)
	}
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums.String()), 0600); err != nil {
		t.Fatal(err)
	}
}

// TestPerformanceSourceRefusals требует пустой результат для неполного, чужого или противоречивого bundle.
func TestPerformanceSourceRefusals(t *testing.T) {
	in, result, bundle, _ := performanceCorpus(t)
	strategy, id := in.Config.Values().StrategyID, result.Identity.RunID
	for _, name := range []string{"cancel", "other strategy", "other run", "missing", "extra", "symlink", "directory link", "oversize", "checksum", "run pin", "funding coverage", "journal role", "journal amount", "journal order", "journal economics"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "run")
			if err := WriteReplayBundle(t.Context(), dir, bundle); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wantStrategy, wantID := strategy, id
			write := func(file string, b []byte) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, file), b, 0600); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			switch name {
			case "cancel":
				cancel()
			case "other strategy":
				wantStrategy = "other"
			case "other run":
				wantID = strings.Repeat("a", 64)
			case "missing":
				err = os.Remove(filepath.Join(dir, "run.json"))
			case "extra":
				write("extra", []byte("x"))
			case "symlink":
				p := filepath.Join(dir, "config.json")
				outside := filepath.Join(filepath.Dir(dir), "config.json")
				err = os.Rename(p, outside)
				if err == nil {
					err = os.Symlink(outside, p)
				}
			case "directory link":
				link := dir + ".link"
				err = os.Symlink(dir, link)
				dir = link
			case "oversize":
				err = os.Truncate(filepath.Join(dir, "journal.json"), (128<<20)+1)
			case "checksum":
				write("SHA256SUMS", []byte("wrong"))
			case "run pin", "funding coverage":
				var run replayRunManifest
				if !canonicalJSON(bundle.files["run.json"], &run) {
					t.Fatal("manifest")
				}
				if name == "run pin" {
					run.SimulationModelSHA256 = strings.Repeat("a", 64)
				} else {
					run.ExpectedFundingCoverage = "complete"
				}
				b, _ := json.Marshal(run)
				write("run.json", b)
				performanceChecksums(t, dir)
			default:
				var raw []byte
				switch name {
				case "journal role":
					raw = bytes.Replace(bundle.files["journal.json"], []byte(`"Role":"pretrade"`), []byte(`"Role":"hourly"`), 1)
				case "journal amount":
					raw = bytes.Replace(bundle.files["journal.json"], []byte(`"numerator":"1","denominator":"3"`), []byte(`"numerator":"2","denominator":"6"`), 1)
				case "journal economics":
					raw = bytes.Replace(bundle.files["journal.json"], []byte(`"FeeUSDT":{"numerator":"0","denominator":"1"}`), []byte(`"FeeUSDT":{"numerator":"3","denominator":"1"}`), 1)
				case "journal order":
					raw = bytes.Replace(bundle.files["journal.json"], []byte(`"Role":"terminal"`), []byte(`"Role":"initial"`), 1)
				}
				if bytes.Equal(raw, bundle.files["journal.json"]) {
					t.Fatal("unchanged fixture")
				}
				write("journal.json", raw)
				var run replayRunManifest
				if !canonicalJSON(bundle.files["run.json"], &run) {
					t.Fatal("manifest")
				}
				run.JournalSHA256 = journalDigest(raw)
				b, _ := json.Marshal(run)
				write("run.json", b)
				performanceChecksums(t, dir)
			}
			if err != nil {
				t.Fatal(err)
			}
			output, err := ReadPerformanceSource(ctx, dir, wantStrategy, wantID)
			if err == nil || !reflect.DeepEqual(output, PerformanceSource{}) || name == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatal("unexpected partial data", err)
			}
		})
	}
}

// TestPerformanceNextMonday проверяет канонический первый час без цикла и пустые fills.
func TestPerformanceNextMonday(t *testing.T) {
	in := runnerFixture(t, "next_monday", "")
	in.Start = in.Start.Add(time.Hour)
	in.End = in.Start.Add(2 * time.Hour)
	result, err := ReplayBaseline(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := BuildReplayBundle(in, result, "audit/test")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "run")
	if err := WriteReplayBundle(t.Context(), dir, bundle); err != nil {
		t.Fatal(err)
	}
	src, err := ReadPerformanceSource(t.Context(), dir, in.Config.Values().StrategyID, result.Identity.RunID)
	if err != nil || len(src.Fills) != 0 || len(src.Equity) != 4 || src.Equity[1].Role != "hourly" || src.Equity[3].Role != "terminal" {
		t.Fatal(src.Equity, err)
	}
}
