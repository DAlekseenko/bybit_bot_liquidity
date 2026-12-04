package paper

import (
	"bytes"
	"slices"
	"testing"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/paperwire"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// TestPaperResetResolution восстанавливает receipt двух циклов и доказывает экономику дробных сделок при произвольном порядке строк.
func TestPaperResetResolution(t *testing.T) {
	in := resetPrepareFixture(t)
	for cycle := 0; cycle < 2; cycle++ {
		p := preparedFixture(t, in)
		d := p.input.Values()
		close := p.ExpectedFills()
		if cycle == 1 && len(close) != 3 {
			t.Fatal("нет исходных позиций для закрытия")
		}
		progress, err := ProjectProgress(p, close)
		requireCycleSuccess(t, err)
		open, err := paperResetOpeningPlan(storage.PaperResetRecovery{Input: p.input, ClosePlan: p.Plan(), PostCloseWallet: progress.state.WalletUSDT})
		requireCycleSuccess(t, err)
		v := d.Run.Config.Values()
		fills, err := resetOpeningFills(open, p.Plan().Hash(), v.Symbols, d.Profile.Parameters.Rules, d.Profile.Parameters.FeeRate, d.Profile.Parameters.SlippageRate, v.Leverage)
		requireCycleSuccess(t, err)
		if cycle == 0 && len(fills) != 3 {
			t.Fatal("нет открывающих покупок")
		}
		actual := slices.Clone(close)
		for i, full := range fills {
			half, err := full.Quantity.Quo(cycleAmount(t, "2"))
			requireCycleSuccess(t, err)
			for _, offset := range []model.Decimal{model.Zero(), half} {
				slice, err := fillSlice(open.Hash(), i, full, d.Profile.Parameters.FeeRate, offset, half)
				requireCycleSuccess(t, err)
				actual = append(actual, slice)
			}
		}
		slices.Reverse(actual)
		disposition := ResolutionDisposition{Kind: "COMPLETED", ResolvedAt: d.Run.ScheduledAt}
		got, err := SealResolution(p, actual, disposition)
		requireCycleSuccess(t, err)
		again, err := DecodeResolution(got.Payload(), p)
		requireCycleSuccess(t, err)
		if got.Hash() != again.Hash() || got.record.Values().PlanHash != open.Hash() || !got.ActualAfter().FundingThrough.Equal(d.Run.ScheduledAt) || !bytes.Contains(got.Payload(), []byte("momentum/paper-reset-resolution/v1")) {
			t.Fatal("потеряна связь фаз или портфеля")
		}
		for _, target := range open.Targets() {
			if !decimalEqual(got.ActualAfter().Positions[target.Symbol].Quantity, target.Quantity) {
				t.Fatal("позиция не достигла цели")
			}
		}
		if _, err := SealResolution(p, actual[1:], disposition); err == nil {
			t.Fatal("неполные сделки приняты")
		}
		bad := slices.Clone(actual)
		bad[0].FeeUSDT = cycleAmount(t, "42")
		if _, err := SealResolution(p, bad, disposition); err == nil {
			t.Fatal("подмена комиссии принята")
		}
		bad = slices.Clone(actual)
		bad[0].ExecutionID = "foreign"
		if _, err := SealResolution(p, bad, disposition); err == nil {
			t.Fatal("чужая сделка принята")
		}
		for _, edit := range []func(*paperwire.ResolutionDocument){
			func(d *paperwire.ResolutionDocument) { d.PlanHash = d.InputHash },
			func(d *paperwire.ResolutionDocument) { d.ActualAfter.WalletUSDT = cycleAmount(t, "42") },
		} {
			tampered := got.record.Values()
			edit(&tampered)
			record, err := paperwire.EncodeResolutionRecord(tampered, p.input)
			requireCycleSuccess(t, err)
			if _, err = DecodeResolution(record.Payload(), p); err == nil {
				t.Fatal("подмена receipt принята")
			}
		}
		if cycle == 0 {
			in = nextCycle(t, in, got, false)
		}
	}
}
