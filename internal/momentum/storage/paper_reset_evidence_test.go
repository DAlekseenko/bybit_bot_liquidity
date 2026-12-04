package storage

import (
	"testing"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/paperwire"
)

// TestPaperResetEvidence сверяет обе ревизии, receipt и фактические проводки после повторного открытия пула.
func TestPaperResetEvidence(t *testing.T) {
	db, input := resetRecoveryFixture(t, false)
	ctx := t.Context()
	d := input.Values()
	scope := ControlScope(input.Header().Scope)
	cfg := d.Run.Config
	paperRequire(t, db, PaperCommandRequest{Scope: scope, Config: &cfg, ConfigHash: input.Header().ConfigHash, Action: "INITIALIZE", Actor: "SYSTEM", ActorID: "system/test", CommandID: "reset-init", Kind: "initialize", Reason: "test"}, nil)
	_, err := StorePlanRevision(ctx, db, d.Plan)
	migrationResult(t, err, nil)
	apply := func(p model.TradePlan, seed string, fill model.ConfirmedFill) {
		t.Helper()
		link, err := PaperIntentIdentity(seed, 0)
		migrationResult(t, err, nil)
		err = RecordOrderIntent(ctx, db, OrderIntent{IntentID: link, OrderLinkID: link, RunID: d.Run.RunID, Environment: "paper", AccountID: scope.AccountID, PlanRevision: p.Metadata().Revision, PlanHash: p.Hash(), Symbol: fill.Symbol, Side: fill.Side, ReduceOnly: fill.Side == model.FillSell, Quantity: fill.Quantity})
		migrationResult(t, err, nil)
		_, err = RecordFill(ctx, db, "paper", scope.AccountID, link, fill)
		migrationResult(t, err, nil)
	}
	closeFill := d.Fills[0]
	apply(d.Plan, input.Hash(), closeFill)
	open := resetRecoveryOpen(t, input, "1009")
	_, err = StorePlanRevision(ctx, db, open)
	migrationResult(t, err, nil)
	pool := completionPool(t, db)
	facts, err := ReadPaperRunFacts(ctx, pool, scope, d.Run.RunID)
	migrationResult(t, err, nil)
	if facts.Plan.Hash() != open.Hash() || facts.Completed || len(facts.Fills()) != 1 {
		t.Fatal("неверное состояние перед открытием")
	}
	buy := closeFill
	buy.ExecutionID, buy.Side, buy.Quantity, buy.FeeUSDT = "second-fill", model.FillBuy, testQty(t, "2"), testQty(t, "2")
	actual := d.ExpectedAfter
	actual.Positions[buy.Symbol] = model.LongPosition{Quantity: buy.Quantity, CostBasisUSDT: testQty(t, "200")}
	actual.WalletUSDT, actual.EquityUSDT = testQty(t, "1007"), testQty(t, "1007")
	doc := paperwire.ResolutionDocument{InputHash: input.Hash(), RunID: d.Run.RunID, PlanHash: open.Hash(), Kind: "COMPLETED", ResolvedAt: d.Run.ScheduledAt, ActualAfter: actual, Fills: []model.ConfirmedFill{closeFill, buy}}
	for index, fill := range doc.Fills {
		doc.Remaining = append(doc.Remaining, paperwire.IntentRemainder{IntentIndex: index, Symbol: fill.Symbol, Side: fill.Side, Requested: fill.Quantity, Confirmed: fill.Quantity, Remaining: model.Zero()})
	}
	record, err := paperwire.EncodeResolutionRecord(doc, input)
	migrationResult(t, err, nil)
	c := RunCompletion{RunID: d.Run.RunID, PlanRevision: 2, PlanHash: open.Hash(), Outcome: RunCompleted, Reason: string(record.Payload())}
	premature := func() {
		tx, err := db.BeginTx(ctx, nil)
		migrationResult(t, err, nil)
		defer tx.Rollback()
		_, err = tx.ExecContext(ctx, `INSERT INTO momentum.run_completions(run_id,outcome,plan_revision,plan_hash,reason) VALUES($1,'COMPLETED',2,decode($2,'hex'),$3)`, d.Run.RunID, open.Hash(), c.Reason)
		migrationResult(t, err, nil)
		_, err = readPaperRunLifecycle(ctx, tx, scope, d.Run.RunID)
		migrationResult(t, err, ErrPaperRunLifecycleCorrupt)
	}
	premature()
	apply(open, open.Hash(), buy)
	_, err = CompleteRebalanceRun(ctx, db, c)
	migrationResult(t, err, nil)
	facts, err = ReadPaperRunFacts(ctx, pool, scope, d.Run.RunID)
	migrationResult(t, err, nil)
	if !facts.Completed || facts.Completion.PlanRevision != 2 || len(facts.Fills()) != 2 {
		t.Fatal("потеряны фактические строки")
	}
	got, found, err := ReadPaperCompletion(ctx, pool, input)
	requireCompletion(t, got, found, err, c.Reason, record.Hash(), nil)
	_, err = ReadPaperResetRecovery(ctx, pool, scope, d.Run.RunID)
	migrationResult(t, err, ErrPaperFactsCorrupt)
	for _, alter := range []func(*paperwire.ResolutionDocument){
		func(d *paperwire.ResolutionDocument) { d.ActualAfter.WalletUSDT = testQty(t, "9") },
		func(d *paperwire.ResolutionDocument) { d.Remaining = nil },
		func(d *paperwire.ResolutionDocument) { d.Fills[1].ExecutionID = "missing" },
		func(d *paperwire.ResolutionDocument) { d.Fills[1].ExecutionPrice = testQty(t, "1") },
		func(d *paperwire.ResolutionDocument) {
			d.ActualAfter.Positions[buy.Symbol] = model.LongPosition{Quantity: testQty(t, "1"), CostBasisUSDT: testQty(t, "200")}
		},
	} {
		changed := record.Values()
		alter(&changed)
		invalid, err := paperwire.EncodeResolutionRecord(changed, input)
		migrationResult(t, err, nil)
		tx, err := db.BeginTx(ctx, nil)
		migrationResult(t, err, nil)
		_, err = tx.ExecContext(ctx, "ALTER TABLE momentum.run_completions DISABLE TRIGGER USER")
		migrationResult(t, err, nil)
		_, err = tx.ExecContext(ctx, "UPDATE momentum.run_completions SET reason=$1 WHERE run_id=$2", string(invalid.Payload()), d.Run.RunID)
		migrationResult(t, err, nil)
		_, err = readPaperRunLifecycle(ctx, tx, scope, d.Run.RunID)
		migrationResult(t, err, ErrPaperRunLifecycleCorrupt)
		migrationResult(t, tx.Rollback(), nil)
	}
}
