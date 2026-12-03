package main

import (
	"errors"
	"strconv"
	"strings"

	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/planner"
	"bybit_bot_liquidity/internal/momentum/storage"
)

var errWeeklyJournal = errors.New("testnet weekly order journal conflicts with approved plan")

// weeklySlippage переводит утверждённую долю в точно представимый процент протокола.
func weeklySlippage(rate string) (execution.Slippage, error) {
	d, err := model.ParseRate(rate)
	hundred, _ := model.ParseAmount("100")
	p, mulErr := d.Mul(hundred)
	bps, scaleErr := p.Mul(hundred)
	numerator, denom, ratioErr := bps.CanonicalRatio()
	basisPoints, parseErr := strconv.Atoi(numerator)
	if err != nil || mulErr != nil || scaleErr != nil || ratioErr != nil || parseErr != nil || denom != "1" || basisPoints < 1 || basisPoints > 1000 {
		return execution.Slippage{}, execution.ErrInvalidSlippage
	}
	return execution.Slippage{Type: execution.SlippagePercent, Tolerance: p}, nil
}

// nextWeeklyPhase восстанавливает шаг сохранённого плана из полного проверенного снимка PostgreSQL.
func nextWeeklyPhase(f storage.TestnetAccountFacts, symbols []string, rules map[string]planner.MarketDeltaRules, increaseGate error) (execution.Step, error) {
	b, plan := f.Binding, f.Binding.Plan.Plan
	meta, snap := plan.Metadata(), plan.Snapshot()
	if b.Scope.Environment != "testnet" || snap.Environment() != b.Scope.Environment || snap.AccountID() != b.Scope.AccountID ||
		b.RunID != meta.RunID || b.Scope.StrategyID != meta.StrategyID || b.ConfigHash != meta.ConfigHash {
		return execution.Step{}, errWeeklyJournal
	}
	projection, err := planner.ProjectBaselineDeltas(symbols, plan, rules)
	if err != nil {
		return execution.Step{}, err
	}
	batch, err := execution.BuildOrderIntents(plan, projection, rules)
	if err != nil {
		return execution.Step{}, err
	}
	rows, totals, err := weeklyJournal(f, batch.Intents)
	if err != nil {
		return execution.Step{}, err
	}
	remaining := execution.IntentBatch{Skipped: batch.Skipped}
	inFlight := make(map[string]execution.Lifecycle)
	var failedReduce, failedIncrease, startedIncrease bool
	for _, in := range batch.Intents {
		row, exists := rows[in.OrderLinkID]
		if !exists {
			remaining.Intents = append(remaining.Intents, in)
			continue
		}
		startedIncrease = startedIncrease || (!in.ReduceOnly && row.State != string(execution.StatePending))
		fill := totals[in.OrderLinkID]
		cmp, err := fill.Cmp(in.Quantity)
		if err != nil || cmp > 0 || !weeklyEqual(fill, row.FilledQuantity) {
			return execution.Step{}, errWeeklyJournal
		}
		switch execution.OrderState(row.State) {
		case execution.StateFilled:
			if cmp != 0 {
				return execution.Step{}, errWeeklyJournal
			}
			if in.ReduceOnly && !weeklyEqual(in.UnplannedQty, model.Zero()) {
				remaining.Skipped = append(remaining.Skipped, execution.SkippedDelta{Symbol: in.Symbol, ReduceOnly: true})
			}
			continue
		case execution.StateCancelled, execution.StateRejected:
			if cmp >= 0 || (row.State == string(execution.StateRejected) && !weeklyEqual(fill, model.Zero())) {
				return execution.Step{}, errWeeklyJournal
			}
			failedReduce = failedReduce || in.ReduceOnly
			failedIncrease = failedIncrease || !in.ReduceOnly
			continue
		case execution.StatePending, execution.StateSent, execution.StateAcknowledged, execution.StateUnknown, execution.StatePartiallyFilled:
			partial := row.State == string(execution.StatePartiallyFilled)
			if cmp >= 0 || partial == weeklyEqual(fill, model.Zero()) {
				return execution.Step{}, errWeeklyJournal
			}
			if row.State != string(execution.StatePending) {
				// Для Next достаточно признака незавершённой отправки; биржевой orderID не синтезируется.
				l, _ := execution.NewLifecycle(in.OrderLinkID, in.Quantity) // BuildOrderIntents уже проверил link и количество.
				l, _, err = l.Apply(execution.Evidence{Kind: execution.EvidenceSent})
				if err != nil {
					return execution.Step{}, err
				}
				inFlight[in.OrderLinkID] = l
			}
		default:
			return execution.Step{}, errWeeklyJournal
		}
		remaining.Intents = append(remaining.Intents, in)
	}
	rebal, err := execution.NewRebalance(remaining)
	if err != nil {
		return execution.Step{}, err
	}
	step, err := rebal.Next(inFlight, increaseGate)
	if err != nil {
		return execution.Step{}, err
	}
	for _, skipped := range remaining.Skipped {
		if startedIncrease && skipped.ReduceOnly {
			return execution.Step{}, errWeeklyJournal
		}
	}
	if startedIncrease && (step.Phase == execution.PhaseReducing || failedReduce) {
		return execution.Step{}, errWeeklyJournal
	}
	if failedReduce && step.Phase != execution.PhaseReducing {
		return execution.Step{Phase: execution.PhaseBlocked, Reason: execution.BlockReductionIncomplete}, nil
	}
	if failedIncrease && step.Phase == execution.PhaseDone {
		return execution.Step{Phase: execution.PhaseBlocked, Reason: execution.BlockIncreaseIncomplete}, nil
	}
	return step, nil
}

