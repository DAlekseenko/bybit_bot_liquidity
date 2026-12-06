package recovery

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// amount строит точное тестовое значение.
func amount(t *testing.T, text string) model.Decimal {
	t.Helper()
	d, err := model.ParseAmount(text)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// journalFixture задаёт продажу с исполнениями до снимка, после него и ещё не записанным fill.
func journalFixture(t *testing.T) (storage.TestnetAccountFacts, bybit.StartupEvidence, map[string]model.Decimal) {
	t.Helper()
	start := time.Unix(1700000000, 0).UTC()
	one, two := amount(t, "1"), amount(t, "2")
	const symbol = "BTCUSDT"
	snap, err := model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "testnet", AccountID: "alias", ConfigVersion: "v1", CapturedAt: start, Equity: one, Prices: map[string]model.Decimal{symbol: one}})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := model.NewTradePlan(model.PlanInput{Snapshot: snap, Metadata: model.PlanMetadata{RunID: "run", StrategyID: "s", ProfileID: "p", ModelID: "m", FormulaID: "f", ConfigHash: strings.Repeat("a", 64), ScheduledAt: start, EquityCutoffAt: start, Revision: 1}, Targets: []model.Target{{Symbol: symbol, Quantity: one}}})
	if err != nil {
		t.Fatal(err)
	}
	it := storage.TestnetIntentFact{OrderIntent: storage.OrderIntent{OrderLinkID: "cm-a", Symbol: symbol, Side: model.FillSell, Quantity: amount(t, "5"), PlanHash: plan.Hash()}, State: "PARTIALLY_FILLED", FilledQuantity: two}
	row := func(id string, at time.Time) bybit.ExecutionRecord {
		fill := model.ConfirmedFill{ExecutionID: id, ExecutedAt: at, Quantity: one, ExecutionPrice: two, FeeUSDT: amount(t, "0.01"), Side: it.Side, Symbol: symbol}
		return bybit.ExecutionRecord{OrderID: "order", OrderLinkID: it.OrderLinkID, ExecType: "Trade", ExecutionID: id, Symbol: symbol, At: at, Fill: fill, IsTrade: true}
	}
	old := row("old", start.Add(-time.Second))
	known := row("known", start.Add(time.Second))
	fresh := row("fresh", start.Add(2*time.Second))
	f := storage.TestnetAccountFacts{Binding: storage.TestnetRunBinding{Plan: storage.StoredPlanRevision{Plan: plan}}, Intents: []storage.TestnetIntentFact{it}, Fills: []storage.TestnetFillFact{{OrderLinkID: it.OrderLinkID, ConfirmedFill: old.Fill}, {OrderLinkID: it.OrderLinkID, ConfirmedFill: known.Fill}}, NetFilledQty: map[string]model.Decimal{symbol: amount(t, "-2")}}
	inv := model.AccountInventory{Positions: []model.AccountPosition{{Symbol: symbol, Side: "Buy", Size: amount(t, "8")}}, Orders: []model.AccountOrder{}}
	e := bybit.StartupEvidence{Windows: 1, HistoryPages: 2, Symbols: []string{symbol}, Start: start, End: start.Add(time.Hour), Inventory: inv, Executions: []bybit.ExecutionRecord{fresh, known}, Transactions: []bybit.TransactionRecord{{ID: "tx", Type: "TRADE", Symbol: symbol, OrderLinkID: it.OrderLinkID, TradeID: known.ExecutionID}}}
	e.Transactions = append(e.Transactions, bybit.TransactionRecord{ID: "tx-new", Type: "TRADE", Symbol: symbol, OrderLinkID: it.OrderLinkID, TradeID: fresh.ExecutionID})
	for i := range e.Transactions {
		tx := &e.Transactions[i]
		tx.TradeAmountsPresent = true
		tx.CashFlow = model.Zero()
		tx.Funding = model.Zero()
		tx.Fee = amount(t, "0.01")
		tx.Change = amount(t, "-0.01")
	}
	return f, e, map[string]model.Decimal{symbol: amount(t, "10")}
}

// TestStartupJournal проверяет подписанные абсолютные позиции, точный объём и идемпотентность repairs.
func TestStartupJournal(t *testing.T) {
	f, e, baseline := journalFixture(t)
	j, finding := BuildStartupJournal(f, e, baseline)
	if finding != nil {
		t.Fatal(finding)
	}
	if !equal(j.Input.Positions["BTCUSDT"], amount(t, "9")) || !equal(baseline["BTCUSDT"], amount(t, "10")) || !equal(j.ExpectedFilled["cm-a"], amount(t, "3")) || j.OrderIDs["cm-a"] != "order" {
		t.Fatal("неверное количество или идентификатор заявки")
	}
	j.Input.Lookups["cm-a"] = execution.BrokerLookup{Found: true, Status: "PartiallyFilled", CumExecQty: amount(t, "3")}
	r := execution.ReconcileStartup(j.Input)
	if len(r.Findings) != 0 || len(r.Repairs) != 1 || r.Repairs[0].Fill.ExecutionID != "fresh" {
		t.Fatalf("итог сверки %+v", r)
	}
}

