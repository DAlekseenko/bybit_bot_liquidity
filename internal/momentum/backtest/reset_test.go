package backtest

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/planner"
)

// resetOpeningFixture фиксирует один LONG с базой 90 и кошельком 1000 после funding.
func resetOpeningFixture(t *testing.T, cash bool) ResetOpeningInput {
	t.Helper()
	d := func(s string) model.Decimal { return batchDecimal(t, s) }
	at := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	positions := map[string]model.LongPosition{}
	prices, quantities, steps := map[string]model.Decimal{}, map[string]model.Decimal{}, map[string]model.Decimal{}
	active := map[string]bool{"BTCUSDT": true, "ETHUSDT": false, "HYPEUSDT": false}
	var targets []model.Target
	for symbol := range active {
		positions[symbol] = model.LongPosition{Quantity: model.Zero(), CostBasisUSDT: model.Zero()}
		prices[symbol], quantities[symbol], steps[symbol] = d("100"), model.Zero(), d("0.01")
		targets = append(targets, model.Target{Symbol: symbol, Quantity: model.Zero()})
	}
	equity := d("1000")
	if !cash {
		quantities["BTCUSDT"], equity = d("1"), d("1010")
		positions["BTCUSDT"] = model.LongPosition{Quantity: d("1"), CostBasisUSDT: d("90")}
	}
	snap, err := model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "backtest", AccountID: "book", ConfigVersion: "v1", CapturedAt: at, Equity: equity, Prices: prices, Positions: quantities})
	if err != nil {
		t.Fatal(err)
	}
	meta := model.PlanMetadata{StrategyID: "momentum", RunID: "cycle1", ModelID: "roc30", Revision: 1, ConfigHash: strings.Repeat("a", 64)}
	meta.ProfileID, meta.FormulaID, meta.ScheduledAt, meta.EquityCutoffAt = "isolated_weekly_reset", "close", at, at
	close, err := model.NewTradePlan(model.PlanInput{Snapshot: snap, Metadata: meta, Targets: targets})
	if err != nil {
		t.Fatal(err)
	}
	in := ResetOpeningInput{ClosePlan: close, WalletUSDT: d("1000"), Positions: positions, Fills: []ResetCloseFill{}, AsOf: at.Add(time.Hour), Prices: prices, QtySteps: steps, Active: active, FeeRate: d("0.01"), Leverage: 1}
	if !cash {
		in.Fills = append(in.Fills, ResetCloseFill{PlanHash: close.Hash(), Fill: model.ConfirmedFill{ExecutionID: "exec", Symbol: "BTCUSDT", Side: model.FillSell, ExecutedAt: in.AsOf, Quantity: d("1"), ExecutionPrice: d("100"), FeeUSDT: d("1")}})
	}
	return in
}

// TestPrepareResetOpening проверяет D-02, маску, неизменяемую ревизию и точный повтор.
func TestPrepareResetOpening(t *testing.T) {
	in := resetOpeningFixture(t, false)
	old := in.ClosePlan
	got, err := PrepareResetOpening(in)
	if err != nil {
		t.Fatal(err)
	}
	want := old.Metadata()
	want.Revision, want.PreviousHash, want.EquityCutoffAt, want.FormulaID = 2, old.Hash(), in.AsOf, "D-02"
	snap := got.Snapshot()
	if got.Metadata() != want || old.Hash() == got.Hash() || snap.AccountID() != old.Snapshot().AccountID() || snap.ConfigVersion() != old.Snapshot().ConfigVersion() || snap.Environment() != "backtest" || !snap.CapturedAt().Equal(in.AsOf) {
		t.Fatal("scope or revision mismatch")
	}
	requireBatchAmount(t, snap.Equity(), "1009")
	for _, target := range got.Targets() {
		quantity := "0"
		if target.Symbol == "BTCUSDT" {
			quantity = "3.29"
		}
		requireBatchAmount(t, target.Quantity, quantity)
		requireBatchAmount(t, snap.Positions()[target.Symbol], "0")
	}
	first := in.Fills[0]
	first.Fill.Quantity = batchDecimal(t, "0.5")
	first.Fill.FeeUSDT = batchDecimal(t, "0.5")
	second := first
	second.Fill.ExecutionID = "later"
	second.Fill.ExecutedAt = in.AsOf.Add(-time.Second)
	in.Fills = []ResetCloseFill{first, first, second}
	for range 2 {
		again, err := PrepareResetOpening(in)
		if err != nil || again.Hash() != got.Hash() {
			t.Fatalf("replay hash differs: %v", err)
		}
		slices.Reverse(in.Fills)
	}
	in.Prices["BTCUSDT"] = batchDecimal(t, "200")
	updated, err := PrepareResetOpening(in)
	if err != nil {
		t.Fatal(err)
	}
	requireBatchAmount(t, updated.Targets()[0].Quantity, "1.64")
	requireBatchAmount(t, old.Snapshot().Prices()["BTCUSDT"], "100")
	in = resetOpeningFixture(t, true)
	cash, err := PrepareResetOpening(in)
	if err != nil {
		t.Fatal(err)
	}
	requireBatchAmount(t, cash.Snapshot().Equity(), "1000")
	requireBatchAmount(t, cash.Targets()[0].Quantity, "3.26")
	in.Fills = nil
	if plan, err := PrepareResetOpening(in); !errors.Is(err, ErrResetCloseEvidence) || plan.Hash() != "" {
		t.Fatal("unconfirmed empty history")
	}
	in.Fills = []ResetCloseFill{}
	nonzero := in.ClosePlan.Targets()
	nonzero[0].Quantity = batchDecimal(t, "1")
	in.ClosePlan, err = model.NewTradePlan(model.PlanInput{Snapshot: in.ClosePlan.Snapshot(), Metadata: in.ClosePlan.Metadata(), Targets: nonzero})
	if err != nil {
		t.Fatal(err)
	}
	if plan, err := PrepareResetOpening(in); !errors.Is(err, ErrResetCloseEvidence) || plan.Hash() != "" {
		t.Fatal("nonzero closing target")
	}
}

