package backtest

import (
	"errors"
	"testing"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/planner"
)

// resetExecutionFixture задаёт раздельные цены входа 90, mark 100 и next-open 110.
func resetExecutionFixture(t *testing.T, cash bool) ResetExecutionInput {
	t.Helper()
	old := resetOpeningFixture(t, cash)
	rules := map[string]planner.MarketDeltaRules{}
	for symbol, step := range old.QtySteps {
		rules[symbol] = planner.MarketDeltaRules{QtyStep: step, MinQty: step, MaxMarketQty: batchDecimal(t, "100"), MinIncreaseNotional: model.Zero()}
	}
	old.Prices["BTCUSDT"] = batchDecimal(t, "110")
	return ResetExecutionInput{ClosePlan: old.ClosePlan, WalletUSDT: old.WalletUSDT, Positions: old.Positions, NextOpens: old.Prices, Active: old.Active, Rules: rules, FeeRate: old.FeeRate, Leverage: 1}
}

// TestExecuteResetCycle проверяет две комиссии, post-close equity и устойчивые ссылки сделок.
func TestExecuteResetCycle(t *testing.T) {
	in := resetExecutionFixture(t, false)
	out, err := ExecuteResetCycle(in)
	if err != nil {
		t.Fatal(err)
	}
	requireBatchAmount(t, out.Close.Batch.WalletUSDT, "1018.9")
	requireBatchAmount(t, out.Close.Batch.RealizedPnLUSDT, "20")
	requireBatchAmount(t, out.Close.Batch.FeesUSDT, "1.1")
	requireBatchAmount(t, out.Open.Plan.Snapshot().Equity(), "1018.9")
	requireBatchAmount(t, out.Open.Batch.Positions["BTCUSDT"].Quantity, "3.02")
	requireBatchAmount(t, out.Open.Batch.FeesUSDT, "3.322")
	requireBatchAmount(t, out.Open.Batch.WalletUSDT, "1015.578")
	if out.Open.Plan.Metadata().PreviousHash != out.Close.Plan.Hash() || len(out.Close.Batch.Postings) != 1 || len(out.Open.Batch.Postings) != 1 {
		t.Fatal("не подтверждены обе ревизии")
	}
	closeID, openID := out.Close.Batch.Postings[0].Fill.ExecutionID, out.Open.Batch.Postings[0].Fill.ExecutionID
	again, err := ExecuteResetCycle(in)
	if err != nil || closeID == openID || closeID != again.Close.Batch.Postings[0].Fill.ExecutionID || openID != again.Open.Batch.Postings[0].Fill.ExecutionID {
		t.Fatal("нестабильный повтор")
	}
	symbols := []string{"BTCUSDT", "ETHUSDT", "HYPEUSDT"}
	if _, err := planner.ProjectResetDeltas(symbols, out.Open.Plan, out.Open.Plan.Hash(), in.Rules); !errors.Is(err, planner.ErrInvalidDeltaPlan) {
		t.Fatal("принят чужой предшественник")
	}
	if _, err := planner.ProjectBaselineDeltas(symbols, out.Close.Plan, in.Rules); !errors.Is(err, planner.ErrInvalidDeltaPlan) {
		t.Fatal("baseline принял reset")
	}
	in.Active["BTCUSDT"] = false
	out, err = ExecuteResetCycle(in)
	if err != nil || len(out.Open.Batch.Postings) != 0 {
		t.Fatalf("ожидался cash: %v", err)
	}
	requireBatchAmount(t, out.Open.Batch.WalletUSDT, "1018.9")
}

// TestResetExecutionIncomplete проверяет плоский старт, неполное закрытие и отсутствие частичного результата.
func TestResetExecutionIncomplete(t *testing.T) {
	in := resetExecutionFixture(t, true)
	out, err := ExecuteResetCycle(in)
	if err != nil || len(out.Close.Batch.Postings) != 0 || len(out.Open.Batch.Postings) != 1 {
		t.Fatalf("первый цикл: %v", err)
	}
	for _, tc := range []struct {
		change func(*ResetExecutionInput)
		want   error
	}{
		{func(i *ResetExecutionInput) {
			r := i.Rules["BTCUSDT"]
			r.MinQty = batchDecimal(t, "2")
			i.Rules["BTCUSDT"] = r
		}, ErrBaselineFillResidual},
		{func(i *ResetExecutionInput) {
			r := i.Rules["BTCUSDT"]
			r.MaxMarketQty = batchDecimal(t, "0.5")
			i.Rules["BTCUSDT"] = r
		}, ErrBaselineFillResidual},
		{func(i *ResetExecutionInput) { delete(i.NextOpens, "ETHUSDT") }, ErrResetCloseEvidence},
		{func(i *ResetExecutionInput) { delete(i.Positions, "BTCUSDT") }, ErrBaselineFillBatch},
	} {
		in := resetExecutionFixture(t, false)
		tc.change(&in)
		out, err := ExecuteResetCycle(in)
		if !errors.Is(err, tc.want) || out.Close.Plan.Hash() != "" || out.Open.Plan.Hash() != "" {
			t.Fatalf("частичный результат: %v", err)
		}
	}
}
