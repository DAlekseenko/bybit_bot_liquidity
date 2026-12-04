package paper

import (
	"context"
	"database/sql"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/planner"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// ApplyRecordedResetRemainder оценивает остаток по неизменяемому исходному наблюдению и сохраняет виртуальную сделку.
func ApplyRecordedResetRemainder(ctx context.Context, db *sql.DB, owner *storage.ExecutionOwner, key storage.PaperResetFillKey, previous *ResolvedCycle) (storage.PaperFillResult, error) {
	return storage.RecordPaperResetRemainder(ctx, db, owner, key, func(f storage.PaperResetRecovery) (storage.OrderIntent, model.ConfirmedFill, error) {
		return resetRemainderFill(f, key, previous)
	})
}

// resetRemainderFill повторяет модель, определяет точное намерение и ID виртуальной сделки по её остаточному объёму.
func resetRemainderFill(f storage.PaperResetRecovery, key storage.PaperResetFillKey, previous *ResolvedCycle) (storage.OrderIntent, model.ConfirmedFill, error) {
	var noIntent storage.OrderIntent
	p, err := DecodePreparedCycleWithSimulation(f.Input.Payload(), previous, planner.BuildResetPaperClosePlan, planner.AdmitResetPaperClose, SimulateResetCloseFills)
	if err != nil {
		return noIntent, model.ConfirmedFill{}, err
	}
	d := f.Input.Values()
	plan, seed, side := f.ClosePlan, f.Input.Hash(), model.FillSell
	expected := p.ExpectedFills()
	if key.PlanHash != plan.Hash() {
		plan, seed, side = f.OpenPlan, f.OpenPlan.Hash(), model.FillBuy
		proof, err := paperResetOpeningPlan(f)
		if err != nil || proof.Hash() != plan.Hash() {
			return noIntent, model.ConfirmedFill{}, ErrPaperProgress
		}
		expected, err = resetOpeningFills(plan, f.ClosePlan.Hash(), d.Run.Config.Values().Symbols, d.Profile.Parameters.Rules, d.Profile.Parameters.FeeRate, d.Profile.Parameters.SlippageRate, d.Run.Config.Values().Leverage)
		if err != nil {
			return noIntent, model.ConfirmedFill{}, err
		}
	}
	if plan.Hash() == "" || plan.Hash() != key.PlanHash {
		return noIntent, model.ConfirmedFill{}, ErrPaperProgress
	}
	for index, full := range expected {
		if full.Symbol != key.Symbol {
			continue
		}
		offset, err := full.Quantity.Sub(key.Remaining)
		if err != nil {
			return noIntent, model.ConfirmedFill{}, err
		}
		slice, err := fillSlice(seed, index, full, d.Profile.Parameters.FeeRate, offset, key.Remaining)
		if err != nil {
			return noIntent, model.ConfirmedFill{}, err
		}
		link, err := storage.PaperIntentIdentity(seed, index)
		if err != nil {
			return noIntent, model.ConfirmedFill{}, err
		}
		intent := storage.OrderIntent{IntentID: link, OrderLinkID: link, Environment: "paper", AccountID: key.Scope.AccountID, RunID: key.RunID, PlanRevision: plan.Metadata().Revision, PlanHash: plan.Hash(), Symbol: key.Symbol, Side: side, ReduceOnly: side == model.FillSell, Quantity: full.Quantity}
		return intent, slice, nil
	}
	return noIntent, model.ConfirmedFill{}, ErrPaperProgress
}

// resetOpeningFills подтверждает размеры открытия по ценам с проскальзыванием и раздельной торговой комиссией.
func resetOpeningFills(plan model.TradePlan, closeHash string, symbols []string, rules map[string]planner.MarketDeltaRules, fee, slip model.Decimal, leverage int) ([]model.ConfirmedFill, error) {
	proj, err := planner.ProjectPaperResetOpening(symbols, plan, closeHash, rules)
	if err != nil {
		return nil, err
	}
	original := plan.Snapshot()
	prices, steps, active := original.Prices(), map[string]model.Decimal{}, map[string]bool{}
	for _, target := range plan.Targets() {
		s := target.Symbol
		prices[s], err = executionPrice(prices[s], model.FillBuy, slip)
		if err != nil {
			return nil, err
		}
		steps[s], active[s] = rules[s].QtyStep, !isZero(target.Quantity)
	}
	actual, err := model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "paper", AccountID: original.AccountID(), ConfigVersion: original.ConfigVersion(), CapturedAt: original.CapturedAt(), Equity: original.Equity(), Prices: prices, Positions: original.Positions()})
	if err != nil {
		return nil, err
	}
	maximum, err := planner.ResetOpeningTargets(symbols, actual, active, steps, fee, leverage)
	if err != nil {
		return nil, err
	}
	for index, target := range plan.Targets() {
		if cmp, err := target.Quantity.Cmp(maximum[index].Quantity); err != nil || cmp > 0 {
			return nil, ErrFillModel
		}
	}
	var fills []model.ConfirmedFill
	for _, delta := range proj.Deltas() {
		if delta.ReduceOnly || delta.Residual != "" || !decimalEqual(delta.CandidateQty, delta.RequestedQty) {
			return nil, ErrFillModel
		}
		price := prices[delta.Symbol]
		notional, err := delta.CandidateQty.Mul(price)
		if err != nil {
			return nil, err
		}
		cost, err := notional.Mul(fee)
		if err != nil {
			return nil, err
		}
		at := plan.Metadata().ScheduledAt
		fills = append(fills, model.ConfirmedFill{ExecutionID: executionID(delta.Symbol, model.FillBuy, delta.CandidateQty, price, cost, at), Symbol: delta.Symbol, Side: model.FillBuy, Quantity: delta.CandidateQty, ExecutionPrice: price, FeeUSDT: cost, ExecutedAt: at})
	}
	return fills, nil
}
