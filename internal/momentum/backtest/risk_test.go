package backtest

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/data"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/risk"
)

// TestReplayRiskStudy сравнивает обычный replay с остановленным и фиксирует границы порога.
func TestReplayRiskStudy(t *testing.T) {
	input := runnerFixture(t, "now", "")
	base, err := ReplayBaseline(t.Context(), input)
	timelineRequire(t, err)
	active, err := ReplayRiskStudy(t.Context(), input, amount(t, "0"))
	timelineRequire(t, err)
	if active.Control != risk.ModeActive || active.FirstStop != nil || active.Skipped != 0 || active.Cycles != 2 || active.SourceRunID != base.Identity.RunID ||
		!sameApplyDecimal(active.FinalEquity.value, base.Points[len(base.Points)-1].Accounting.EquityUSDT) {
		t.Fatalf("отличие от обычного replay %+v", active)
	}
	stop, err := ReplayRiskStudy(t.Context(), input, amount(t, "9000"))
	timelineRequire(t, err)
	if stop.FirstStop == nil || !stop.FirstStop.Equal(input.Start) || stop.Skipped != 2 || stop.Cycles != 0 || stop.Control != risk.ModeHalted ||
		stop.Observations != len(base.Points) || stop.StudyID == active.StudyID || stop.StudyID == stop.SourceRunID || stop.Liquidation != "unavailable" {
		t.Fatalf("граница срабатывания %+v", stop)
	}
	assertDecimal(t, stop.StopEquity.value, "9000")
	assertDecimal(t, stop.FinalEquity.value, "9000")
	again, err := ReplayRiskStudy(t.Context(), input, amount(t, "9000.00"))
	timelineRequire(t, err)
	a, err := json.Marshal(stop)
	timelineRequire(t, err)
	b, err := json.Marshal(again)
	timelineRequire(t, err)
	if !bytes.Equal(a, b) {
		t.Fatal("повторный эксперимент изменился")
	}
	for i, stream := range input.Dataset.Manifest.Streams {
		if stream.Kind == "mark" && stream.Symbol == "BTCUSDT" {
			content, err := data.DecodeMarkPriceContent(input.Dataset.Artifacts[stream.Content.SHA256])
			timelineRequire(t, err)
			content.Rows = append(content.Rows[:5], content.Rows[6:]...)
			raw, hash, err := data.EncodeMarkPriceContent(content)
			timelineRequire(t, err)
			input.Dataset.Artifacts[hash] = raw
			input.Dataset.Manifest.Streams[i].Content.SHA256 = hash
			break
		}
	}
	input.Config = runnerPolicy(t, input.Dataset, "now")
	input.Model = constructSimulation(t, input.Config, input.Dataset.Manifest, input.Model.Parameters())
	if invalid, err := ReplayRiskStudy(t.Context(), input, amount(t, "9000")); !errors.Is(err, ErrMarketTape) || !reflect.DeepEqual(invalid, RiskStudyResult{}) {
		t.Fatalf("пропуск mark не заблокировал результат: %v", err)
	}
}

// TestRiskStudyWeeklyStress проверяет реальное открытие 5x, затем funding, оценку и отказ от нового цикла.
func TestRiskStudyWeeklyStress(t *testing.T) {
	in := runnerFixture(t, "now", "late equity")
	cfg := in.Config.Values()
	cfg.Profile, cfg.Leverage = "isolated_weekly_reset", 5
	raw, err := json.Marshal(cfg)
	timelineRequire(t, err)
	in.Config, err = config.Parse(raw)
	timelineRequire(t, err)
	in.Model, err = NewSimulationModel(in.Config, in.Dataset.Manifest, in.Model.Parameters())
	timelineRequire(t, err)
	got, err := ReplayRiskStudy(t.Context(), in, model.Zero())
	timelineRequire(t, err)
	if got.Leverage != 5 || got.Cycles != 1 || got.Skipped != 1 || got.FirstStop == nil || !got.FirstStop.Equal(in.Start.Add(168*time.Hour)) {
		t.Fatalf("стресс 5x %+v", got)
	}
	if c, err := got.StopEquity.value.Cmp(model.Zero()); err != nil || c >= 0 {
		t.Fatal("не учтено списание funding до reset")
	}
}

// TestRiskStudyKeepsHalt проверяет восстановление equity и sticky HALT на следующем срезе.
func TestRiskStudyKeepsHalt(t *testing.T) {
	s := riskStudy{threshold: amount(t, "10"), result: RiskStudyResult{Control: risk.ModeActive}}
	at := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	for n, amountText := range []string{"10.000000000000000001", "9.999999999999999999", "20"} {
		value := AccountingResult{AsOf: at.Add(time.Duration(n) * time.Hour), EquityUSDT: amount(t, amountText)}
		blocked, err := s.observe(value, time.Hour, true)
		if err != nil || blocked != (n > 0) {
			t.Fatalf("шаг %d, блокировка %v, ошибка %v", n, blocked, err)
		}
	}
	if s.result.Cycles != 1 || s.result.Skipped != 2 || s.result.FirstStop == nil || !s.result.FirstStop.Equal(at.Add(time.Hour)) {
		t.Fatalf("результат остановки %+v", s.result)
	}
}
