package paper

import (
	"errors"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/paperwire"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// sealResetResolution пересчитывает обе ревизии, валютный остаток, позиции и издержки из исходных наблюдений.
func sealResetResolution(p PreparedCycle, fills []model.ConfirmedFill, disposition ResolutionDisposition) (ResolvedCycle, error) {
	if disposition.Kind != "COMPLETED" || disposition.CommandID != "" || disposition.ControlRevision != 0 || !exactUTC(disposition.ResolvedAt) {
		return ResolvedCycle{}, ErrPaperProgress
	}
	if len(fills) > paperwire.MaxActualFillRecords {
		return ResolvedCycle{}, paperwire.ErrPaperResourceLimit
	}
	var closing, opening []model.ConfirmedFill
	for _, f := range fills {
		switch f.Side {
		case model.FillSell:
			closing = append(closing, f)
		case model.FillBuy:
			opening = append(opening, f)
		default:
			return ResolvedCycle{}, ErrPaperProgress
		}
	}
	close, err := ProjectProgress(p, closing)
	if err != nil || !close.Complete() {
		return ResolvedCycle{}, errors.Join(ErrPaperProgress, err)
	}
	d := p.input.Values()
	facts := storage.PaperResetRecovery{Input: p.input, ClosePlan: d.Plan, PostCloseWallet: close.state.WalletUSDT}
	for _, position := range close.state.Positions {
		if !isZero(position.Quantity) || !isZero(position.CostBasisUSDT) {
			return ResolvedCycle{}, ErrPaperProgress
		}
	}
	openPlan, err := paperResetOpeningPlan(facts)
	if err != nil {
		return ResolvedCycle{}, errors.Join(ErrPaperProgress, err)
	}
	config := d.Run.Config.Values()
	rules := d.Profile.Parameters
	d.Fills, err = resetOpeningFills(openPlan, facts.ClosePlan.Hash(), config.Symbols, rules.Rules, rules.FeeRate, rules.SlippageRate, config.Leverage)
	if err != nil {
		return ResolvedCycle{}, errors.Join(ErrPaperProgress, err)
	}
	d.Plan, d.Cutoff = openPlan, close.ActualAfter()
	open, err := projectPhase(openPlan.Hash(), d, opening)
	if err != nil || !open.Complete() {
		return ResolvedCycle{}, errors.Join(ErrPaperProgress, err)
	}
	for i := range open.remaining {
		open.remaining[i].IntentIndex += len(close.remaining)
	}
	doc := paperwire.ResolutionDocument{InputHash: p.Hash(), RunID: d.Run.RunID, PlanHash: openPlan.Hash(), Kind: disposition.Kind,
		ResolvedAt: disposition.ResolvedAt, Fills: append(close.fills, open.fills...), Remaining: append(close.remaining, open.remaining...), ActualAfter: open.ActualAfter()}
	record, err := paperwire.EncodeResolutionRecord(doc, p.input)
	if err != nil {
		return ResolvedCycle{}, errors.Join(ErrPaperProgress, err)
	}
	return ResolvedCycle{record: record, input: p.input}, nil
}
