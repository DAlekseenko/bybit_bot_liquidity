package paper

import (
	"context"
	"database/sql"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/planner"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// PrepareRecordedResetOpening сохраняет исходный сигнал и фактическую equity закрытия при построении второй ревизии.
func PrepareRecordedResetOpening(ctx context.Context, db *sql.DB, key storage.PaperWriteKey, owner *storage.ExecutionOwner) (storage.StoredPlanRevision, error) {
	return storage.StorePaperResetOpening(ctx, db, key, owner, paperResetOpeningPlan)
}

// paperResetOpeningPlan восстанавливает цены и ROC из записанного среза без повторного HTTP или funding.
func paperResetOpeningPlan(f storage.PaperResetRecovery) (model.TradePlan, error) {
	d := f.Input.Values()
	if err := ValidatePaperModel(d.Run.Config, d.Profile); err != nil {
		return model.TradePlan{}, err
	}
	v := d.Run.Config.Values()
	if f.Input.Hash() == "" || v.Profile != "isolated_weekly_reset" || d.Purpose.Kind != "rebalance" || f.ClosePlan.Hash() != d.Plan.Hash() {
		return model.TradePlan{}, ErrPaperCycle
	}
	market, err := ValidateCycleObservation(SourceRequest{Run: d.Run, Purpose: d.Purpose, Profile: d.Profile, DailyBars: d.Observation.DailyBars, FundingAfter: d.Before.FundingThrough, Now: func() time.Time { return d.Observation.CapturedAt }}, d.Observation)
	if err != nil {
		return model.TradePlan{}, err
	}
	active, err := planner.ROC30(v.Symbols, market.DailySeries, d.Run.ScheduledAt)
	if err != nil {
		return model.TradePlan{}, err
	}
	steps, positions := map[string]model.Decimal{}, map[string]model.Decimal{}
	closePrices := d.Plan.Snapshot().Prices()
	for _, s := range v.Symbols {
		if !decimalEqual(closePrices[s], market.ReferencePrices[s]) {
			return model.TradePlan{}, ErrPaperCycle
		}
		steps[s], positions[s] = d.Profile.Parameters.Rules[s].QtyStep, model.Zero()
	}
	snap, err := model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "paper", AccountID: d.Run.AccountID, ConfigVersion: v.ProfileVersion, CapturedAt: d.Run.ScheduledAt, Equity: f.PostCloseWallet, Prices: market.ReferencePrices, Positions: positions})
	if err != nil {
		return model.TradePlan{}, err
	}
	targets, err := planner.ResetOpeningTargets(v.Symbols, snap, active, steps, d.Profile.Parameters.FeeRate, v.Leverage)
	if err != nil {
		return model.TradePlan{}, err
	}
	meta := d.Plan.Metadata()
	meta.Revision, meta.PreviousHash, meta.FormulaID = 2, d.Plan.Hash(), "D-02"
	return model.NewTradePlan(model.PlanInput{Snapshot: snap, Metadata: meta, Targets: targets})
}