// TestResetRejectsIncomplete проверяет отказ без новой ревизии в каждом конфликтном состоянии.
func TestResetRejectsIncomplete(t *testing.T) {
	d := func(s string) model.Decimal { return batchDecimal(t, s) }
	for name, tc := range map[string]struct {
		change func(*ResetOpeningInput)
		want   error
	}{
		"unknown":            {func(i *ResetOpeningInput) { i.Fills = nil }, ErrResetCloseEvidence},
		"absent":             {func(i *ResetOpeningInput) { i.Fills = []ResetCloseFill{} }, planner.ReasonResetNotFlat},
		"partial":            {func(i *ResetOpeningInput) { i.Fills[0].Fill.Quantity = d("0.5") }, planner.ReasonResetNotFlat},
		"overclose":          {func(i *ResetOpeningInput) { i.Fills[0].Fill.Quantity = d("2") }, model.ErrLedgerOverclose},
		"foreign plan":       {func(i *ResetOpeningInput) { i.Fills[0].PlanHash = "other" }, ErrResetCloseEvidence},
		"foreign symbol":     {func(i *ResetOpeningInput) { i.Fills[0].Fill.Symbol = "LTCUSDT" }, ErrResetCloseEvidence},
		"buy":                {func(i *ResetOpeningInput) { i.Fills[0].Fill.Side = model.FillBuy }, ErrResetCloseEvidence},
		"future":             {func(i *ResetOpeningInput) { i.AsOf = i.AsOf.Add(-time.Nanosecond) }, ErrResetCloseEvidence},
		"duplicate conflict": {func(i *ResetOpeningInput) { i.Fills = append(i.Fills, i.Fills[0]); i.Fills[1].Fill.FeeUSDT = d("2") }, model.ErrLedgerFillConflict},
		"missing holding":    {func(i *ResetOpeningInput) { delete(i.Positions, "ETHUSDT") }, ErrResetCloseEvidence},
		"bad wallet":         {func(i *ResetOpeningInput) { i.WalletUSDT = d("1001") }, ErrResetCloseEvidence},
		"nonpositive":        {func(i *ResetOpeningInput) { i.Fills[0].Fill.FeeUSDT = d("1010") }, planner.ReasonResetNonPositiveEquity},
		"other profile":      {func(i *ResetOpeningInput) { i.ClosePlan = batchFixture(t).Plan }, ErrResetCloseEvidence},
		"inactive step":      {func(i *ResetOpeningInput) { delete(i.QtySteps, "ETHUSDT"); i.QtySteps["XUSDT"] = d("1") }, planner.ReasonInvalidResetInput},
	} {
		t.Run(name, func(t *testing.T) {
			in := resetOpeningFixture(t, false)
			tc.change(&in)
			plan, err := PrepareResetOpening(in)
			if !errors.Is(err, tc.want) || plan.Hash() != "" {
				t.Fatalf("unexpected %s, %v", plan.Hash(), err)
			}
		})
	}
}
