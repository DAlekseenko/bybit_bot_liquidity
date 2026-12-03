package storage

import (
	"bytes"
	"database/sql"
	"errors"
	"testing"

	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/paperwire"
)

// resetRecoveryFixture сохраняет исходный reset-вход с ценой 100 и себестоимостью 90.
func resetRecoveryFixture(t *testing.T, cash bool) (*sql.DB, paperwire.InputRecord) {
	t.Helper()
	db := openTestPostgres(t)
	ctx := t.Context()
	migrationResult(t, MigrateMomentumPostgres(ctx, db), nil)
	d := paperInputFixture(t, nil, 1, paperwire.InputRecord{}, "", "paper/reset", true).Values()
	dec := func(s string) model.Decimal { return testQty(t, s) }
	d.Profile.Parameters.FeeRate = dec("0.01")
	_, profile, err := paperwire.EncodeProfile(d.Profile)
	migrationResult(t, err, nil)
	raw, _, err := d.Run.Config.Snapshot()
	migrationResult(t, err, nil)
	raw = bytes.ReplaceAll(raw, []byte(d.Run.Config.Values().ModelID), []byte(profile))
	d.Run.Config, err = config.Parse(bytes.ReplaceAll(raw, []byte("baseline_delta_1x"), []byte("isolated_weekly_reset")))
	migrationResult(t, err, nil)
	_, hash, _ := d.Run.Config.Snapshot()
	positions := d.Cutoff.Positions
	prices, qty := d.Plan.Snapshot().Prices(), d.Plan.Snapshot().Positions()
	symbol := d.Plan.Targets()[0].Symbol
	prices[symbol] = dec("100")
	d.Cutoff.WalletUSDT, d.Cutoff.EquityUSDT = dec("1000"), dec("1000")
	if !cash {
		positions[symbol] = model.LongPosition{Quantity: dec("1"), CostBasisUSDT: dec("90")}
		qty[symbol] = dec("1")
		d.Cutoff.EquityUSDT = dec("1010")
		d.Fills = []model.ConfirmedFill{{ExecutionID: "expected", Symbol: symbol, Side: model.FillSell, Quantity: dec("1"), ExecutionPrice: dec("100"), FeeUSDT: dec("1"), ExecutedAt: d.Run.ScheduledAt}}
	}
	d.Before = d.Cutoff
	d.ExpectedAfter = d.Cutoff
	snap, err := model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "paper", AccountID: d.Run.AccountID, ConfigVersion: d.Run.Config.Values().ProfileVersion, CapturedAt: d.Run.ScheduledAt, Equity: d.Cutoff.EquityUSDT, Prices: prices, Positions: qty})
	migrationResult(t, err, nil)
	meta := d.Plan.Metadata()
	meta.ProfileID, meta.FormulaID, meta.ConfigHash, meta.ModelID = "isolated_weekly_reset", "close", hash, profile
	d.Plan, err = model.NewTradePlan(model.PlanInput{Snapshot: snap, Targets: d.Plan.Targets(), Metadata: meta})
	migrationResult(t, err, nil)
	input, err := paperwire.EncodeInputRecord(d)
	migrationResult(t, err, nil)
	_, err = CreateOrReadRebalanceRun(ctx, db, RebalanceRunInput(d.Run))
	migrationResult(t, err, nil)
	_, err = StorePaperInput(ctx, db, input)
	migrationResult(t, err, nil)
	return db, input
}

