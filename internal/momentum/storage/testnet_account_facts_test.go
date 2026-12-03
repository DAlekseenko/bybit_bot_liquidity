package storage

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/model"
)

// factsFixture сохраняет эталонный запуск, ревизию плана и открывает контроль области.
func factsFixture(t *testing.T) (*sql.DB, ControlScope, model.PlanInput) {
	t.Helper()
	db, scope, in, _ := testnetBindingFixture(t, false)
	_, err := StorePlanRevision(t.Context(), db, planRepositoryPlan(t, in))
	migrationResult(t, err, nil)
	bindControl(t, db, scope, 1, "ACTIVE", "INITIALIZE", in.Metadata.ConfigHash)
	return db, scope, in
}

// historicalPlan сохраняет другую версию конфигурации и план для указанной области.
func historicalPlan(t *testing.T, db *sql.DB, scope ControlScope, in model.PlanInput) model.PlanInput {
	t.Helper()
	raw, err := os.ReadFile("../../../configs/momentum.testnet.example.yaml")
	migrationResult(t, err, nil)
	raw = bytes.ReplaceAll(raw, []byte("testnet-subaccount"), []byte(scope.AccountID))
	raw = bytes.ReplaceAll(raw, []byte("momentum-v1"), []byte(scope.StrategyID))
	raw = bytes.ReplaceAll(raw, []byte("poll_interval: 30s"), []byte("poll_interval: 15s"))
	cfg, err := config.Parse(raw)
	migrationResult(t, err, nil)
	in.Metadata.RunID = "old-" + scope.StrategyID
	in.Metadata.StrategyID = scope.StrategyID
	in.Metadata.ScheduledAt = in.Metadata.ScheduledAt.Add(-7 * 24 * time.Hour)
	base := in.Snapshot
	in.Snapshot, err = model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "testnet", AccountID: scope.AccountID,
		ConfigVersion: base.ConfigVersion(), CapturedAt: base.CapturedAt(), Equity: base.Equity(), Prices: base.Prices(), Positions: base.Positions()})
	migrationResult(t, err, nil)
	run, err := CreateOrReadRebalanceRun(t.Context(), db, RebalanceRunInput{RunID: in.Metadata.RunID, AccountID: scope.AccountID,
		StrategyID: scope.StrategyID, ScheduledAt: in.Metadata.ScheduledAt, Config: cfg})
	migrationResult(t, err, nil)
	in.Metadata.ConfigHash = run.ConfigHash
	_, err = StorePlanRevision(t.Context(), db, planRepositoryPlan(t, in))
	migrationResult(t, err, nil)
	return in
}

// factIntent сохраняет намерение, причём переданная область может намеренно отличаться от плана.
func factIntent(t *testing.T, db *sql.DB, scope ControlScope, plan model.PlanInput, link string, side model.FillSide, qty string) OrderIntent {
	t.Helper()
	i := OrderIntent{IntentID: link, Environment: scope.Environment, AccountID: scope.AccountID, OrderLinkID: link,
		RunID: plan.Metadata.RunID, PlanRevision: plan.Metadata.Revision, PlanHash: planRepositoryPlan(t, plan).Hash(),
		Symbol: "BTCUSDT", Side: side, Quantity: testQty(t, qty)}
	migrationResult(t, RecordOrderIntent(t.Context(), db, i), nil)
	return i
}

// factFill сохраняет подтверждённое исполнение и обе штатные проводки.
func factFill(t *testing.T, db *sql.DB, it OrderIntent, id, qty string) {
	t.Helper()
	f := testFill(t, id, qty)
	f.Side = it.Side
	_, err := RecordFill(t.Context(), db, it.Environment, it.AccountID, it.OrderLinkID, f)
	migrationResult(t, err, nil)
}

// requireFactsFailure исключает частичные результаты при ошибке.
func requireFactsFailure(t *testing.T, ctx context.Context, db *sql.DB, scope ControlScope, run string, limits TestnetFactsLimits, want error) {
	t.Helper()
	result, err := ReadTestnetAccountFacts(ctx, db, scope, run, limits)
	if !errors.Is(err, want) || !reflect.DeepEqual(result, TestnetAccountFacts{}) {
		t.Fatalf("получено %v, ожидалось %v, выдано намерений %d", err, want, len(result.Intents))
	}
}

