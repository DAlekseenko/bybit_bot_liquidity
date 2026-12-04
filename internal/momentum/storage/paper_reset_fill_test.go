package storage

import (
	"testing"

	"bybit_bot_liquidity/internal/momentum/model"
)

// TestPaperResetFill проверяет ограждение, конкуренцию, границу commit и обе ревизии на PostgreSQL.
func TestPaperResetFill(t *testing.T) {
	db, input := resetRecoveryFixture(t, false)
	ctx := t.Context()
	d := input.Values()
	closeFill := d.Fills[0]
	key := PaperResetFillKey{PaperWriteKey: PaperWriteKey{Scope: ControlScope(input.Header().Scope), RunID: d.Run.RunID, InputHash: input.Hash()}, PlanHash: d.Plan.Hash(), Symbol: closeFill.Symbol, Remaining: closeFill.Quantity}
	cfg := d.Run.Config
	init := PaperCommandRequest{Scope: key.Scope, Config: &cfg, ConfigHash: input.Header().ConfigHash, Action: "INITIALIZE", Actor: "SYSTEM", ActorID: "system/test", CommandID: "reset-init", Kind: "initialize", Reason: "test"}
	paperRequire(t, db, init, nil)
	id := ownerID("reset-fill", key.Scope.StrategyID)
	id.Environment, id.AccountID = key.Scope.Environment, key.Scope.AccountID
	owner := acquireOwner(t, db, id, ownerT0)
	_, err := StorePlanRevision(ctx, db, d.Plan)
	migrationResult(t, err, nil)
	link, err := PaperIntentIdentity(input.Hash(), 0)
	migrationResult(t, err, nil)
	intent := OrderIntent{IntentID: link, OrderLinkID: link, RunID: key.RunID, Environment: "paper", AccountID: key.Scope.AccountID, PlanHash: key.PlanHash, PlanRevision: 1, Side: model.FillSell, ReduceOnly: true, Quantity: closeFill.Quantity, Symbol: key.Symbol}
	fill := closeFill
	build := func(PaperResetRecovery) (OrderIntent, model.ConfirmedFill, error) { return intent, fill, nil }
	stale := key
	stale.Remaining = testQty(t, "0.5")
	fill.Quantity = stale.Remaining
	_, err = RecordPaperResetRemainder(ctx, db, owner, stale, build)
	migrationResult(t, err, ErrPaperWriteConflict)
	fill = closeFill
	paperSchemaExec(t, db, "", `CREATE CONSTRAINT TRIGGER refuse_fill AFTER INSERT ON momentum.fills DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION momentum.reject_rebalance_run_mutation()`)
	_, err = RecordPaperResetRemainder(ctx, db, owner, key, build)
	migrationResult(t, err, ErrPaperWriteUnknown)
	migrationValue(t, db, "SELECT count(*) FROM momentum.order_intents", "0")
	migrationValue(t, db, "SELECT count(*) FROM momentum.ledger_entries", "0")
	paperSchemaExec(t, db, "", "DROP TRIGGER refuse_fill ON momentum.fills")
	type attempt struct {
		fill PaperFillResult
		err  error
	}
	start := make(chan struct{})
	result := make(chan attempt, 2)
	for range 2 {
		go func() {
			<-start
			f, e := RecordPaperResetRemainder(ctx, db, owner, key, build)
			result <- attempt{f, e}
		}()
	}
	close(start)
	inserted := 0
	for range 2 {
		a := <-result
		migrationResult(t, a.err, nil)
		if !a.fill.Confirmed || !a.fill.InsertedKnown {
			t.Fatal("нет подтверждения исполнения")
		}
		if a.fill.Inserted {
			inserted++
		}
	}
	if inserted != 1 {
		t.Fatal("одно исполнение должно быть новым", inserted)
	}
	recovered, err := ReadPaperResetRecovery(ctx, completionPool(t, db), key.Scope, key.RunID)
	migrationResult(t, err, nil)
	if recovered.Phase != "await_open_plan" || !resetEqual(recovered.PostCloseWallet, testQty(t, "1009")) {
		t.Fatal("неверное закрытие")
	}
	open := resetRecoveryOpen(t, input, "1009")
	_, err = StorePlanRevision(ctx, db, open)
	migrationResult(t, err, nil)
	link, err = PaperIntentIdentity(open.Hash(), 0)
	migrationResult(t, err, nil)
	key.PlanHash, key.Remaining = open.Hash(), testQty(t, "2")
	fill.ExecutionID, fill.Side, fill.Quantity, fill.FeeUSDT = "open-full", model.FillBuy, key.Remaining, key.Remaining
	intent.IntentID, intent.OrderLinkID, intent.PlanHash, intent.PlanRevision = link, link, key.PlanHash, 2
	intent.Side, intent.Quantity, intent.ReduceOnly = model.FillBuy, key.Remaining, false
	for _, first := range []bool{true, false} {
		got, err := RecordPaperResetRemainder(ctx, db, owner, key, build)
		migrationResult(t, err, nil)
		if !got.Confirmed || got.Inserted != first {
			t.Fatal("повторная покупка")
		}
	}
	recovered, err = ReadPaperResetRecovery(ctx, completionPool(t, db), key.Scope, key.RunID)
	migrationResult(t, err, nil)
	if recovered.Phase != "await_completion" || !resetEqual(recovered.Wallet, testQty(t, "1007")) {
		t.Fatal("неверное открытие")
	}
	paperRequire(t, db, paperNext(init, "PAUSE_ENTRIES", "pause", "pause-open", 1), nil)
	_, err = RecordPaperResetRemainder(ctx, db, owner, key, build)
	migrationResult(t, err, ErrPaperWriteDenied)
	migrationValue(t, db, "SELECT count(*) FROM momentum.order_intents", "2")
	migrationValue(t, db, "SELECT count(*) FROM momentum.fills", "2")
	migrationValue(t, db, "SELECT count(*) FROM momentum.ledger_entries", "4")
}