// resetRecoveryOpen строит следующую ревизию с явно заданной post-close equity.
func resetRecoveryOpen(t *testing.T, input paperwire.InputRecord, equity string) model.TradePlan {
	t.Helper()
	d := input.Values()
	targets := d.Plan.Targets()
	targets[0].Quantity = testQty(t, "2")
	positions := d.Plan.Snapshot().Positions()
	for s := range positions {
		positions[s] = model.Zero()
	}
	snap, err := model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "paper", AccountID: d.Run.AccountID, ConfigVersion: d.Run.Config.Values().ProfileVersion, CapturedAt: d.Run.ScheduledAt, Equity: testQty(t, equity), Prices: d.Plan.Snapshot().Prices(), Positions: positions})
	migrationResult(t, err, nil)
	meta := d.Plan.Metadata()
	meta.Revision, meta.PreviousHash, meta.FormulaID = 2, d.Plan.Hash(), "D-02"
	plan, err := model.NewTradePlan(model.PlanInput{Snapshot: snap, Targets: targets, Metadata: meta})
	migrationResult(t, err, nil)
	return plan
}

// TestPaperResetRecoveryRestart проходит обе ревизии с новыми пулами после промежуточных fills.
func TestPaperResetRecoveryRestart(t *testing.T) {
	db, input := resetRecoveryFixture(t, false)
	ctx := t.Context()
	d := input.Values()
	scope := ControlScope(input.Header().Scope)
	sym := d.Plan.Targets()[0].Symbol
	read := func(phase string) PaperResetRecovery {
		t.Helper()
		got, err := ReadPaperResetRecovery(ctx, completionPool(t, db), scope, d.Run.RunID)
		if err != nil || got.Phase != phase {
			t.Fatalf("want %s got %s err %v", phase, got.Phase, err)
		}
		return got
	}
	read("await_close_plan")
	save := func(p model.TradePlan) {
		t.Helper()
		_, err := StorePlanRevision(ctx, db, p)
		migrationResult(t, err, nil)
	}
	save(d.Plan)
	intent := func(p model.TradePlan, seed string, side model.FillSide, q string) string {
		t.Helper()
		id, err := PaperIntentIdentity(seed, 0)
		migrationResult(t, err, nil)
		err = RecordOrderIntent(ctx, db, OrderIntent{IntentID: id, OrderLinkID: id, RunID: d.Run.RunID, PlanHash: p.Hash(), PlanRevision: p.Metadata().Revision, Environment: "paper", AccountID: d.Run.AccountID, Symbol: sym, Side: side, ReduceOnly: side == model.FillSell, Quantity: testQty(t, q)})
		migrationResult(t, err, nil)
		return id
	}
	fill := func(link, id string, side model.FillSide, q, fee string) {
		t.Helper()
		_, err := RecordFill(ctx, db, "paper", d.Run.AccountID, link, model.ConfirmedFill{ExecutionID: id, Symbol: sym, Side: side, Quantity: testQty(t, q), ExecutionPrice: testQty(t, "100"), FeeUSDT: testQty(t, fee), ExecutedAt: d.Run.ScheduledAt})
		migrationResult(t, err, nil)
	}
	closeID := intent(d.Plan, input.Hash(), model.FillSell, "1")
	fill(closeID, "c1", model.FillSell, "0.4", "0.4")
	partial := read("closing")
	if !resetEqual(partial.CloseRemaining[sym], testQty(t, "0.6")) {
		t.Fatal("неверный остаток закрытия")
	}
	fill(closeID, "c2", model.FillSell, "0.6", "0.6")
	for range 2 {
		if !resetEqual(read("await_open_plan").PostCloseWallet, testQty(t, "1009")) {
			t.Fatal("неверный кошелёк закрытия")
		}
	}
	open := resetRecoveryOpen(t, input, "1009")
	save(open)
	read("opening")
	openID := intent(open, open.Hash(), model.FillBuy, "2")
	fill(openID, "o1", model.FillBuy, "0.5", "0.5")
	got := read("opening")
	if !resetEqual(got.OpenRemaining[sym], testQty(t, "1.5")) || !resetEqual(got.Wallet, testQty(t, "1008.5")) {
		t.Fatal("неверный opening wallet или остаток")
	}
	fill(openID, "o2", model.FillBuy, "1.5", "1.5")
	done := read("await_completion")
	if len(done.OpenRemaining) != 0 || !resetEqual(done.Wallet, testQty(t, "1007")) {
		t.Fatal("неверный финал")
	}
	migrationValue(t, db, "SELECT count(*) FROM momentum.fills", "4")
	scope.AccountID = "paper/other"
	_, err := ReadPaperResetRecovery(ctx, db, scope, d.Run.RunID)
	migrationResult(t, err, ErrPaperFactsAbsent)
}

