package storage

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"strconv"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/paperwire"
)

// PaperResetRecovery описывает подтверждённые позиции и остатки незавершённого reset.
type PaperResetRecovery struct {
	historicalRows                *PaperExecutionRows
	Input                         paperwire.InputRecord
	ClosePlan, OpenPlan           model.TradePlan
	Phase                         string
	CloseRemaining, OpenRemaining map[string]model.Decimal
	PostCloseWallet, Wallet       model.Decimal
	Positions                     map[string]model.LongPosition
}

// ReadPaperResetRecovery восстанавливает один незавершённый Paper reset в согласованном снимке.
func ReadPaperResetRecovery(ctx context.Context, db *sql.DB, scope ControlScope, run string) (PaperResetRecovery, error) {
	if db == nil || !validLifecycleRequest(ctx, scope, run) {
		return PaperResetRecovery{}, ErrPaperFactsArgument
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return PaperResetRecovery{}, errors.Join(ErrPaperFactsUnavailable, ctx.Err())
	}
	defer tx.Rollback()
	out, err := readPaperResetRecovery(ctx, tx, scope, run)
	if err != nil {
		return PaperResetRecovery{}, err
	}
	if err := tx.Commit(); err != nil {
		return PaperResetRecovery{}, errors.Join(ErrPaperFactsUnavailable, ctx.Err())
	}
	return out, nil
}

// readPaperResetRecovery читает те же факты внутри транзакции будущего writer.
func readPaperResetRecovery(ctx context.Context, tx *sql.Tx, scope ControlScope, run string) (PaperResetRecovery, error) {
	return readResetPhases(ctx, tx, scope, run, false)
}

// readResetPhases проверяет факты обеих ревизий также для исторического receipt.
func readResetPhases(ctx context.Context, tx *sql.Tx, scope ControlScope, run string, history bool) (PaperResetRecovery, error) {
	var sequence string
	var count int
	var completed, oversize bool
	err := tx.QueryRowContext(ctx, `SELECT trunc(i.sequence)::text,
 (SELECT count(*) FROM momentum.plan_revisions WHERE run_id=i.run_id), EXISTS(SELECT FROM momentum.run_completions WHERE run_id=i.run_id),
 EXISTS(SELECT FROM momentum.plan_revisions WHERE run_id=i.run_id AND octet_length(payload)>$5)
 FROM momentum.paper_run_inputs i WHERE environment=$1 AND account_id=$2 AND strategy_id=$3 AND run_id=$4`,
		scope.Environment, scope.AccountID, scope.StrategyID, run, paperwire.MaxPlanBytes).Scan(&sequence, &count, &completed, &oversize)
	if errors.Is(err, sql.ErrNoRows) {
		return PaperResetRecovery{}, ErrPaperFactsAbsent
	}
	if err != nil {
		return PaperResetRecovery{}, errors.Join(ErrPaperFactsUnavailable, ctx.Err())
	}
	n, err := strconv.ParseUint(sequence, 10, 64)
	if err != nil || n == 0 || (completed && !history) || oversize || count > 2 {
		return PaperResetRecovery{}, ErrPaperFactsCorrupt
	}
	stored, found, err := readPaperInput(ctx, tx, paperwire.Scope(scope), n)
	if err != nil {
		return PaperResetRecovery{}, err
	}
	if !found || stored.Input.Header().RunID != run {
		return PaperResetRecovery{}, ErrPaperFactsCorrupt
	}
	d := stored.Input.Values()
	if d.Purpose.Kind != "rebalance" || d.Run.Config.Values().Profile != "isolated_weekly_reset" || d.Plan.Metadata().FormulaID != "close" {
		return PaperResetRecovery{}, ErrPaperFactsCorrupt
	}
	out := PaperResetRecovery{Input: stored.Input, Phase: "await_close_plan", Wallet: d.Cutoff.WalletUSDT, Positions: maps.Clone(d.Cutoff.Positions)}
	rows, err := readPaperExecutionRows(ctx, tx, scope, run)
	if err != nil {
		return PaperResetRecovery{}, err
	}
	if history {
		out.historicalRows = &rows
	}
	if count == 0 {
		if len(rows.intents) > 0 || len(rows.fills) > 0 {
			return PaperResetRecovery{}, ErrPaperFactsCorrupt
		}
		return out, nil
	}
	close, err := readPlanRevision(ctx, tx, run, 1)
	if err != nil {
		return PaperResetRecovery{}, err
	}
	if close.Plan.Hash() != d.Plan.Hash() {
		return PaperResetRecovery{}, ErrPaperFactsCorrupt
	}
	out.ClosePlan = close.Plan
	fills, err := rows.ConfirmedFills()
	if err != nil {
		return PaperResetRecovery{}, err
	}
	out.CloseRemaining, err = projectPaperResetPhase(&out, rows, fills, close.Plan, stored.Input.Hash(), true)
	if err != nil {
		return PaperResetRecovery{}, err
	}
	out.Phase = "closing"
	if len(out.CloseRemaining) == 0 {
		out.Phase = "await_open_plan"
		out.PostCloseWallet = out.Wallet
	}
	if count == 2 {
		if out.Phase != "await_open_plan" {
			return PaperResetRecovery{}, ErrPaperFactsCorrupt
		}
		open, err := readPlanRevision(ctx, tx, run, 2)
		if err != nil {
			return PaperResetRecovery{}, err
		}
		meta := close.Plan.Metadata()
		meta.Revision, meta.FormulaID, meta.PreviousHash = 2, "D-02", close.Plan.Hash()
		meta.EquityCutoffAt = open.Plan.Metadata().EquityCutoffAt
		s := open.Plan.Snapshot()
		if open.Plan.Metadata() != meta || s.ConfigVersion() != close.Plan.Snapshot().ConfigVersion() || !s.CapturedAt().Equal(meta.EquityCutoffAt) || meta.EquityCutoffAt.Before(close.Plan.Metadata().EquityCutoffAt) || !resetEqual(s.Equity(), out.Wallet) {
			return PaperResetRecovery{}, ErrPaperFactsCorrupt
		}
		out.OpenPlan = open.Plan
		out.OpenRemaining, err = projectPaperResetPhase(&out, rows, fills, open.Plan, open.Plan.Hash(), false)
		if err != nil {
			return PaperResetRecovery{}, err
		}
		out.Phase = "opening"
		if len(out.OpenRemaining) == 0 {
			out.Phase = "await_completion"
		}
	}
	if completed && out.Phase != "await_completion" {
		return PaperResetRecovery{}, ErrPaperFactsCorrupt
	}
	return out, nil
}

