package backtest

import (
	"errors"
	"maps"
	"slices"
	"sort"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/planner"
)

// ErrResetCloseEvidence означает несогласованные или неполные факты закрывающей фазы.
var ErrResetCloseEvidence = errors.New("invalid weekly reset close evidence")

// ResetCloseFill связывает подтверждённую сделку с конкретной ревизией закрытия.
type ResetCloseFill struct {
	PlanHash string
	Fill     model.ConfirmedFill
}

// ResetOpeningInput содержит кошелёк после funding, позиции первого плана и факты закрытия.
// Fills == nil означает неизвестную историю. Пустой подтверждённый ряд возможен для денежного портфеля.
// Active задаётся исходным сигналом цикла. Prices и AsOf относятся к срезу после закрытия.
type ResetOpeningInput struct {
	ClosePlan        model.TradePlan
	WalletUSDT       model.Decimal
	Positions        map[string]model.LongPosition
	Fills            []ResetCloseFill
	AsOf             time.Time
	Prices, QtySteps map[string]model.Decimal
	Active           map[string]bool
	FeeRate          model.Decimal
	Leverage         int
}

// PrepareResetOpening строит вторую ревизию только из полностью погашенных исходных позиций.
// В плоском портфеле Equity снимка равна кошельку после фактических расходов закрытия.
func PrepareResetOpening(in ResetOpeningInput) (model.TradePlan, error) {
	closePlan := in.ClosePlan
	source, meta := closePlan.Snapshot(), closePlan.Metadata()
	if closePlan.Hash() == "" || source.Environment() != "backtest" || meta.ProfileID != "isolated_weekly_reset" || meta.Revision != 1 ||
		in.Fills == nil || in.AsOf.Before(meta.ScheduledAt) || in.AsOf.Before(source.CapturedAt()) || in.AsOf.Before(meta.EquityCutoffAt) {
		return model.TradePlan{}, ErrResetCloseEvidence
	}
	targets := closePlan.Targets()
	symbols := make([]string, 0, len(targets))
	quantities := source.Positions()
	closePrices := source.Prices()
	if len(targets) != len(quantities) || len(targets) != len(closePrices) || len(targets) != len(in.Positions) {
		return model.TradePlan{}, ErrResetCloseEvidence
	}
	// Исходные wallet и себестоимости должны воспроизводить equity первого снимка.
	equity := in.WalletUSDT
	for _, target := range targets {
		symbol := target.Symbol
		pos := in.Positions[symbol]
		if !sameApplyDecimal(target.Quantity, model.Zero()) || !validBatchPosition(pos) || !sameApplyDecimal(pos.Quantity, quantities[symbol]) {
			return model.TradePlan{}, ErrResetCloseEvidence
		}
		notional, err := pos.Quantity.Mul(closePrices[symbol])
		if err != nil {
			return model.TradePlan{}, err
		}
		upl, err := notional.Sub(pos.CostBasisUSDT)
		if err != nil {
			return model.TradePlan{}, err
		}
		equity, err = equity.Add(upl)
		if err != nil {
			return model.TradePlan{}, err
		}
		symbols = append(symbols, symbol)
	}
	if !sameApplyDecimal(equity, source.Equity()) {
		return model.TradePlan{}, ErrResetCloseEvidence
	}
	wallet, err := applyResetCloses(in, quantities)
	if err != nil {
		return model.TradePlan{}, err
	}
	snap, err := model.NewPortfolioSnapshot(model.SnapshotInput{
		Environment: source.Environment(), AccountID: source.AccountID(), ConfigVersion: source.ConfigVersion(),
		CapturedAt: in.AsOf, Equity: wallet, Prices: in.Prices, Positions: quantities,
	})
	if err != nil {
		return model.TradePlan{}, err
	}
	for _, symbol := range symbols {
		if step, err := in.QtySteps[symbol].Cmp(model.Zero()); err != nil || step <= 0 {
			return model.TradePlan{}, planner.ReasonInvalidResetInput
		}
	}
	open, err := planner.ResetOpeningTargets(symbols, snap, in.Active, in.QtySteps, in.FeeRate, in.Leverage)
	if err != nil {
		return model.TradePlan{}, err
	}
	meta.Revision, meta.PreviousHash, meta.EquityCutoffAt, meta.FormulaID = 2, closePlan.Hash(), in.AsOf, "D-02"
	return model.NewTradePlan(model.PlanInput{Snapshot: snap, Metadata: meta, Targets: open})
}

// applyResetCloses применяет подтверждённые продажи один раз в устойчивом порядке.
func applyResetCloses(in ResetOpeningInput, quantities map[string]model.Decimal) (model.Decimal, error) {
	positions := maps.Clone(in.Positions)
	wallet := in.WalletUSDT
	meta := in.ClosePlan.Metadata()
	start := in.ClosePlan.Snapshot().CapturedAt()
	facts := slices.Clone(in.Fills)
	sort.Slice(facts, func(i, j int) bool {
		a, b := facts[i].Fill, facts[j].Fill
		if !a.ExecutedAt.Equal(b.ExecutedAt) {
			return a.ExecutedAt.Before(b.ExecutedAt)
		}
		return a.ExecutionID < b.ExecutionID
	})
	seen := make(map[string]model.ConfirmedFill, len(facts))
	for _, fact := range facts {
		f := fact.Fill
		pos, ok := positions[f.Symbol]
		if !ok || fact.PlanHash != in.ClosePlan.Hash() || f.Side != model.FillSell || f.ExecutedAt.Before(start) ||
			f.ExecutedAt.Before(meta.ScheduledAt) || f.ExecutedAt.Before(meta.EquityCutoffAt) || f.ExecutedAt.After(in.AsOf) {
			return model.Decimal{}, ErrResetCloseEvidence
		}
		if old, dup := seen[f.ExecutionID]; dup {
			if old.Symbol != f.Symbol || !old.ExecutedAt.Equal(f.ExecutedAt) || !sameApplyDecimal(old.Quantity, f.Quantity) ||
				!sameApplyDecimal(old.ExecutionPrice, f.ExecutionPrice) || !sameApplyDecimal(old.FeeUSDT, f.FeeUSDT) {
				return model.Decimal{}, model.ErrLedgerFillConflict
			}
			continue
		}
		posting, err := model.ProjectLongFill(pos, f)
		if err != nil {
			return model.Decimal{}, err
		}
		wallet, err = wallet.Add(posting.CashDeltaUSDT)
		if err != nil {
			return model.Decimal{}, err
		}
		seen[f.ExecutionID] = f
		positions[f.Symbol], quantities[f.Symbol] = posting.Position, posting.Position.Quantity
	}
	for _, qty := range quantities {
		if !sameApplyDecimal(qty, model.Zero()) {
			return model.Decimal{}, planner.ReasonResetNotFlat
		}
	}
	return wallet, nil
}
