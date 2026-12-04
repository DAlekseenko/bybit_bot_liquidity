package storage

import (
	"context"
	"database/sql"
	"errors"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/paperwire"
)

// StorePaperResetOpening фиксирует вычисленную стратегией ревизию под ограждениями владельца и управления.
func StorePaperResetOpening(ctx context.Context, db *sql.DB, key PaperWriteKey, owner *ExecutionOwner, build func(PaperResetRecovery) (model.TradePlan, error)) (StoredPlanRevision, error) {
	if ctx == nil || build == nil || !validLifecycleRequest(ctx, key.Scope, key.RunID) {
		return StoredPlanRevision{}, ErrPaperWriteArgument
	}
	if err := owner.PermitPaperScope(ctx, db, key.Scope); err != nil {
		return StoredPlanRevision{}, errors.Join(ErrPaperWriteDenied, err)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return StoredPlanRevision{}, paperWriteFailure(ctx, err)
	}
	defer tx.Rollback()
	if err := lockPaperWriteScope(ctx, tx, key, owner); err != nil {
		return StoredPlanRevision{}, paperWriteFailure(ctx, err)
	}
	head, found, err := readPaperInputHead(ctx, tx, paperwire.Scope(key.Scope))
	if err != nil {
		return StoredPlanRevision{}, paperWriteFailure(ctx, err)
	}
	if !found || head.Input.Hash() != key.InputHash || head.Input.Header().RunID != key.RunID {
		return StoredPlanRevision{}, ErrPaperWriteConflict
	}
	control, err := readPaperCommand(ctx, tx, key.Scope, "")
	if err != nil {
		return StoredPlanRevision{}, paperWriteFailure(ctx, err)
	}
	if !legalPaperControl(control) || control.ConfigHash != head.Input.Header().ConfigHash || !MayAttemptPaperFill(head.Input.Values().Purpose, control, model.FillBuy) {
		return StoredPlanRevision{}, ErrPaperWriteDenied
	}
	facts, err := readPaperResetRecovery(ctx, tx, key.Scope, key.RunID)
	if err != nil {
		return StoredPlanRevision{}, paperWriteFailure(ctx, err)
	}
	switch facts.Phase {
	case "await_open_plan", "opening", "await_completion":
	default:
		return StoredPlanRevision{}, ErrPaperWriteDenied
	}
	plan, err := build(facts)
	if err != nil {
		return StoredPlanRevision{}, errors.Join(ErrPaperWriteRejected, err)
	}
	meta := facts.ClosePlan.Metadata()
	meta.Revision, meta.PreviousHash, meta.FormulaID = 2, facts.ClosePlan.Hash(), "D-02"
	if plan.Metadata() != meta || !resetEqual(plan.Snapshot().Equity(), facts.PostCloseWallet) {
		return StoredPlanRevision{}, ErrPaperWriteConflict
	}
	payload, err := model.EncodeTradePlan(plan)
	if err != nil {
		return StoredPlanRevision{}, ErrPaperWriteConflict
	}
	stored, err := storePlanRevisionTx(ctx, tx, plan, payload)
	if err != nil {
		return StoredPlanRevision{}, errors.Join(ErrPaperWriteConflict, err)
	}
	verified, err := readPaperResetRecovery(ctx, tx, key.Scope, key.RunID)
	if err != nil || verified.OpenPlan.Hash() != stored.Plan.Hash() {
		return StoredPlanRevision{}, errors.Join(ErrPaperWriteConflict, err)
	}
	if err := tx.Commit(); err != nil {
		return StoredPlanRevision{}, errors.Join(ErrPaperWriteUnknown, ctx.Err())
	}
	return stored, nil
}