// TestStartupJournalFailures проверяет, что спорное свидетельство не выдаёт даже частичного журнала.
func TestStartupJournalFailures(t *testing.T) {
	for _, kind := range []string{"baseline", "no-symbols", "no-pages", "stale", "dup-intent", "dup-stored", "dup-broker", "dup-tx", "unknown-type", "adl", "manual-fill", "wrong-link", "symbol", "side", "quantity", "price", "time", "fee", "cut", "miss", "overfill", "foreign-order", "orphan-order", "hedge", "mixed-orders", "unknown-transaction", "missing-transaction", "tx-fee", "tx-change", "tx-missing-amounts", "terminal", "zero-qty", "duplicate-position", "future-fill"} {
		t.Run(kind, func(t *testing.T) {
			f, e, b := journalFixture(t)
			stored := &f.Fills[1]
			switch kind {
			case "no-symbols":
				e.Symbols = []string{"ETHUSDT"}
			case "no-pages":
				e.HistoryPages = 0
			case "baseline":
				b = nil
			case "stale":
				f.Intents[0].PlanHash = "stale"
			case "dup-intent":
				f.Intents = append(f.Intents, f.Intents[0])
			case "dup-stored":
				f.Fills = append(f.Fills, *stored)
			case "dup-broker":
				e.Executions = append(e.Executions, e.Executions[0])
			case "dup-tx":
				e.Transactions = append(e.Transactions, e.Transactions[0])
			case "adl":
				e.Executions[0].ExecType = "AdlTrade"
			case "unknown-type":
				e.Executions[0].IsTrade = false
			case "manual-fill":
				e.Executions[0].OrderLinkID = ""
			case "wrong-link":
				stored.OrderLinkID = "cm-other"
			case "symbol":
				stored.Symbol = "ETHUSDT"
			case "side":
				stored.Side = model.FillBuy
			case "quantity":
				stored.Quantity = amount(t, "1.001")
			case "price":
				stored.ExecutionPrice = amount(t, "1.001")
			case "time":
				stored.ExecutedAt = stored.ExecutedAt.Add(time.Millisecond)
			case "fee":
				stored.FeeUSDT = amount(t, "0.001")
			case "cut":
				e.Executions[0].At = e.Start
				e.Executions[0].Fill.ExecutedAt = e.Start
			case "miss":
				e.Executions = e.Executions[:1]
			case "overfill":
				f.Intents[0].Quantity = amount(t, "2")
			case "foreign-order":
				e.Inventory.Orders = append(e.Inventory.Orders, model.AccountOrder{OrderID: "manual"})
			case "orphan-order":
				e.Inventory.Orders = append(e.Inventory.Orders, model.AccountOrder{OrderLinkID: "cm-unowned"})
			case "hedge":
				e.Inventory.Positions[0].PositionIdx = 1
			case "mixed-orders":
				e.Executions[0].OrderID = "other"
			case "tx-fee":
				e.Transactions[0].Fee = amount(t, "-0.01")
			case "tx-change":
				e.Transactions[0].Change = amount(t, "0.01")
			case "tx-missing-amounts":
				e.Transactions[0].TradeAmountsPresent = false
			case "missing-transaction":
				e.Transactions = e.Transactions[:1]
			case "unknown-transaction":
				e.Transactions[0].Type = "TRANSFER"
			case "terminal":
				f.Intents[0].State = "REJECTED"
			case "zero-qty":
				e.Executions[0].Fill.Quantity = model.Zero()
			case "duplicate-position":
				e.Inventory.Positions = append(e.Inventory.Positions, e.Inventory.Positions[0])
			case "future-fill":
				stored.ExecutedAt = e.End
			}
			got, why := BuildStartupJournal(f, e, b)
			if why == nil || why.Kind == "" || !reflect.DeepEqual(got, StartupJournal{}) {
				t.Fatalf("частичный журнал или нет finding: %+v", why)
			}
		})
	}
}

// TestHistoricCancelledFill сохраняет позднее подтверждение ранее отменённого намерения старого плана.
func TestHistoricCancelledFill(t *testing.T) {
	f, e, b := journalFixture(t)
	f.Intents[0].PlanHash = strings.Repeat("c", 64)
	f.Intents[0].State = "CANCELLED"
	j, why := BuildStartupJournal(f, e, b)
	if why != nil {
		t.Fatal(why)
	}
	r := execution.ReconcileStartup(j.Input)
	if len(r.Findings) != 0 || len(r.Repairs) != 1 || r.Repairs[0].Kind != execution.RepairRecordFill || r.Repairs[0].Fill.ExecutionID != "fresh" {
		t.Fatalf("аудит %+v", r)
	}
}

