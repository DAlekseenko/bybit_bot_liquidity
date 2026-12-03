package backtest

import (
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/planner"
)

// ResetExecutionInput задаёт закрывающий план и известные цены исполнения frozen replay.
type ResetExecutionInput struct {
	ClosePlan  model.TradePlan
	WalletUSDT model.Decimal
	Positions  map[string]model.LongPosition
	NextOpens  map[string]model.Decimal
	Active     map[string]bool
	Rules      map[string]planner.MarketDeltaRules
	FeeRate    model.Decimal
	Leverage   int
}

// ResetPhaseExecution связывает ревизию с фактически применёнными сделками и расходами.
type ResetPhaseExecution struct {
	Plan       model.TradePlan
	Projection planner.DeltaProjection
	Batch      BaselineFillBatchResult
}

// ResetCycleExecution сохраняет две фазы в порядке исполнения.
type ResetCycleExecution struct {
	Close, Open ResetPhaseExecution
}

// ExecuteResetCycle моделирует полные close и open по цене next-open с раздельным учётом комиссий.
func ExecuteResetCycle(in ResetExecutionInput) (ResetCycleExecution, error) {
	targets := in.ClosePlan.Targets()
	if len(in.NextOpens) != len(targets) {
		return ResetCycleExecution{}, ErrResetCloseEvidence
	}
	symbols := make([]string, 0, len(targets))
	steps := make(map[string]model.Decimal, len(targets))
	for _, t := range targets {
		if cmp, err := in.NextOpens[t.Symbol].Cmp(model.Zero()); err != nil || cmp <= 0 {
			return ResetCycleExecution{}, ErrResetCloseEvidence
		}
		symbols = append(symbols, t.Symbol)
		steps[t.Symbol] = in.Rules[t.Symbol].QtyStep
	}
	close, err := executeResetPhase(in, symbols, in.ClosePlan, "", in.Positions, in.WalletUSDT)
	if err != nil {
		return ResetCycleExecution{}, err
	}
	fills := make([]ResetCloseFill, 0, len(close.Batch.Postings))
	for _, p := range close.Batch.Postings {
		fills = append(fills, ResetCloseFill{PlanHash: in.ClosePlan.Hash(), Fill: p.Fill})
	}
	plan, err := PrepareResetOpening(ResetOpeningInput{
		ClosePlan: in.ClosePlan, WalletUSDT: in.WalletUSDT, Positions: in.Positions, Fills: fills,
		AsOf: in.ClosePlan.Metadata().ScheduledAt, Prices: in.NextOpens, QtySteps: steps, Active: in.Active, FeeRate: in.FeeRate, Leverage: in.Leverage,
	})
	if err != nil {
		return ResetCycleExecution{}, err
	}
	if !sameApplyDecimal(plan.Snapshot().Equity(), close.Batch.WalletUSDT) {
		return ResetCycleExecution{}, ErrResetCloseEvidence
	}
	open, err := executeResetPhase(in, symbols, plan, in.ClosePlan.Hash(), close.Batch.Positions, close.Batch.WalletUSDT)
	if err != nil {
		return ResetCycleExecution{}, err
	}
	return ResetCycleExecution{Close: close, Open: open}, nil
}

// executeResetPhase оценивает дельты по next-open и передаёт исполнения общему учёту портфеля.
func executeResetPhase(in ResetExecutionInput, symbols []string, plan model.TradePlan, previous string, positions map[string]model.LongPosition, wallet model.Decimal) (ResetPhaseExecution, error) {
	projection, err := planner.ProjectResetDeltas(symbols, plan, previous, in.Rules)
	if err != nil {
		return ResetPhaseExecution{}, err
	}
	var fills []model.ConfirmedFill
	for _, delta := range projection.Deltas() {
		if delta.Residual != "" {
			return ResetPhaseExecution{}, ErrBaselineFillResidual
		}
		price := in.NextOpens[delta.Symbol]
		notional, err := delta.CandidateQty.Mul(price)
		if err != nil {
			return ResetPhaseExecution{}, err
		}
		fee, err := notional.Mul(in.FeeRate)
		if err != nil {
			return ResetPhaseExecution{}, err
		}
		side := model.FillBuy
		if delta.ReduceOnly {
			side = model.FillSell
		}
		id := baselineIdentity([]string{"momentum/reset-next-open-fill/v1", plan.Metadata().RunID, plan.Hash(), delta.Symbol})
		fills = append(fills, model.ConfirmedFill{ExecutionID: id, Symbol: delta.Symbol, Side: side, Quantity: delta.CandidateQty, ExecutionPrice: price, FeeUSDT: fee, ExecutedAt: plan.Metadata().ScheduledAt})
	}
	batch, err := applyProjectedFillBatch(symbols, BaselineFillBatchInput{Plan: plan, WalletUSDT: wallet, Positions: positions, Fills: fills}, projection)
	if err != nil {
		return ResetPhaseExecution{}, err
	}
	return ResetPhaseExecution{Plan: plan, Projection: projection, Batch: batch}, nil
}