// TestPaperResetRecoveryRejects проверяет cash, преждевременную вторую ревизию и подмену equity.
func TestPaperResetRecoveryRejects(t *testing.T) {
	for _, cash := range []bool{false, true} {
		db, input := resetRecoveryFixture(t, cash)
		ctx := t.Context()
		d := input.Values()
		scope := ControlScope(input.Header().Scope)
		_, err := StorePlanRevision(ctx, db, d.Plan)
		migrationResult(t, err, nil)
		got, err := ReadPaperResetRecovery(ctx, db, scope, d.Run.RunID)
		migrationResult(t, err, nil)
		if cash && (got.Phase != "await_open_plan" || !resetEqual(got.Wallet, testQty(t, "1000"))) {
			t.Fatal("не подтверждён cash")
		}
		_, err = StorePlanRevision(ctx, db, resetRecoveryOpen(t, input, "999"))
		migrationResult(t, err, nil)
		got, err = ReadPaperResetRecovery(ctx, db, scope, d.Run.RunID)
		if !errors.Is(err, ErrPaperFactsCorrupt) || got.Phase != "" {
			t.Fatalf("принят неподтверждённый reset: %s %v", got.Phase, err)
		}
	}
}

// TestPaperResetRecoveryRejectsFacts блокирует UNKNOWN, неожиданную фазу, комиссию и повреждённую проводку.
func TestPaperResetRecoveryRejectsFacts(t *testing.T) {
	for _, kind := range []string{"unknown", "foreign-link", "fee", "ledger"} {
		t.Run(kind, func(t *testing.T) {
			db, input := resetRecoveryFixture(t, false)
			ctx := t.Context()
			d := input.Values()
			_, err := StorePlanRevision(ctx, db, d.Plan)
			migrationResult(t, err, nil)
			id, err := PaperIntentIdentity(input.Hash(), 0)
			migrationResult(t, err, nil)
			if kind == "foreign-link" {
				id = "unbound"
			}
			sym := d.Plan.Targets()[0].Symbol
			err = RecordOrderIntent(ctx, db, OrderIntent{IntentID: id, OrderLinkID: id, AccountID: d.Run.AccountID, Environment: "paper", RunID: d.Run.RunID, PlanRevision: 1, PlanHash: d.Plan.Hash(), Quantity: testQty(t, "1"), ReduceOnly: true, Side: model.FillSell, Symbol: sym})
			migrationResult(t, err, nil)
			switch kind {
			case "unknown":
				migrationResult(t, SetOrderIntentState(ctx, db, "paper", d.Run.AccountID, id, "UNKNOWN"), nil)
			case "ledger", "fee":
				fill := d.Fills[0]
				if kind == "fee" {
					fill.FeeUSDT = testQty(t, "0.7")
				}
				_, err := RecordFill(ctx, db, "paper", d.Run.AccountID, id, fill)
				migrationResult(t, err, nil)
				if kind == "ledger" {
					paperSchemaExec(t, db, "", `ALTER TABLE momentum.ledger_entries DISABLE TRIGGER USER;
					UPDATE momentum.ledger_entries SET amount_usdt=0 WHERE kind='FEE'; ALTER TABLE momentum.ledger_entries ENABLE TRIGGER USER`)
				}
			}
			got, err := ReadPaperResetRecovery(ctx, completionPool(t, db), ControlScope(input.Header().Scope), d.Run.RunID)
			if err == nil || got.Phase != "" || got.Input.Hash() != "" {
				t.Fatalf("противоречивые факты %s приняты", kind)
			}
		})
	}
}
