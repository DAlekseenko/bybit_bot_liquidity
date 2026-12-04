package paper

import (
	"testing"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// TestPaperResetFillEconomics подтверждает исходный ROC, комиссию остатка, идентичность повтора и бюджет проскальзывания.
func TestPaperResetFillEconomics(t *testing.T) {
	p := preparedFixture(t, resetPrepareFixture(t))
	f := storage.PaperResetRecovery{Input: p.input, ClosePlan: p.Plan(), PostCloseWallet: cycleAmount(t, "1009")}
	var err error
	f.OpenPlan, err = paperResetOpeningPlan(f)
	requireCycleSuccess(t, err)
	d := f.Input.Values()
	key := storage.PaperResetFillKey{PaperWriteKey: storage.PaperWriteKey{RunID: d.Run.RunID, Scope: storage.ControlScope(f.Input.Header().Scope), InputHash: f.Input.Hash()}, PlanHash: f.OpenPlan.Hash(), Symbol: "BTCUSDT", Remaining: cycleAmount(t, "33")}
	intent, full, err := resetRemainderFill(f, key, nil)
	requireCycleSuccess(t, err)
	if intent.PlanRevision != 2 || intent.ReduceOnly || full.Side != model.FillBuy || !decimalEqual(full.FeeUSDT, cycleAmount(t, "0.33")) || !decimalEqual(full.ExecutionPrice, cycleAmount(t, "10")) {
		t.Fatal("неверный полный объём открытия")
	}
	key.Remaining = cycleAmount(t, "1")
	partial, slice, err := resetRemainderFill(f, key, nil)
	requireCycleSuccess(t, err)
	if intent.IntentID != partial.IntentID || slice.ExecutionID == full.ExecutionID || !decimalEqual(slice.FeeUSDT, cycleAmount(t, "0.01")) {
		t.Fatal("неверный остаток")
	}
	_, again, err := resetRemainderFill(f, key, nil)
	requireCycleSuccess(t, err)
	if !equalFill(slice, again) {
		t.Fatal("повтор изменил сделку")
	}
	if _, err := resetOpeningFills(f.OpenPlan, f.ClosePlan.Hash(), d.Run.Config.Values().Symbols, d.Profile.Parameters.Rules, d.Profile.Parameters.FeeRate, cycleAmount(t, "0.5"), d.Run.Config.Values().Leverage); err == nil {
		t.Fatal("необеспеченная сделка принята")
	}
	key.PlanHash = "wrong"
	if _, _, err := resetRemainderFill(f, key, nil); err == nil {
		t.Fatal("неизвестная ревизия")
	}
}
