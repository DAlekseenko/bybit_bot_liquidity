package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/planner"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// weeklyQty возвращает точное тестовое значение.
func weeklyQty(t *testing.T, s string) model.Decimal {
	t.Helper()
	d, err := model.ParseAmount(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// weeklyFixture строит неизменяемый план понедельника и точные правила для всех символов.
func weeklyFixture(t *testing.T, flat bool) (storage.TestnetAccountFacts, []string, map[string]planner.MarketDeltaRules) {
	t.Helper()
	ss := []string{"ADAUSDT", "BTCUSDT", "ETHUSDT"}
	q := weeklyQty(t, "2")
	prices, positions := map[string]model.Decimal{}, map[string]model.Decimal{}
	rules := map[string]planner.MarketDeltaRules{}
	targets := []model.Target{}
	for _, s := range ss {
		prices[s], positions[s] = q, model.Zero()
		rules[s] = planner.MarketDeltaRules{QtyStep: q, MinQty: q, MaxMarketQty: weeklyQty(t, "20"), MinIncreaseNotional: q}
		target := model.Zero()
		if !flat && s == ss[0] {
			positions[s] = q
		}
		if !flat && s == ss[1] {
			target = q
		}
		targets = append(targets, model.Target{Symbol: s, Quantity: target})
	}
	at := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	snap, err := model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "testnet", AccountID: "acc", ConfigVersion: "v1", CapturedAt: at, Equity: weeklyQty(t, "100"), Prices: prices, Positions: positions})
	if err != nil {
		t.Fatal(err)
	}
	meta := model.PlanMetadata{RunID: "run", StrategyID: "s", ProfileID: "baseline_delta_1x", ModelID: "m", FormulaID: "D-01", ConfigHash: strings.Repeat("a", 64), ScheduledAt: at, EquityCutoffAt: at, Revision: 1}
	plan, err := model.NewTradePlan(model.PlanInput{Snapshot: snap, Metadata: meta, Targets: targets})
	if err != nil {
		t.Fatal(err)
	}
	return storage.TestnetAccountFacts{Binding: storage.TestnetRunBinding{RunID: "run", ConfigHash: meta.ConfigHash, Scope: storage.ControlScope{Environment: "testnet", AccountID: "acc", StrategyID: "s"}, Plan: storage.StoredPlanRevision{Plan: plan}}}, ss, rules
}

// weeklyRow сохраняет только поля, реально присутствующие в журнале.
func weeklyRow(in execution.OrderIntent) storage.TestnetIntentFact {
	return storage.TestnetIntentFact{OrderIntent: storage.OrderIntent{IntentID: in.IntentID, Environment: in.Environment, AccountID: in.AccountID, OrderLinkID: in.OrderLinkID, RunID: in.RunID, PlanRevision: in.PlanRevision, PlanHash: in.PlanHash, Symbol: in.Symbol, Side: in.Side, ReduceOnly: in.ReduceOnly, Quantity: in.Quantity}, State: "PENDING", FilledQuantity: model.Zero()}
}

// TestTestnetWeeklyPhase проверяет перезапуск, подтверждённый объём и обе ступени плана.
func TestTestnetWeeklyPhase(t *testing.T) {
	f, symbols, rules := weeklyFixture(t, false)
	next := func(phase execution.Phase, sends int) execution.Step {
		t.Helper()
		step, err := nextWeeklyPhase(f, symbols, rules, nil)
		if err != nil || step.Phase != phase || len(step.Send) != sends {
			t.Fatalf("step=%+v err=%v", step, err)
		}
		return step
	}
	sell := next(execution.PhaseReducing, 1).Send[0]
	f.Intents = []storage.TestnetIntentFact{weeklyRow(sell)}
	for _, state := range []string{"SENT", "ACKNOWLEDGED", "UNKNOWN"} {
		f.Intents[0].State = state
		next(execution.PhaseReducing, 0)
	}
	fill := storage.TestnetFillFact{OrderLinkID: sell.OrderLinkID, ConfirmedFill: model.ConfirmedFill{ExecutionID: "f1", Symbol: sell.Symbol, Side: sell.Side, Quantity: weeklyQty(t, "1")}}
	f.Intents[0].FilledQuantity = fill.Quantity
	f.Fills = []storage.TestnetFillFact{fill}
	f.Intents[0].State = "PARTIALLY_FILLED"
	next(execution.PhaseReducing, 0)
	f.Intents[0].State = "CANCELLED"
	next(execution.PhaseBlocked, 0)
	f.Intents[0].State = "FILLED"
	if _, err := nextWeeklyPhase(f, symbols, rules, nil); !errors.Is(err, errWeeklyJournal) {
		t.Fatal("false FILLED", err)
	}
	fill.ExecutionID = "f2"
	f.Fills = append(f.Fills, fill)
	f.Intents[0].FilledQuantity = sell.Quantity
	buy := next(execution.PhaseIncreasing, 1).Send[0]
	if buy.ReduceOnly || buy.Symbol != symbols[1] {
		t.Fatal(buy)
	}
	if step, err := nextWeeklyPhase(f, symbols, rules, errors.New("margin")); err != nil || step.Phase != execution.PhaseBlocked {
		t.Fatal(step, err)
	}
	f.Intents = append(f.Intents, weeklyRow(buy))
	f.Intents[1].State = "SENT"
	next(execution.PhaseIncreasing, 0)
	buyFill := storage.TestnetFillFact{OrderLinkID: buy.OrderLinkID, ConfirmedFill: model.ConfirmedFill{ExecutionID: "b1", Symbol: buy.Symbol, Side: buy.Side, Quantity: buy.Quantity}}
	f.Fills = append(f.Fills, buyFill)
	f.Intents[1].State = "FILLED"
	f.Intents[1].FilledQuantity = buy.Quantity
	next(execution.PhaseDone, 0)
	f.Fills = append(f.Fills, buyFill)
	if _, err := nextWeeklyPhase(f, symbols, rules, nil); !errors.Is(err, errWeeklyJournal) {
		t.Fatal("duplicate execution", err)
	}
	f.Fills = f.Fills[:len(f.Fills)-1]
	f.Intents[0].Side = model.FillBuy
	if _, err := nextWeeklyPhase(f, symbols, rules, nil); !errors.Is(err, errWeeklyJournal) {
		t.Fatal("corrupt side", err)
	}
	f.Intents, f.Fills = nil, nil
	large := rules[symbols[0]]
	large.MinQty = weeklyQty(t, "4")
	rules[symbols[0]] = large
	next(execution.PhaseBlocked, 0)
	f, symbols, rules = weeklyFixture(t, true)
	next(execution.PhaseDone, 0)
}

// TestWeeklySlippage проверяет перевод долей, границы и запрет округления.
func TestWeeklySlippage(t *testing.T) {
	for _, tc := range []struct{ rate, want string }{{"0.0001", "0.01"}, {"0.0032", "0.32"}, {"0.1", "10"}, {"0.000099", ""}, {"0.1001", ""}, {"0.012345", ""}, {"0", ""}, {"-0.1", ""}, {"", ""}} {
		s, err := weeklySlippage(tc.rate)
		if tc.want == "" {
			if !errors.Is(err, execution.ErrInvalidSlippage) {
				t.Fatalf("%q accepted", tc.rate)
			}
			continue
		}
		got, e := s.Tolerance.WireDecimal()
		if e != nil || err != nil || s.Type != execution.SlippagePercent || got != tc.want {
			t.Fatalf("%q: %v %s %v", tc.rate, s, got, err)
		}
	}
}
