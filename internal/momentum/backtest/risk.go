package backtest

import (
	"context"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/risk"
)

// RiskStudyResult описывает наблюдавшиеся часовые значения и эффект остановки виртуального цикла.
type RiskStudyResult struct {
	StudyID      string         `json:"study_id"`
	SourceRunID  string         `json:"source_run_id"`
	DatasetHash  string         `json:"dataset_sha256"`
	ConfigHash   string         `json:"config_sha256"`
	ModelHash    string         `json:"model_sha256"`
	Start        time.Time      `json:"start"`
	End          time.Time      `json:"end"`
	Leverage     int            `json:"leverage"`
	Threshold    string         `json:"equity_stop_usdt"`
	FirstStop    *time.Time     `json:"first_observed_stop_utc,omitempty"`
	StopEquity   *journalAmount `json:"observed_stop_equity_usdt,omitempty"`
	FinalEquity  journalAmount  `json:"final_equity_usdt"`
	Control      risk.Mode      `json:"final_control"`
	Cycles       int            `json:"executed_cycles"`
	Skipped      int            `json:"blocked_cycles"`
	Observations int            `json:"observations"`
	Margin       string         `json:"historical_margin"`
	Liquidation  string         `json:"liquidation"`
}

// riskStudy хранит только состояние текущего виртуального запуска.
type riskStudy struct {
	threshold model.Decimal
	result    RiskStudyResult
}

// ReplayRiskStudy испытывает явный общий стоп на тех же входах, что и обычный offline replay.
func ReplayRiskStudy(ctx context.Context, input BaselineReplayInput, threshold model.Decimal) (RiskStudyResult, error) {
	text, err := threshold.WireDecimal()
	if err != nil {
		return RiskStudyResult{}, err
	}
	study := riskStudy{threshold: threshold, result: RiskStudyResult{Control: risk.ModeActive, Threshold: text,
		Leverage: input.Config.Values().Leverage, Margin: "unavailable", Liquidation: "unavailable"}}
	run, err := replayWithRisk(ctx, input, &study)
	if err != nil {
		return RiskStudyResult{}, err
	}
	r, id := &study.result, run.Identity
	r.SourceRunID, r.ConfigHash, r.ModelHash, r.DatasetHash = id.RunID, id.ConfigSHA256, id.ModelSHA256, id.DatasetSHA256
	r.Start, r.End = id.Start, id.End
	r.StudyID = baselineIdentity([]string{"momentum/hourly-equity-stop/v1", id.RunID, text})
	return *r, nil
}

// observe проверяет свежую post-funding equity до ребалансировки и запоминает первый HALT.
func (s *riskStudy) observe(v AccountingResult, maxAge time.Duration, scheduled bool) (bool, error) {
	params := risk.Params{MaxSnapshotAge: maxAge, EquityStop: risk.EquityStop{Enabled: true, Threshold: s.threshold}}
	equity := risk.EquitySnapshot{ObservedAt: v.AsOf, EquityUSDT: v.EquityUSDT, DataFresh: true}
	d, err := risk.Evaluate(params, risk.Input{Mode: s.result.Control, Equity: &equity, Now: v.AsOf})
	if err != nil {
		return false, err
	}
	r := &s.result
	r.Control, r.FinalEquity = d.Mode, journalAmount{v.EquityUSDT}
	r.Observations++
	if d.Stop != nil {
		at := v.AsOf.UTC()
		r.FirstStop, r.StopEquity = &at, &journalAmount{d.Stop.EquityUSDT}
	}
	if scheduled {
		if d.EntriesAllowed() {
			r.Cycles++
		} else {
			r.Skipped++
		}
	}
	return !d.EntriesAllowed(), nil
}
