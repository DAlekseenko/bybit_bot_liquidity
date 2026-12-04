package storage

import (
	"context"
	"database/sql"
	"errors"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/paperwire"
)

// PaperResetFillKey связывает CAS с конкретной ревизией и остатком одного символа.
type PaperResetFillKey struct {
	PaperWriteKey
	PlanHash, Symbol string
	Remaining        model.Decimal
}

// RecordPaperResetRemainder сохраняет подтверждённый остаток, его intent и обе проводки атомарно.
func RecordPaperResetRemainder(ctx context.Context, db *sql.DB, owner *ExecutionOwner, key PaperResetFillKey, build func(PaperResetRecovery) (OrderIntent, model.ConfirmedFill, error)) (PaperFillResult, error) {
	if ctx == nil || build == nil || !validLifecycleRequest(ctx, key.Scope, key.RunID) {
		return PaperFillResult{}, ErrPaperWriteArgument
	}
	if cmp, err := key.Remaining.Cmp(model.Zero()); err != nil || cmp <= 0 {
		return PaperFillResult{}, ErrPaperWriteArgument
	}
	if err := owner.PermitPaperScope(ctx, db, key.Scope); err != nil {
		return PaperFillResult{}, errors.Join(ErrPaperWriteDenied, err)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return PaperFillResult{}, paperWriteFailure(ctx, err)
	}
	defer tx.Rollback()
	if err := lockPaperWriteScope(ctx, tx, key.PaperWriteKey, owner); err != nil {
		return PaperFillResult{}, paperWriteFailure(ctx, err)
	}
	head, found, err := readPaperInputHead(ctx, tx, paperwire.Scope(key.Scope))
	if err != nil {
		return PaperFillResult{}, paperWriteFailure(ctx, err)
	}
	if !found || head.Input.Hash() != key.InputHash || head.Input.Header().RunID != key.RunID {
		return PaperFillResult{}, ErrPaperWriteConflict
	}
	facts, err := readPaperResetRecovery(ctx, tx, key.Scope, key.RunID)
	if err != nil {
		return PaperFillResult{}, paperWriteFailure(ctx, err)
	}
	plan, remaining, side, phase := facts.ClosePlan, facts.CloseRemaining, model.FillSell, "closing"
	if key.PlanHash != plan.Hash() {
		plan, remaining, side, phase = facts.OpenPlan, facts.OpenRemaining, model.FillBuy, "opening"
	}
	if plan.Hash() == "" || key.PlanHash != plan.Hash() {
		return PaperFillResult{}, ErrPaperWriteConflict
	}
	intent, fill, err := build(facts)
	if err != nil {
		return PaperFillResult{}, errors.Join(ErrPaperWriteRejected, err)
	}
	values, err := wireValues(fill.Quantity, fill.ExecutionPrice, fill.FeeUSDT)
	if err != nil || !resetEqual(fill.Quantity, key.Remaining) || fill.Side != side || fill.Symbol != key.Symbol || !fill.ExecutedAt.Equal(plan.Metadata().ScheduledAt) ||
		intent.IntentID != intent.OrderLinkID || intent.RunID != key.RunID || intent.Environment != "paper" || intent.AccountID != key.Scope.AccountID || intent.PlanRevision != plan.Metadata().Revision || intent.PlanHash != key.PlanHash || intent.Side != side || intent.Symbol != key.Symbol || intent.ReduceOnly != (side == model.FillSell) {
		return PaperFillResult{}, ErrPaperWriteConflict
	}
	control, err := readPaperCommand(ctx, tx, key.Scope, "")
	if err != nil {
		return PaperFillResult{}, paperWriteFailure(ctx, err)
	}
	if !legalPaperControl(control) || control.ConfigHash != head.Input.Header().ConfigHash || !MayAttemptPaperFill(head.Input.Values().Purpose, control, side) {
		return PaperFillResult{}, ErrPaperWriteDenied
	}
	var exists bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM momentum.fills WHERE environment='paper' AND account_id=$1 AND execution_id=$2)`, key.Scope.AccountID, fill.ExecutionID).Scan(&exists)
	if err != nil {
		return PaperFillResult{}, paperWriteFailure(ctx, err)
	}
	if !exists && (facts.Phase != phase || !resetEqual(remaining[key.Symbol], key.Remaining)) {
		return PaperFillResult{}, ErrPaperWriteConflict
	}
	if err := recordOrderIntent(ctx, tx, intent); err != nil {
		return PaperFillResult{}, errors.Join(ErrPaperWriteConflict, err)
	}
	result, err := recordFillTx(ctx, tx, "paper", key.Scope.AccountID, intent.OrderLinkID, fill, values, nil)
	if err != nil {
		return PaperFillResult{}, errors.Join(ErrPaperWriteConflict, err)
	}
	filledQuantity, parseErr := model.ParseQty(result.filled)
	verified, err := readPaperResetRecovery(ctx, tx, key.Scope, key.RunID)
	_, closeLeft := verified.CloseRemaining[key.Symbol]
	_, openLeft := verified.OpenRemaining[key.Symbol]
	if err != nil || parseErr != nil || result.state != "FILLED" || !resetEqual(filledQuantity, intent.Quantity) || (side == model.FillSell && closeLeft) || (side == model.FillBuy && openLeft) {
		return PaperFillResult{}, errors.Join(ErrPaperWriteConflict, err)
	}
	if err := tx.Commit(); err != nil {
		return PaperFillResult{}, errors.Join(ErrPaperWriteUnknown, ctx.Err())
	}
	return PaperFillResult{Confirmed: true, Inserted: result.inserted, InsertedKnown: true, FilledQuantity: filledQuantity, State: result.state}, nil
}