// resetEqual сравнивает только определённые точные числа.
func resetEqual(a, b model.Decimal) bool { n, err := a.Cmp(b); return err == nil && n == 0 }

// projectPaperResetPhase сопоставляет каждое намерение с ревизией и доказывает остатки фактическими исполнениями.
func projectPaperResetPhase(out *PaperResetRecovery, rows PaperExecutionRows, fills []model.ConfirmedFill, plan model.TradePlan, seed string, closing bool) (map[string]model.Decimal, error) {
	initial, targets := plan.Snapshot().Positions(), plan.Targets()
	prices := plan.Snapshot().Prices()
	if len(initial) != len(out.Positions) || len(targets) != len(initial) {
		return nil, ErrPaperFactsCorrupt
	}
	doc := out.Input.Values()
	expected, left := map[string]bool{}, map[string]model.Decimal{}
	index := 0
	for _, target := range targets {
		symbol := target.Symbol
		pos, ok := out.Positions[symbol]
		if !ok || !resetEqual(pos.Quantity, initial[symbol]) || resetEqual(pos.Quantity, model.Zero()) != resetEqual(pos.CostBasisUSDT, model.Zero()) {
			return nil, ErrPaperFactsCorrupt
		}
		qty, flat, side := target.Quantity, pos.Quantity, model.FillBuy
		if closing {
			qty, flat, side = pos.Quantity, target.Quantity, model.FillSell
		}
		if !resetEqual(flat, model.Zero()) {
			return nil, ErrPaperFactsCorrupt
		}
		if resetEqual(qty, model.Zero()) {
			continue
		}
		id, err := PaperIntentIdentity(seed, index)
		if err != nil {
			return nil, err
		}
		one, _ := model.ParseAmount("1")
		factor, err := one.Add(doc.Profile.Parameters.SlippageRate)
		if err != nil {
			return nil, ErrPaperFactsCorrupt
		}
		expectedPrice, err := prices[symbol].Mul(factor)
		if err != nil {
			return nil, ErrPaperFactsCorrupt
		}
		if closing {
			if index >= len(doc.Fills) {
				return nil, ErrPaperFactsCorrupt
			}
			full := doc.Fills[index]
			if full.Side != side || full.Symbol != symbol || !resetEqual(full.Quantity, qty) {
				return nil, ErrPaperFactsCorrupt
			}
			expectedPrice = full.ExecutionPrice
		}
		expected[id] = true
		index++
		remain := qty
		intent, found := rows.intents[id]
		if found {
			if intent.IntentID != id || intent.PlanHash != plan.Hash() || intent.PlanRevision != strconv.FormatUint(plan.Metadata().Revision, 10) || intent.Symbol != symbol || intent.Side != string(side) || intent.ReduceOnly != closing || !paperAmountEqual(intent.Quantity, qty) {
				return nil, ErrPaperFactsCorrupt
			}
			for _, f := range fills {
				if rows.fills[f.ExecutionID].OrderLinkID != id {
					continue
				}
				cost, err := f.Quantity.Mul(f.ExecutionPrice)
				if err != nil {
					return nil, ErrPaperFactsCorrupt
				}
				fee, err := cost.Mul(doc.Profile.Parameters.FeeRate)
				if err != nil || !resetEqual(fee, f.FeeUSDT) || !f.ExecutedAt.Equal(plan.Metadata().ScheduledAt) || !resetEqual(f.ExecutionPrice, expectedPrice) {
					return nil, ErrPaperFactsCorrupt
				}
				post, err := model.ProjectLongFill(pos, f)
				if err != nil {
					return nil, ErrPaperFactsCorrupt
				}
				pos = post.Position
				out.Wallet, err = out.Wallet.Add(post.CashDeltaUSDT)
				if err != nil {
					return nil, ErrPaperFactsCorrupt
				}
				remain, err = remain.Sub(f.Quantity)
				if err != nil {
					return nil, ErrPaperFactsCorrupt
				}
			}
			sign, err := remain.Cmp(model.Zero())
			if err != nil || sign < 0 {
				return nil, ErrPaperFactsCorrupt
			}
			state := "PARTIALLY_FILLED"
			if sign == 0 {
				state = "FILLED"
			} else if resetEqual(remain, qty) {
				state = "PENDING"
			}
			if intent.State != state {
				return nil, ErrPaperFactsCorrupt
			}
		}
		out.Positions[symbol] = pos
		if !resetEqual(remain, model.Zero()) {
			left[symbol] = remain
		}
	}
	if closing && index != len(doc.Fills) {
		return nil, ErrPaperFactsCorrupt
	}
	for _, i := range rows.intents {
		if i.PlanHash == plan.Hash() && !expected[i.OrderLinkID] {
			return nil, ErrPaperFactsCorrupt
		}
	}
	return left, nil
}