// TestTradeReceiptSignedFee проверяет rebate, расходы и явные нули без округления.
func TestTradeReceiptSignedFee(t *testing.T) {
	for _, tc := range [][2]string{{"0.001", "1.499"}, {"-0.001", "1.501"}, {"0", "1.5"}} {
		fee := amount(t, tc[0])
		tx := bybit.TransactionRecord{TradeAmountsPresent: true, CashFlow: amount(t, "2"), Funding: amount(t, "-0.5"), Fee: fee, Change: amount(t, tc[1])}
		if !consistentTradeAmounts(tx, model.ConfirmedFill{FeeUSDT: fee}) {
			t.Fatalf("комиссия %s", tc[0])
		}
	}
}

// TestStartupJournalCash проверяет подтверждение funding и переводов независимым полным набором движений.
func TestStartupJournalCash(t *testing.T) {
	f, e, b := journalFixture(t)
	if _, finding := BuildStartupJournal(f, e, b); finding != nil {
		t.Fatalf("legacy builder отклонил trade-only fixture: %+v", finding)
	}
	if got, finding := BuildStartupJournalWithCash(f, e, b, nil); finding == nil || !reflect.DeepEqual(got, StartupJournal{}) {
		t.Fatalf("typed builder принял nil cash для trade-only fixture: %+v", finding)
	}
	if _, finding := BuildStartupJournalWithCash(f, e, b, []execution.LedgerEntry{}); finding != nil {
		t.Fatalf("typed builder отклонил подтверждённый пустой cash window: %+v", finding)
	}
	tradeEvidence := e
	tradeEvidence.Transactions = append([]bybit.TransactionRecord(nil), e.Transactions...)
	tradeEvidence.Transactions[0].Funding = amount(t, "0.01")
	tradeEvidence.Transactions[0].Change = model.Zero()
	if _, finding := BuildStartupJournal(f, tradeEvidence, b); finding != nil {
		t.Fatalf("legacy поведение изменилось: %+v", finding)
	}
	if _, finding := BuildStartupJournalWithCash(f, tradeEvidence, b, []execution.LedgerEntry{}); finding == nil || finding.Kind != "transaction_unverified" {
		t.Fatalf("TRADE funding без отдельной проводки принят: %+v", finding)
	}
	tx := bybit.TransactionRecord{ID: "fund-1", Type: "SETTLEMENT", Symbol: "BTCUSDT", At: e.Start.Add(time.Minute),
		Funding: amount(t, "-0.25"), Change: amount(t, "-0.25")}
	e.Transactions = append(e.Transactions, tx)
	rows := []execution.BrokerTransaction{{ID: tx.ID, Type: tx.Type, Symbol: tx.Symbol, At: tx.At, Funding: tx.Funding, Change: tx.Change}}
	imp, err := execution.ImportTransactions(rows)
	if err != nil || len(imp.Entries) != 1 {
		t.Fatalf("импорт движения: %+v, %v", imp, err)
	}
	if _, finding := BuildStartupJournal(f, e, b); finding == nil || finding.Kind != "cash_movement_unverified" {
		t.Fatalf("legacy builder принял funding: %+v", finding)
	}
	if _, finding := BuildStartupJournalWithCash(f, e, b, imp.Entries); finding != nil {
		t.Fatalf("подтверждённое движение отклонено: %+v", finding)
	}
	transfer := bybit.TransactionRecord{ID: "transfer-1", Type: "TRANSFER_OUT", At: e.Start.Add(2 * time.Minute), Change: amount(t, "-3")}
	e.Transactions = append(e.Transactions, transfer)
	rows = append(rows, execution.BrokerTransaction{ID: transfer.ID, Type: transfer.Type, At: transfer.At, Change: transfer.Change})
	imp, err = execution.ImportTransactions(rows)
	if err != nil {
		t.Fatal(err)
	}
	if _, finding := BuildStartupJournalWithCash(f, e, b, imp.Entries); finding != nil {
		t.Fatalf("подтверждённый перевод отклонён: %+v", finding)
	}
	tests := []struct {
		name string
		cash []execution.LedgerEntry
	}{
		{name: "missing", cash: []execution.LedgerEntry{}},
		{name: "duplicate", cash: append(append([]execution.LedgerEntry{}, imp.Entries...), imp.Entries...)},
		{name: "amount", cash: []execution.LedgerEntry{{Kind: execution.LedgerFunding, SourceID: "fund-1", Symbol: "BTCUSDT", AmountUSDT: amount(t, "-0.2"), OccurredAt: tx.At}}},
		{name: "kind", cash: []execution.LedgerEntry{{Kind: execution.LedgerTransfer, SourceID: "fund-1", Symbol: "BTCUSDT", AmountUSDT: tx.Funding, OccurredAt: tx.At}}},
		{name: "timestamp", cash: []execution.LedgerEntry{{Kind: execution.LedgerFunding, SourceID: "fund-1", Symbol: "BTCUSDT", AmountUSDT: tx.Funding, OccurredAt: tx.At.Add(time.Second)}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, finding := BuildStartupJournalWithCash(f, e, b, tc.cash); finding == nil || finding.Kind != "cash_movement_unverified" {
				t.Fatalf("движение принято: %+v", finding)
			}
		})
	}
	if _, finding := BuildStartupJournalWithCash(f, e, b, nil); finding == nil {
		t.Fatal("nil набор движений принят как полный")
	}
}
