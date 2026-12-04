package storage

import (
	"errors"
	"testing"

	"bybit_bot_liquidity/internal/momentum/model"
)

// TestStorePaperResetOpening проверяет ограждения, отказ COMMIT и точный повтор сохранения второй ревизии.
func TestStorePaperResetOpening(t *testing.T) {
	db, input := resetRecoveryFixture(t, false)
	ctx := t.Context()
	d := input.Values()
	key := PaperWriteKey{Scope: ControlScope(input.Header().Scope), RunID: d.Run.RunID, InputHash: input.Hash()}
	cfg := d.Run.Config
	init := PaperCommandRequest{Scope: key.Scope, Config: &cfg, ConfigHash: input.Header().ConfigHash, Action: "INITIALIZE", Actor: "SYSTEM", ActorID: "system/test", CommandID: "init-reset", Kind: "initialize", Reason: "test"}
	paperRequire(t, db, init, nil)
	id := ownerID("reset-writer", key.Scope.StrategyID)
	id.Environment, id.AccountID = key.Scope.Environment, key.Scope.AccountID
	owner := acquireOwner(t, db, id, ownerT0)
	open := resetRecoveryOpen(t, input, "1009")
	build := func(f PaperResetRecovery) (model.TradePlan, error) {
		if !resetEqual(f.PostCloseWallet, testQty(t, "1009")) {
			t.Fatal("неподтверждённая equity")
		}
		return open, nil
	}
	_, err := StorePlanRevision(ctx, db, d.Plan)
	migrationResult(t, err, nil)
	_, err = StorePaperResetOpening(ctx, db, key, owner, build)
	migrationResult(t, err, ErrPaperWriteDenied)
	link, err := PaperIntentIdentity(input.Hash(), 0)
	migrationResult(t, err, nil)
	fill := d.Fills[0]
	err = RecordOrderIntent(ctx, db, OrderIntent{IntentID: link, OrderLinkID: link, RunID: key.RunID, Environment: "paper", AccountID: key.Scope.AccountID, PlanHash: d.Plan.Hash(), PlanRevision: 1, Side: model.FillSell, ReduceOnly: true, Quantity: fill.Quantity, Symbol: fill.Symbol})
	migrationResult(t, err, nil)
	_, err = RecordFill(ctx, db, "paper", key.Scope.AccountID, link, fill)
	migrationResult(t, err, nil)
	_, err = StorePaperResetOpening(ctx, completionPool(t, db), key, owner, build)
	migrationResult(t, err, ErrPaperWriteDenied)
	bad := key
	bad.InputHash = "wrong"
	_, err = StorePaperResetOpening(ctx, db, bad, owner, build)
	migrationResult(t, err, ErrPaperWriteConflict)
	paperSchemaExec(t, db, "", `CREATE CONSTRAINT TRIGGER refuse_open AFTER INSERT ON momentum.plan_revisions
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION momentum.reject_rebalance_run_mutation()`)
	_, err = StorePaperResetOpening(ctx, db, key, owner, build)
	migrationResult(t, err, ErrPaperWriteUnknown)
	_, err = ReadPlanRevision(ctx, completionPool(t, db), key.RunID, 2)
	migrationResult(t, err, ErrPlanRevisionAbsent)
	paperSchemaExec(t, db, "", "DROP TRIGGER refuse_open ON momentum.plan_revisions")
	for range 2 {
		got, err := StorePaperResetOpening(ctx, db, key, owner, build)
		migrationResult(t, err, nil)
		if got.Plan.Hash() != open.Hash() {
			t.Fatal("неверная сохранённая ревизия")
		}
	}
	saved, err := ReadPlanRevision(ctx, completionPool(t, db), key.RunID, 2)
	migrationResult(t, err, nil)
	if saved.Plan.Hash() != open.Hash() {
		t.Fatal("другой пул увидел иное открытие")
	}
	buy, err := PaperIntentIdentity(open.Hash(), 0)
	migrationResult(t, err, nil)
	err = RecordOrderIntent(ctx, db, OrderIntent{IntentID: buy, OrderLinkID: buy, RunID: key.RunID, Environment: "paper", AccountID: key.Scope.AccountID, PlanHash: open.Hash(), PlanRevision: 2, Side: model.FillBuy, Quantity: testQty(t, "2"), Symbol: fill.Symbol})
	migrationResult(t, err, nil)
	fill.Side, fill.ExecutionID = model.FillBuy, "opening-first"
	_, err = RecordFill(ctx, db, "paper", key.Scope.AccountID, buy, fill)
	migrationResult(t, err, nil)
	got, err := StorePaperResetOpening(ctx, db, key, owner, build)
	migrationResult(t, err, nil)
	if got.Plan.Hash() != open.Hash() {
		t.Fatal("изменение плана после частичного открытия")
	}
	badBuild := func(PaperResetRecovery) (model.TradePlan, error) { return resetRecoveryOpen(t, input, "1000"), nil }
	_, err = StorePaperResetOpening(ctx, db, key, owner, badBuild)
	migrationResult(t, err, ErrPaperWriteConflict)
	paperRequire(t, db, paperNext(init, "PAUSE_ENTRIES", "pause", "pause-open", 1), nil)
	_, err = StorePaperResetOpening(ctx, db, key, owner, build)
	if !errors.Is(err, ErrPaperWriteDenied) {
		t.Fatal("пауза не заблокировала открытие", err)
	}
	migrationValue(t, db, "SELECT count(*) FROM momentum.plan_revisions", "2")
	migrationValue(t, db, "SELECT count(*) FROM momentum.fills", "2")
}
