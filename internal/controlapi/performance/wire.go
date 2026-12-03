package performance

import (
	"encoding/json"

	"bybit_bot_liquidity/internal/momentum/backtest"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/report"
)

type wireAmount model.Decimal

// MarshalJSON выдаёт точное сокращённое отношение, не округляя денежные величины.
func (v wireAmount) MarshalJSON() ([]byte, error) {
	n, d, err := model.Decimal(v).CanonicalRatio()
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Numerator   string `json:"numerator"`
		Denominator string `json:"denominator"`
	}{n, d})
}

// metric отличает отсутствие величины с явной причиной от подтверждённого нуля.
func metric(v report.PeriodValue) map[string]any {
	out := map[string]any{"available": v.Available, "value": nil, "reason": v.Reason}
	if v.Available {
		out["value"] = wireAmount(v.Value)
	}
	return out
}

// equity сохраняет роль и порядок наблюдения вместе с его оценкой в USDT.
func equity(p *backtest.PerformanceEquity) map[string]any {
	if p == nil {
		return nil
	}
	return map[string]any{"at": p.At, "order": p.Order, "role": p.Role, "equity_usdt": wireAmount(p.EquityUSDT)}
}

// view строит закрытый JSON-контракт из рассчитанного периода без доступа к файлам.
func view(p report.PerformancePeriod, stale bool) map[string]any {
	points := make([]map[string]any, 0, len(p.Equity))
	for i := range p.Equity {
		points = append(points, equity(&p.Equity[i]))
	}
	fills := make([]map[string]any, 0, len(p.Fills))
	for _, f := range p.Fills {
		fills = append(fills, map[string]any{"at": f.At, "order": f.Order, "role": f.Role, "execution_id": f.ExecutionID, "symbol": f.Symbol, "side": f.Side,
			"quantity": wireAmount(f.Quantity), "execution_price": wireAmount(f.ExecutionPrice), "fee_usdt": wireAmount(f.FeeUSDT), "realized_pnl_usdt": wireAmount(f.RealizedPnLUSDT)})
	}
	d := p.HourlyDrawdown
	drawdown := map[string]any{"available": d.Available, "reason": d.Reason, "value": nil}
	if d.Available {
		drawdown["value"] = map[string]any{"ratio": wireAmount(d.Ratio), "amount_usdt": wireAmount(d.AmountUSDT), "peak_at": d.PeakAt, "trough_at": d.TroughAt, "peak_usdt": wireAmount(d.PeakUSDT), "trough_usdt": wireAmount(d.TroughUSDT)}
	}
	return map[string]any{
		"scope": map[string]any{"mode": p.Mode, "strategy_id": p.StrategyID, "run": p.RunID},
		"source": map[string]any{"dataset_id": p.DatasetID, "environment": p.SourceEnvironment, "config_sha256": p.ConfigSHA256, "dataset_sha256": p.DatasetSHA256, "model_sha256": p.ModelSHA256, "journal_sha256": p.JournalSHA256,
			"start": p.SourceStart, "end": p.SourceEnd, "source_loaded_at": p.SourceLoadedAt, "stale": stale, "funding_coverage": p.FundingCoverage},
		"period":   map[string]any{"from": p.From, "to": p.To},
		"equity":   map[string]any{"observations": points, "initial": equity(p.Initial), "opening": equity(p.Opening), "closing": equity(p.Closing), "reason": p.EquityReason},
		"pnl_usdt": metric(p.PnLUSDT), "return_ratio": metric(p.ReturnRatio), "hourly_drawdown": drawdown, "fees_usdt": metric(p.FeesUSDT), "observed_funding_usdt": metric(p.ObservedFundingUSDT), "funding_usdt": metric(p.FundingUSDT),
		"simulated_fills": map[string]any{"observations": fills, "reason": p.TradesReason},
	}
}
