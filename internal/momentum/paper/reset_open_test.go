package paper

import (
	"bytes"
	"testing"

	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/paperwire"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// TestPaperResetOpeningSignal пересчитывает исходный ROC и доли на подтверждённой equity.
func TestPaperResetOpeningSignal(t *testing.T) {
	in := cycleFixture(t)
	p := preparedFixture(t, in)
	d := p.input.Values()
	raw, _, err := d.Run.Config.Snapshot()
	requireCycleSuccess(t, err)
	d.Run.Config, err = config.Parse(bytes.ReplaceAll(raw, []byte("baseline_delta_1x"), []byte("isolated_weekly_reset")))
	requireCycleSuccess(t, err)
	_, hash, _ := d.Run.Config.Snapshot()
	meta := d.Plan.Metadata()
	meta.ProfileID, meta.FormulaID, meta.ConfigHash = "isolated_weekly_reset", "close", hash
	targets := d.Plan.Targets()
	for i := range targets {
		targets[i].Quantity = model.Zero()
	}
	d.Plan, err = model.NewTradePlan(model.PlanInput{Snapshot: d.Plan.Snapshot(), Metadata: meta, Targets: targets})
	requireCycleSuccess(t, err)
	d.Fills = nil
	d.ExpectedAfter = d.Cutoff
	input, err := paperwire.EncodeInputRecord(d)
	requireCycleSuccess(t, err)
	facts := storage.PaperResetRecovery{Input: input, ClosePlan: d.Plan, PostCloseWallet: cycleAmount(t, "1009")}
	plan, err := paperResetOpeningPlan(facts)
	requireCycleSuccess(t, err)
	if plan.Metadata().PreviousHash != d.Plan.Hash() || plan.Metadata().FormulaID != "D-02" || !decimalEqual(plan.Snapshot().Equity(), facts.PostCloseWallet) {
		t.Fatal("неверная ревизия открытия")
	}
	for _, target := range plan.Targets() {
		if !decimalEqual(target.Quantity, cycleAmount(t, "33")) {
			t.Fatal("неверная доля по исходному ROC и резерву")
		}
	}
	d.Observation.TradeWindows = nil
	facts.Input, err = paperwire.EncodeInputRecord(d)
	requireCycleSuccess(t, err)
	if bad, err := paperResetOpeningPlan(facts); err == nil || bad.Hash() != "" {
		t.Fatal("отсутствующий источник принят")
	}
}
