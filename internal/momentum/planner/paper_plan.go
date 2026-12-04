package planner

import (
	"slices"

	"bybit_bot_liquidity/internal/momentum/data"
	"bybit_bot_liquidity/internal/momentum/model"
)

// BaselinePaperDailyBars задаёт окно Momentum ROC30.
const BaselinePaperDailyBars = 31

// BaselinePaperFormulaID фиксирует утверждённую формулу Momentum.
const BaselinePaperFormulaID = "D-01"

// BuildBaselinePaperPlan строит цели Momentum либо явное закрытие всех LONG.
func BuildBaselinePaperPlan(purpose string, metadata model.PlanMetadata, snapshot model.PortfolioSnapshot, series map[string][]data.DailyClose, rules map[string]MarketDeltaRules, feeRate model.Decimal) (model.TradePlan, error) {
	symbols := make([]string, 0, len(rules))
	steps := make(map[string]model.Decimal, len(rules))
	for symbol, rule := range rules {
		symbols = append(symbols, symbol)
		steps[symbol] = rule.QtyStep
	}
	slices.Sort(symbols)
	targets := make([]model.Target, 0, len(symbols))
	switch purpose {
	case "close-all":
		for _, symbol := range symbols {
			targets = append(targets, model.Target{Symbol: symbol, Quantity: model.Zero()})
		}
	case "rebalance":
		for _, symbol := range symbols {
			if len(series[symbol]) != BaselinePaperDailyBars {
				return model.TradePlan{}, ReasonInvalidBaselineInput
			}
		}
		active, err := ROC30(symbols, series, metadata.ScheduledAt)
		if err != nil {
			return model.TradePlan{}, err
		}
		targets, err = BaselineTargets(symbols, snapshot, active, steps, feeRate)
		if err != nil {
			return model.TradePlan{}, err
		}
	default:
		return model.TradePlan{}, ReasonInvalidBaselineInput
	}
	return model.NewTradePlan(model.PlanInput{Snapshot: snapshot, Metadata: metadata, Targets: targets})
}

// BuildResetPaperClosePlan строит первую ревизию с нулевыми целями и проверяет исходные данные ROC.
func BuildResetPaperClosePlan(purpose string, meta model.PlanMetadata, snapshot model.PortfolioSnapshot, series map[string][]data.DailyClose, rules map[string]MarketDeltaRules, _ model.Decimal) (model.TradePlan, error) {
	if snapshot.Environment() != "paper" || meta.ProfileID != "isolated_weekly_reset" || meta.FormulaID != "close" || meta.Revision != 1 || meta.PreviousHash != "" {
		return model.TradePlan{}, ErrInvalidDeltaPlan
	}
	symbols := make([]string, 0, len(rules))
	for s := range rules {
		symbols = append(symbols, s)
	}
	slices.Sort(symbols)
	switch purpose {
	case "rebalance":
		for _, s := range symbols {
			if len(series[s]) != BaselinePaperDailyBars {
				return model.TradePlan{}, ReasonInvalidResetInput
			}
		}
		if _, err := ROC30(symbols, series, meta.ScheduledAt); err != nil {
			return model.TradePlan{}, err
		}
	case "close-all":
	default:
		return model.TradePlan{}, ErrInvalidDeltaPlan
	}
	targets, err := ResetCloseTargets(symbols, snapshot)
	if err != nil {
		return model.TradePlan{}, err
	}
	return model.NewTradePlan(model.PlanInput{Snapshot: snapshot, Metadata: meta, Targets: targets})
}

// AdmitResetPaperClose проверяет закрывающую ревизию и все цены её виртуального исполнения.
func AdmitResetPaperClose(plan model.TradePlan, rules map[string]MarketDeltaRules, fee model.Decimal, buy, sell map[string]model.Decimal) error {
	targets := plan.Targets()
	symbols := make([]string, 0, len(targets))
	for _, target := range targets {
		symbols = append(symbols, target.Symbol)
	}
	if sign, err := fee.Cmp(model.Zero()); err != nil || sign < 0 || !exactExecutionPriceKeys(symbols, buy) || !exactExecutionPriceKeys(symbols, sell) {
		return ErrInvalidDeltaPlan
	}
	for _, s := range symbols {
		if validExecutionPrice(buy[s]) != nil || validExecutionPrice(sell[s]) != nil {
			return ErrInvalidBaselineExecutionPrices
		}
	}
	_, err := ProjectPaperResetCloseDeltas(symbols, plan, rules)
	return err
}

// ProjectPaperResetCloseDeltas принимает только нулевые цели первой закрывающей Paper-ревизии.
func ProjectPaperResetCloseDeltas(symbols []string, plan model.TradePlan, rules map[string]MarketDeltaRules) (DeltaProjection, error) {
	m := plan.Metadata()
	if plan.Snapshot().Environment() != "paper" || m.ProfileID != "isolated_weekly_reset" || m.FormulaID != "close" || m.Revision != 1 || m.PreviousHash != "" {
		return DeltaProjection{}, ErrInvalidDeltaPlan
	}
	for _, target := range plan.Targets() {
		if cmp, err := target.Quantity.Cmp(model.Zero()); err != nil || cmp != 0 {
			return DeltaProjection{}, ErrInvalidDeltaPlan
		}
	}
	return projectDeltas(symbols, plan, rules)
}

// ProjectPaperResetOpening проверяет ссылку на закрытие и ограничения market для плоского Paper snapshot.
func ProjectPaperResetOpening(symbols []string, plan model.TradePlan, closeHash string, rules map[string]MarketDeltaRules) (DeltaProjection, error) {
	meta := plan.Metadata()
	snap := plan.Snapshot()
	if closeHash == "" || meta.PreviousHash != closeHash || meta.FormulaID != "D-02" || meta.ProfileID != "isolated_weekly_reset" || meta.Revision != 2 || snap.Environment() != "paper" {
		return DeltaProjection{}, ErrInvalidDeltaPlan
	}
	for _, pos := range snap.Positions() {
		if cmp, err := pos.Cmp(model.Zero()); err != nil || cmp != 0 {
			return DeltaProjection{}, ErrInvalidDeltaPlan
		}
	}
	return projectDeltas(symbols, plan, rules)
}