// weeklyJournal сверяет идентичность сохранённых заявок и суммирует их подтверждённые fills.
func weeklyJournal(f storage.TestnetAccountFacts, intents []execution.OrderIntent) (map[string]storage.TestnetIntentFact, map[string]model.Decimal, error) {
	b, plan := f.Binding, f.Binding.Plan.Plan
	meta := plan.Metadata()
	expected := make(map[string]execution.OrderIntent, len(intents))
	for _, in := range intents {
		expected[in.OrderLinkID] = in
	}
	rows := make(map[string]storage.TestnetIntentFact)
	totals := make(map[string]model.Decimal)
	all := make(map[string]bool)
	for _, row := range f.Intents {
		link := row.OrderLinkID
		if row.Environment != b.Scope.Environment || row.AccountID != b.Scope.AccountID || all[link] {
			return nil, nil, errWeeklyJournal
		}
		all[link] = true
		in, found := expected[link]
		current := row.RunID == meta.RunID && row.PlanRevision == meta.Revision
		if !found && !current && row.PlanHash != plan.Hash() {
			continue
		}
		if !found || !current || row.IntentID != in.IntentID || row.PlanHash != in.PlanHash || row.Symbol != in.Symbol ||
			row.Side != in.Side || row.ReduceOnly != in.ReduceOnly || !weeklyEqual(row.Quantity, in.Quantity) {
			return nil, nil, errWeeklyJournal
		}
		rows[link], totals[link] = row, model.Zero()
	}
	executions := make(map[string]bool)
	for _, fill := range f.Fills {
		if !all[fill.OrderLinkID] || strings.TrimSpace(fill.ExecutionID) == "" || executions[fill.ExecutionID] {
			return nil, nil, errWeeklyJournal
		}
		executions[fill.ExecutionID] = true
		row, current := rows[fill.OrderLinkID]
		if !current {
			continue
		}
		positive, err := fill.Quantity.Cmp(model.Zero())
		if err != nil || positive <= 0 || fill.Side != row.Side || fill.Symbol != row.Symbol {
			return nil, nil, errWeeklyJournal
		}
		totals[fill.OrderLinkID], err = totals[fill.OrderLinkID].Add(fill.Quantity)
		if err != nil {
			return nil, nil, errWeeklyJournal
		}
	}
	return rows, totals, nil
}

// weeklyEqual сравнивает два валидных точных количества.
func weeklyEqual(a, b model.Decimal) bool {
	c, err := a.Cmp(b)
	return err == nil && c == 0
}