// TestTestnetAccountFacts сверяет все запуски, снимок при конкурентной записи и точную дельту количества.
func TestTestnetAccountFacts(t *testing.T) {
	db, scope, in := factsFixture(t)
	run, ctx, limits := in.Metadata.RunID, t.Context(), TestnetFactsLimits{3, 2}
	empty, err := ReadTestnetAccountFacts(ctx, db, scope, run, limits)
	migrationResult(t, err, nil)
	if empty.Binding.RunID != run || len(empty.Fills)+len(empty.Intents)+len(empty.NetFilledQty) != 0 {
		t.Fatal("ошибка пустого снимка")
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	migrationResult(t, err, nil)
	defer tx.Rollback()
	_, err = readTestnetAccountFacts(ctx, tx, scope, run, limits)
	migrationResult(t, err, nil)
	fresh := completionPool(t, db)
	old := historicalPlan(t, fresh, scope, in)
	if old.Metadata.ConfigHash == in.Metadata.ConfigHash {
		t.Fatal("в тесте должны быть две разные конфигурации")
	}
	buy := factIntent(t, fresh, scope, old, "old-buy", model.FillBuy, "1")
	factFill(t, fresh, buy, "exec-buy", "1")
	unknown := factIntent(t, fresh, scope, old, "old-unknown", model.FillBuy, "0.1")
	migrationResult(t, SetOrderIntentState(ctx, fresh, scope.Environment, scope.AccountID, unknown.OrderLinkID, "UNKNOWN"), nil)
	_, err = CompleteRebalanceRun(ctx, fresh, RunCompletion{RunID: old.Metadata.RunID, Outcome: RunCompleted, PlanRevision: 1,
		PlanHash: buy.PlanHash, Reason: "test"})
	migrationResult(t, err, nil)
	sell := factIntent(t, fresh, scope, in, "sell", model.FillSell, "0.5")
	factFill(t, fresh, sell, "exec-sell", "0.25")
	migrationResult(t, SetOrderIntentState(ctx, fresh, scope.Environment, scope.AccountID, sell.OrderLinkID, "CANCELLED"), nil)
	for _, kind := range []string{"FUNDING", "TRANSFER"} {
		e := CashLedgerEntry{Environment: "testnet", AccountID: scope.AccountID, Kind: kind, SourceID: "src",
			AmountUSDT: testQty(t, "50"), OccurredAt: time.Now().UTC()}
		if kind == "FUNDING" {
			e.Symbol = "BTCUSDT"
		}
		_, err := RecordCashLedgerEntry(ctx, fresh, e)
		migrationResult(t, err, nil)
	}
	still, err := readTestnetAccountFacts(ctx, tx, scope, run, limits)
	migrationResult(t, err, nil)
	if !reflect.DeepEqual(still, empty) {
		t.Fatal("другой пул изменил ранее открытый снимок")
	}
	migrationResult(t, tx.Commit(), nil)
	got, err := ReadTestnetAccountFacts(ctx, fresh, scope, run, limits)
	migrationResult(t, err, nil)
	if len(got.Intents) != 3 || len(got.Fills) != 2 || !paperAmountEqual("0.75", got.NetFilledQty["BTCUSDT"]) ||
		got.Fills[0].ExecutionID != "exec-buy" || !paperAmountEqual("0.1", got.Fills[1].FeeUSDT) {
		t.Fatal("не подтверждён полный журнал")
	}
	facts := map[string]TestnetIntentFact{}
	for _, it := range got.Intents {
		facts[it.OrderLinkID] = it
	}
	var created time.Time
	migrationResult(t, fresh.QueryRow("SELECT created_at FROM momentum.order_intents WHERE intent_id='old-unknown'").Scan(&created), nil)
	if facts["sell"].State != "CANCELLED" || !paperAmountEqual("0.25", facts["sell"].FilledQuantity) || facts["old-unknown"].State != "UNKNOWN" ||
		!facts["old-unknown"].CreatedAt.Equal(created) || facts["old-buy"].State != "FILLED" {
		t.Fatal("изменились сохранённые поля намерений")
	}
	requireFactsFailure(t, ctx, fresh, scope, run, TestnetFactsLimits{2, 2}, ErrTestnetFactsLimit)
	requireFactsFailure(t, ctx, fresh, scope, run, TestnetFactsLimits{3, 1}, ErrTestnetFactsLimit)
	requireFactsFailure(t, ctx, fresh, scope, run, TestnetFactsLimits{}, ErrExecutionArgument)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	requireFactsFailure(t, canceled, fresh, scope, run, limits, context.Canceled)
}

// TestTestnetAccountFactsScope различает изолированные области и конфликтную ссылку на чужой запуск.
func TestTestnetAccountFactsScope(t *testing.T) {
	for _, how := range []string{"other", "reverse-account", "reverse-environment", "forward-account", "forward-strategy"} {
		t.Run(how, func(t *testing.T) {
			db, scope, in := factsFixture(t)
			other := ControlScope{"testnet", "other-account", "other-strategy"}
			if how == "forward-strategy" {
				other.AccountID = scope.AccountID
			}
			hist := historicalPlan(t, db, other, in)
			switch how {
			case "other":
				factIntent(t, db, other, hist, "other", model.FillBuy, "1")
				result, err := ReadTestnetAccountFacts(t.Context(), db, scope, in.Metadata.RunID, TestnetFactsLimits{1, 1})
				if err != nil || len(result.Intents) != 0 {
					t.Fatalf("чужой счёт попал в результат: %v", err)
				}
				return
			case "reverse-account":
				factIntent(t, db, other, in, "wrong", model.FillBuy, "1")
			case "reverse-environment":
				scopeCopy := scope
				scopeCopy.Environment = "paper"
				factIntent(t, db, scopeCopy, in, "wrong", model.FillBuy, "1")
			default:
				factIntent(t, db, scope, hist, "wrong", model.FillBuy, "1")
			}
			requireFactsFailure(t, t.Context(), db, scope, in.Metadata.RunID, TestnetFactsLimits{1, 1}, ErrExecutionConflict)
		})
	}
}

// TestTestnetAccountFactsIntegrity отвергает несогласованные проводки и состояния исполнения.
func TestTestnetAccountFactsIntegrity(t *testing.T) {
	db, scope, in := factsFixture(t)
	it := factIntent(t, db, scope, in, "order", model.FillBuy, "1")
	factFill(t, db, it, "exec", "0.5")
	// Только одноразовая БД: проверяем ошибки чтения повреждённых исторических данных.
	marketStatement(t, db, "ALTER TABLE momentum.ledger_entries DISABLE TRIGGER ledger_entries_immutable, DROP CONSTRAINT ledger_entries_check1; ALTER TABLE momentum.fills DISABLE TRIGGER fills_immutable", true)
	for _, q := range []string{
		"UPDATE momentum.ledger_entries SET amount_usdt=1 WHERE kind='FILL'",
		"UPDATE momentum.ledger_entries SET amount_usdt=1 WHERE kind='FEE'",
		"UPDATE momentum.ledger_entries SET occurred_at=occurred_at + interval '1 second' WHERE kind='FEE'",
		"UPDATE momentum.ledger_entries SET symbol='ETHUSDT' WHERE kind='FILL'",
		"DELETE FROM momentum.ledger_entries WHERE kind='FEE'",
		`INSERT INTO momentum.ledger_entries SELECT environment,account_id,kind,'extra',execution_id,symbol,amount_usdt,occurred_at
 FROM momentum.ledger_entries WHERE kind='FEE'`,
		"UPDATE momentum.fills SET side='SELL'",
		"UPDATE momentum.order_intents SET state='FILLED'",
		"UPDATE momentum.order_intents SET state='UNKNOWN'",
	} {
		tx := candleReadTx(t, db, sql.TxOptions{})
		executionRowsExec(t, tx, 1, q)
		result, err := readTestnetAccountFacts(t.Context(), tx, scope, in.Metadata.RunID, TestnetFactsLimits{1, 1})
		if !errors.Is(err, ErrExecutionConflict) || !reflect.DeepEqual(result, TestnetAccountFacts{}) {
			t.Fatalf("%s: %v", q, err)
		}
		migrationResult(t, tx.Rollback(), nil)
	}
	_, err := db.Exec("UPDATE momentum.fills SET quantity=2; UPDATE momentum.ledger_entries SET amount_usdt=-180000 WHERE kind='FILL'")
	migrationResult(t, err, nil)
	requireFactsFailure(t, t.Context(), db, scope, in.Metadata.RunID, TestnetFactsLimits{1, 1}, ErrExecutionConflict)
}

// TestTestnetAccountFactsNetSell сохраняет отрицательную дельту без предположения о начальной позиции.
func TestTestnetAccountFactsNetSell(t *testing.T) {
	db, scope, in := factsFixture(t)
	it := factIntent(t, db, scope, in, "only-sell", model.FillSell, "0.4")
	factFill(t, db, it, "sell-fill", "0.4")
	got, err := ReadTestnetAccountFacts(t.Context(), db, scope, in.Metadata.RunID, TestnetFactsLimits{1, 1})
	migrationResult(t, err, nil)
	if !paperAmountEqual("-0.4", got.NetFilledQty["BTCUSDT"]) {
		t.Fatal("утерян знак изменения количества по подтверждённой продаже")
	}
}
