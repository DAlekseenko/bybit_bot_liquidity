package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/planner"
)

// TestnetRunCompletionReason обозначает завершение подтверждённого недельного плана.
const TestnetRunCompletionReason = "testnet_weekly_verified_done"

// ErrTestnetCompletionUnknown требует перечитать итог после неоднозначного ответа COMMIT.
var ErrTestnetCompletionUnknown = errors.New("testnet run completion outcome unknown")

// CompleteRun атомарно подтверждает полный журнал и фиксирует результат на backend владельца.
func (p *TestnetPlanPermit) CompleteRun(ctx context.Context, proof TestnetRepairProof, rules map[string]planner.MarketDeltaRules) (RunCompletion, error) {
	return p.completeRun(ctx, proof, rules, (*sql.Tx).Commit)
}

// completeRun допускает имитацию потери ответа COMMIT после сохранения результата.
func (p *TestnetPlanPermit) completeRun(ctx context.Context, proof TestnetRepairProof, rules map[string]planner.MarketDeltaRules, commit func(*sql.Tx) error) (RunCompletion, error) {
	if ctx == nil || p == nil || p.session == nil || p.session.owner == nil || commit == nil {
		return RunCompletion{}, ErrTestnetPlanPermit
	}
	o, s, a := p.session.owner, p.session, p.approval
	o.mu.Lock()
	defer o.mu.Unlock()
	b := proof.Facts.Binding
	if o.testnetStartup != s || s.active || o.reconcile || b.Scope != a.Scope || s.scope != a.Scope || b.RunID != a.RunID || b.ConfigHash != a.ConfigHash ||
		b.Plan.Plan.Hash() != a.PlanHash || b.Control != s.verified.control || b.Config.Values().Testnet == nil || !b.Config.Values().Testnet.TradingEnabled || !s.verified.accepts(a, time.Now().UTC()) {
		return RunCompletion{}, ErrTestnetPlanPermit
	}
	if err := o.checkLocked(ctx); err != nil {
		return RunCompletion{}, err
	}
	tx, err := o.conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return RunCompletion{}, errors.Join(ErrRunCompletion, ctx.Err())
	}
	defer tx.Rollback()
	if err = verifyTestnetRecoveryFacts(ctx, tx, o, proof); err != nil {
		return RunCompletion{}, err
	}
	if proof.Cash != nil {
		if err = verifyCashProof(proof); err != nil {
			return RunCompletion{}, err
		}
		if err = verifyPersistedStartupCash(ctx, tx, a.Scope, proof, true); err != nil {
			return RunCompletion{}, err
		}
	}
	if err = verifyCompletedTestnetPlan(proof.Facts, rules); err != nil {
		return RunCompletion{}, err
	}
	want := RunCompletion{RunID: a.RunID, Outcome: RunCompleted, PlanRevision: b.Plan.Plan.Metadata().Revision, PlanHash: a.PlanHash, Reason: TestnetRunCompletionReason}
	stored, err := writeRunCompletion(ctx, tx, want)
	if err != nil {
		return RunCompletion{}, err
	}
	if !s.verified.accepts(a, time.Now().UTC()) {
		return RunCompletion{}, ErrTestnetPlanPermit
	}
	if err = commit(tx); err != nil {
		return RunCompletion{}, errors.Join(ErrTestnetCompletionUnknown, ctx.Err())
	}
	read, found, err := readStoredRunCompletion(ctx, o.conn, a.RunID)
	if err != nil || !found || read != stored {
		return RunCompletion{}, errors.Join(ErrTestnetCompletionUnknown, err)
	}
	return read, nil
}

// verifyCompletedTestnetPlan сверяет обязательные заявки с подтверждёнными объёмами из полного журнала.
func verifyCompletedTestnetPlan(f TestnetAccountFacts, rules map[string]planner.MarketDeltaRules) error {
	b, plan := f.Binding, f.Binding.Plan.Plan
	projection, err := planner.ProjectBaselineDeltas(b.Config.Values().Symbols, plan, rules)
	if err != nil {
		return err
	}
	batch, err := execution.BuildOrderIntents(plan, projection, rules)
	if err != nil {
		return err
	}
	expected := make(map[string]execution.OrderIntent, len(batch.Intents))
	reduceRemainder, hasIncrease := false, false
	for _, skipped := range batch.Skipped {
		reduceRemainder = reduceRemainder || skipped.ReduceOnly
	}
	for _, in := range batch.Intents {
		expected[in.OrderLinkID] = in
		residual, err := in.UnplannedQty.Cmp(model.Zero())
		if err != nil {
			return ErrRunCompletionConflict
		}
		reduceRemainder = reduceRemainder || in.ReduceOnly && residual > 0
		hasIncrease = hasIncrease || !in.ReduceOnly
	}
	if reduceRemainder && hasIncrease {
		return ErrRunCompletionConflict
	}
	for _, row := range f.Intents {
		in, found := expected[row.OrderLinkID]
		if row.RunID != b.RunID || row.PlanRevision != plan.Metadata().Revision {
			if found || row.PlanHash == plan.Hash() || row.State != "FILLED" && row.State != "CANCELLED" && row.State != "REJECTED" {
				return ErrRunCompletionConflict
			}
			continue
		}
		q, qerr := row.Quantity.Cmp(in.Quantity)
		filled, ferr := row.FilledQuantity.Cmp(in.Quantity)
		if !found || row.State != "FILLED" || row.IntentID != in.IntentID || row.Environment != in.Environment || row.AccountID != in.AccountID ||
			row.PlanHash != in.PlanHash || row.Symbol != in.Symbol || row.Side != in.Side || row.ReduceOnly != in.ReduceOnly || qerr != nil || q != 0 || ferr != nil || filled != 0 {
			return ErrRunCompletionConflict
		}
		delete(expected, row.OrderLinkID)
	}
	if len(expected) != 0 {
		return ErrRunCompletionConflict
	}
	return nil
}
