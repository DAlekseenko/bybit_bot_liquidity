// Package recovery проверяет свидетельства счёта перед диагностикой восстановления.
package recovery

import (
	"maps"
	"slices"
	"strings"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// StartupJournal хранит проверенные входы сверки, orderID и ожидаемое полное исполнение каждой заявки.
type StartupJournal struct {
	orderLinks     map[string]string
	Input          execution.StartupInput
	OrderIDs       map[string]string
	ExpectedFilled map[string]model.Decimal
	ActiveOrders   map[string]model.AccountOrder
}

// BuildStartupJournal сопоставляет проверенные локальные и биржевые факты с абсолютными позициями на начало окна.
func BuildStartupJournal(f storage.TestnetAccountFacts, e bybit.StartupEvidence, baseline map[string]model.Decimal) (StartupJournal, *execution.Finding) {
	return buildStartupJournal(f, e, baseline, nil)
}

// BuildStartupJournalWithCash сверяет funding и переводы с полным независимым набором проводок за интервал (Start, End).
// Начальная точка исключена, поскольку контрольная точка уже включает движения на Start; nil cash отклоняется.
func BuildStartupJournalWithCash(f storage.TestnetAccountFacts, e bybit.StartupEvidence, baseline map[string]model.Decimal, cash []execution.LedgerEntry) (StartupJournal, *execution.Finding) {
	if cash == nil {
		return refused("cash_evidence_unavailable", "window")
	}
	return buildStartupJournal(f, e, baseline, cash)
}

// buildStartupJournal строит журнал и при наличии cash сверяет непозиционные движения.
func buildStartupJournal(f storage.TestnetAccountFacts, e bybit.StartupEvidence, baseline map[string]model.Decimal, cash []execution.LedgerEntry) (StartupJournal, *execution.Finding) {
	if baseline == nil || e.Windows < 1 || e.HistoryPages < 1 || len(e.Symbols) == 0 || e.Start.IsZero() || !e.End.After(e.Start) || f.Binding.Plan.Plan.Hash() == "" || e.Inventory.Orders == nil || e.Inventory.Positions == nil {
		return refused(execution.FindingInvalidInput, "journal")
	}
	in := execution.StartupInput{Namespace: "cm-", LatestPlanHash: f.Binding.Plan.Plan.Hash(), Inventory: e.Inventory, Positions: maps.Clone(baseline), Lookups: map[string]execution.BrokerLookup{}}
	covered := map[string]bool{}
	for _, symbol := range e.Symbols {
		covered[symbol] = true
	}
	for _, s := range slices.Sorted(maps.Keys(baseline)) {
		if _, err := baseline[s].Cmp(model.Zero()); err != nil || !covered[s] {
			return refused("baseline_unverified", s)
		}
	}
	j := StartupJournal{Input: in, orderLinks: map[string]string{}, OrderIDs: map[string]string{}, ExpectedFilled: map[string]model.Decimal{}, ActiveOrders: map[string]model.AccountOrder{}}
	intents := map[string]storage.TestnetIntentFact{}
	ids := map[string]map[string]bool{}
	for _, it := range f.Intents {
		link := it.OrderLinkID
		if _, dup := intents[link]; dup || !covered[it.Symbol] || !strings.HasPrefix(link, "cm-") {
			return refused(execution.FindingInvalidInput, link)
		}
		state := execution.OrderState(it.State)
		if state != execution.StateCancelled && state != execution.StateRejected && state != execution.StateFilled && it.PlanHash != in.LatestPlanHash {
			return refused(execution.FindingStalePlan, link)
		}
		ids[link] = map[string]bool{}
		intents[link] = it
		j.ExpectedFilled[link] = it.FilledQuantity
		j.Input.Intents = append(j.Input.Intents, execution.StoredIntent{OrderLinkID: link, Symbol: it.Symbol, PlanHash: it.PlanHash, Side: it.Side, Quantity: it.Quantity, Filled: it.FilledQuantity, State: state, FillIDs: ids[link]})
	}
	local := map[string]storage.TestnetFillFact{}
	for _, sf := range f.Fills {
		link := sf.OrderLinkID
		if _, dup := local[sf.ExecutionID]; dup || ids[link] == nil || sf.ExecutionID == "" {
			return refused("stored_fill_conflict", sf.ExecutionID)
		}
		local[sf.ExecutionID] = sf
		ids[link][sf.ExecutionID] = true
	}
	trades := map[string]bybit.ExecutionRecord{}
	for _, x := range e.Executions {
		if !x.IsTrade || x.ExecType != "Trade" {
			return refused("nontrade_execution_unverified", x.ExecutionID)
		}
		it, known := intents[x.OrderLinkID]
		if !known {
			return refused(execution.FindingOrphanOrder, x.ExecutionID)
		}
		fill := x.Fill
		qty, qErr := fill.Quantity.Cmp(model.Zero())
		price, pErr := fill.ExecutionPrice.Cmp(model.Zero())
		_, feeErr := fill.FeeUSDT.Cmp(model.Zero())
		if _, dup := trades[x.ExecutionID]; dup || qErr != nil || qty <= 0 || pErr != nil || price <= 0 || feeErr != nil || x.ExecutionID == "" || x.ExecutionID != fill.ExecutionID || !x.At.Equal(fill.ExecutedAt) || !x.At.After(e.Start) || !x.At.Before(e.End) ||
			x.Symbol != fill.Symbol || it.Symbol != fill.Symbol || it.Side != fill.Side || it.State == "PENDING" || it.State == "REJECTED" || !j.matchOrderID(x.OrderLinkID, x.OrderID) {
			return refused("execution_conflict", x.ExecutionID)
		}
		if existing, ok := local[x.ExecutionID]; ok {
			if existing.OrderLinkID != x.OrderLinkID || !sameFill(existing.ConfirmedFill, fill) {
				return refused("stored_fill_conflict", x.ExecutionID)
			}
		} else {
			total, err := j.ExpectedFilled[x.OrderLinkID].Add(fill.Quantity)
			c, cmpErr := total.Cmp(it.Quantity)
			if err != nil || cmpErr != nil || c > 0 || it.State == "FILLED" {
				return refused("fill_quantity_conflict", x.ExecutionID)
			}
			j.ExpectedFilled[x.OrderLinkID] = total
		}
		trades[x.ExecutionID] = x
		j.Input.Fills = append(j.Input.Fills, execution.BrokerFill{OrderLinkID: x.OrderLinkID, Fill: fill})
	}
	for _, sf := range f.Fills {
		if sf.ExecutedAt.Before(e.Start) {
			continue
		}
		if _, ok := trades[sf.ExecutionID]; !ok {
			return refused("stored_fill_unverified", sf.ExecutionID)
		}
		base, ok := j.Input.Positions[sf.Symbol]
		if !ok {
			base = model.Zero()
		}
		var err error
		if sf.Side == model.FillSell {
			base, err = base.Sub(sf.Quantity)
		} else {
			base, err = base.Add(sf.Quantity)
		}
		if err != nil {
			return refused("position_unverified", sf.Symbol)
		}
		j.Input.Positions[sf.Symbol] = base
	}
	txIDs := map[string]bool{}
	settled := map[string]bool{}
	brokerCash := []execution.BrokerTransaction{}
	for _, tx := range e.Transactions {
		if tx.ID == "" || txIDs[tx.ID] {
			return refused("transaction_unverified", tx.ID)
		}
		txIDs[tx.ID] = true
		if tx.Type != "TRADE" {
			if cash == nil || !tx.At.After(e.Start) || !tx.At.Before(e.End) {
				return refused("cash_movement_unverified", tx.ID)
			}
			brokerCash = append(brokerCash, execution.BrokerTransaction{ID: tx.ID, Type: tx.Type, Symbol: tx.Symbol,
				CashFlow: tx.CashFlow, Funding: tx.Funding, Fee: tx.Fee, Change: tx.Change, At: tx.At})
			continue
		}
		x, ok := trades[tx.TradeID]
		if (cash != nil && !equal(tx.Funding, model.Zero())) || !ok || !consistentTradeAmounts(tx, x.Fill) || tx.Symbol != x.Symbol || tx.OrderLinkID != x.OrderLinkID {
			return refused("transaction_unverified", tx.ID)
		}
		if settled[tx.TradeID] {
			return refused("transaction_unverified", tx.ID)
		}
		settled[tx.TradeID] = true
	}
	if cash != nil && !matchCashMovements(brokerCash, cash) {
		return refused("cash_movement_unverified", "window")
	}
	for _, x := range e.Executions {
		if !settled[x.ExecutionID] {
			return refused("transaction_missing", x.ExecutionID)
		}
	}
	positions := map[string]bool{}
	for _, p := range e.Inventory.Positions {
		if positions[p.Symbol] || p.PositionIdx != 0 || (!covered[p.Symbol] && !equal(p.Size, model.Zero())) {
			return refused(execution.FindingForeignPosition, p.Symbol)
		}
		positions[p.Symbol] = true
	}
	for _, o := range e.Inventory.Orders {
		it, ok := intents[o.OrderLinkID]
		if !model.OrderOwnedBy(o, in.Namespace) {
			return refused(execution.FindingForeignOrder, o.OrderID)
		}
		if !ok {
			return refused(execution.FindingOrphanOrder, o.OrderLinkID)
		}
		if _, dup := j.ActiveOrders[o.OrderLinkID]; dup || !j.matchOrderID(o.OrderLinkID, o.OrderID) || o.Symbol != it.Symbol || strings.ToUpper(o.Side) != string(it.Side) || !equal(o.Qty, it.Quantity) || o.ReduceOnly != it.ReduceOnly || o.PositionIdx != 0 ||
			(it.State != "SENT" && it.State != "UNKNOWN" && it.State != "ACKNOWLEDGED" && it.State != "PARTIALLY_FILLED") {
			return refused("inventory_order_conflict", o.OrderID)
		}
		j.ActiveOrders[o.OrderLinkID] = o
	}
	return j, nil
}

// matchCashMovements требует взаимно однозначное равенство импортированных движений по ID, виду, символу, времени и сумме.
func matchCashMovements(rows []execution.BrokerTransaction, cash []execution.LedgerEntry) bool {
	imported, err := execution.ImportTransactions(rows)
	if err != nil || len(imported.Unexpected) != 0 || len(imported.Covered) != 0 || len(imported.Entries) != len(cash) {
		return false
	}
	byID := make(map[string]execution.LedgerEntry, len(cash))
	for _, entry := range cash {
		if entry.SourceID == "" || entry.OccurredAt.IsZero() || byID[entry.SourceID].SourceID != "" {
			return false
		}
		byID[entry.SourceID] = entry
	}
	for _, expected := range imported.Entries {
		actual, ok := byID[expected.SourceID]
		if !ok || actual.Kind != expected.Kind || actual.Symbol != expected.Symbol || !actual.OccurredAt.Equal(expected.OccurredAt) || !equal(actual.AmountUSDT, expected.AmountUSDT) {
			return false
		}
		delete(byID, expected.SourceID)
	}
	return len(byID) == 0
}

// matchOrderID требует единственного биржевого ID для всех наблюдений одной заявки.
func (j StartupJournal) matchOrderID(link, id string) bool {
	if id == "" || (j.OrderIDs[link] != "" && j.OrderIDs[link] != id) || (j.orderLinks[id] != "" && j.orderLinks[id] != link) {
		return false
	}
	j.OrderIDs[link], j.orderLinks[id] = id, link
	return true
}

// sameFill сравнивает все неизменяемые поля биржевого исполнения.
func sameFill(a, b model.ConfirmedFill) bool {
	return a.ExecutionID == b.ExecutionID && a.Symbol == b.Symbol && a.Side == b.Side && a.ExecutedAt.Equal(b.ExecutedAt) && equal(a.Quantity, b.Quantity) && equal(a.ExecutionPrice, b.ExecutionPrice) && equal(a.FeeUSDT, b.FeeUSDT)
}

// equal сравнивает точные значения и отклоняет неинициализированные числа.
func equal(a, b model.Decimal) bool {
	n, err := a.Cmp(b)
	return err == nil && n == 0
}

// refused возвращает только одно предметное расхождение без частично проверенного журнала.
func refused(kind execution.FindingKind, subject string) (StartupJournal, *execution.Finding) {
	return StartupJournal{}, &execution.Finding{Kind: kind, Subject: subject}
}

// consistentTradeAmounts сверяет знак комиссии и изменение баланса по исходным суммам TRADE.
func consistentTradeAmounts(tx bybit.TransactionRecord, fill model.ConfirmedFill) bool {
	if !tx.TradeAmountsPresent || !equal(tx.Fee, fill.FeeUSDT) {
		return false
	}
	gross, err := tx.CashFlow.Add(tx.Funding)
	if err != nil {
		return false
	}
	change, err := gross.Sub(tx.Fee)
	return err == nil && equal(change, tx.Change)
}
