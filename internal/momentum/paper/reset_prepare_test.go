package paper

import (
	"bytes"
	"errors"
	"testing"

	"bybit_bot_liquidity/internal/momentum/backtest"
	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/planner"
)

// resetPrepareFixture отдельно указывает builder и admission для первой ревизии Paper reset.
func resetPrepareFixture(t *testing.T) CycleInput {
	t.Helper()
	in := cycleFixture(t)
	raw, _, err := in.Run.Config.Snapshot()
	requireCycleSuccess(t, err)
	in.Run.Config, err = config.Parse(bytes.ReplaceAll(raw, []byte("baseline_delta_1x"), []byte("isolated_weekly_reset")))
	requireCycleSuccess(t, err)
	in.PlanBuilder, in.Admission, in.FormulaID = planner.BuildResetPaperClosePlan, planner.AdmitResetPaperClose, "close"
	in.Simulation = SimulateResetCloseFills
	return in
}

// TestPaperResetPrepare проверяет cash, точное воспроизведение input и отказ неверного источника или admission.
func TestPaperResetPrepare(t *testing.T) {
	in := resetPrepareFixture(t)
	p := preparedFixture(t, in)
	if len(p.ExpectedFills()) != 0 || !isZero(p.ExpectedAfter().Positions["BTCUSDT"].Quantity) || p.Plan().Metadata().FormulaID != "close" {
		t.Fatal("неверный исходный cash")
	}
	again, err := DecodePreparedCycleWithSimulation(p.Payload(), nil, in.PlanBuilder, in.Admission, in.Simulation)
	requireCycleSuccess(t, err)
	if !bytes.Equal(again.Payload(), p.Payload()) {
		t.Fatal("изменились исходные байты")
	}
	if _, err := DecodePreparedCycle(p.Payload(), nil, in.PlanBuilder, in.Admission); err == nil {
		t.Fatal("модель baseline приняла reset")
	}
	if _, err := DecodePreparedCycleWithSimulation(p.Payload(), nil, in.PlanBuilder, in.Admission, nil); err == nil {
		t.Fatal("нет явной модели исполнения")
	}
	for _, change := range []func(*CycleInput){
		func(i *CycleInput) { i.Simulation = SimulateBaselineFills },
		func(i *CycleInput) { i.FormulaID = planner.BaselinePaperFormulaID },
		func(i *CycleInput) { i.Admission = planner.AdmitBaselineExecution },
		func(i *CycleInput) { i.Observation.TradeWindows = nil },
		func(i *CycleInput) { i.Sequence = 2 },
	} {
		bad := in
		change(&bad)
		if got, err := PrepareCycle(bad); err == nil || got.Hash() != "" {
			t.Fatal("принят неподтверждённый вход")
		}
	}
}

// TestPaperResetCloseSales сверяет цену с проскальзыванием, комиссию и запрет незакрытого остатка.
func TestPaperResetCloseSales(t *testing.T) {
	in := resetPrepareFixture(t)
	p := preparedFixture(t, in)
	d := p.input.Values()
	symbol := "BTCUSDT"
	quantities := d.Plan.Snapshot().Positions()
	quantities[symbol] = cycleAmount(t, "2")
	prices := d.Plan.Snapshot().Prices()
	snap, err := model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "paper", AccountID: d.Run.AccountID, ConfigVersion: d.Run.Config.Values().ProfileVersion, CapturedAt: d.Run.ScheduledAt, Equity: cycleAmount(t, "1002"), Prices: prices, Positions: quantities})
	requireCycleSuccess(t, err)
	plan, err := planner.BuildResetPaperClosePlan("close-all", d.Plan.Metadata(), snap, nil, d.Profile.Parameters.Rules, d.Profile.Parameters.FeeRate)
	requireCycleSuccess(t, err)
	positions := d.Cutoff.Positions
	positions[symbol] = model.LongPosition{Quantity: quantities[symbol], CostBasisUSDT: cycleAmount(t, "18")}
	f := FillInput{Symbols: d.Run.Config.Values().Symbols, Plan: plan, Rules: d.Profile.Parameters.Rules, Positions: positions, WalletUSDT: cycleAmount(t, "1000"), FeeRate: cycleAmount(t, "0.001"), SlippageRate: cycleAmount(t, "0.01"), ReferencePrices: prices, Admission: planner.AdmitResetPaperClose}
	b, err := SimulateResetCloseFills(f)
	requireCycleSuccess(t, err)
	if len(b.Postings) != 1 || b.Postings[0].Fill.Side != model.FillSell || !decimalEqual(b.Postings[0].Fill.ExecutionPrice, cycleAmount(t, "9.9")) || !decimalEqual(b.FeesUSDT, cycleAmount(t, "0.0198")) || !decimalEqual(b.WalletUSDT, cycleAmount(t, "1001.7802")) || !isZero(b.Positions[symbol].Quantity) {
		t.Fatal("неверная экономика виртуальной продажи")
	}
	if _, err := SimulateBaselineFills(f); err == nil {
		t.Fatal("принят reset как baseline")
	}
	rule := f.Rules[symbol]
	rule.MaxMarketQty = cycleAmount(t, "1")
	f.Rules[symbol] = rule
	if _, err := SimulateResetCloseFills(f); !errors.Is(err, backtest.ErrBaselineFillResidual) {
		t.Fatal("частичное закрытие принято", err)
	}
}

// TestPaperResetAdministrativeClose проверяет возможность подготовки close-all без дневного сигнала.
func TestPaperResetAdministrativeClose(t *testing.T) {
	in := resetPrepareFixture(t)
	p := preparedFixture(t, in)
	d := p.input.Values()
	meta := d.Plan.Metadata()
	close, err := planner.BuildResetPaperClosePlan("close-all", meta, d.Plan.Snapshot(), nil, d.Profile.Parameters.Rules, model.Zero())
	requireCycleSuccess(t, err)
	for _, target := range close.Targets() {
		if !isZero(target.Quantity) {
			t.Fatal("административное открытие")
		}
	}
	if _, err := planner.BuildResetPaperClosePlan("rebalance", meta, d.Plan.Snapshot(), nil, d.Profile.Parameters.Rules, model.Zero()); err == nil {
		t.Fatal("rebalance без дневного сигнала")
	}
}
