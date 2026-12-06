package execution

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
)

// ErrEquityWindow означает, что свидетельства не позволяют оценить equity на заданный момент.
var ErrEquityWindow = errors.New("incomplete or inconsistent equity window")

// EquityWindow содержит полные подтверждённые журналы одного счёта за (From, Until].
// Происхождение, непрерывность покрытия и принадлежность счёту проверяет вызывающий код.
type EquityWindow struct {
	From, Until time.Time
	Fills       []model.ConfirmedFill
	Cash        []LedgerEntry
	Marks       map[string]MarkObservation
}

// ProjectReconciledEquity переносит исходную equity на новый cutoff по исполнениям, проводкам и mark.
// На исходном cutoff открытые позиции переоцениваются по закреплённым mark: их начальный P&L уже в equity.
func ProjectReconciledEquity(snapshot model.PortfolioSnapshot, w EquityWindow) (model.Decimal, error) {
	if snapshot.Hash() == "" || !snapshot.CapturedAt().Equal(w.From) || w.Until.Before(w.From) || w.Fills == nil || w.Cash == nil {
		return model.Decimal{}, ErrEquityWindow
	}
	positions := map[string]model.LongPosition{}
	prices := snapshot.Prices()
	for symbol, q := range snapshot.Positions() {
		sign, err := q.Cmp(model.Zero())
		if err != nil || sign < 0 {
			return model.Decimal{}, ErrEquityWindow
		}
		if sign > 0 {
			basis, err := q.Mul(prices[symbol])
			if err != nil {
				return model.Decimal{}, errors.Join(ErrEquityWindow, err)
			}
			positions[symbol] = model.LongPosition{Quantity: q, CostBasisUSDT: basis}
		}
	}
	value, err := w.applyFills(positions, snapshot.Equity())
	if err != nil {
		return model.Decimal{}, errors.Join(ErrEquityWindow, err)
	}
	value, err = w.applyCash(value)
	if err != nil {
		return model.Decimal{}, errors.Join(ErrEquityWindow, err)
	}
	for _, s := range slices.Sorted(maps.Keys(positions)) {
		p := positions[s]
		if sign, _ := p.Quantity.Cmp(model.Zero()); sign == 0 {
			continue
		}
		mark, provided := w.Marks[s]
		if w.From.Equal(w.Until) {
			if provided && (!mark.Time.Equal(w.Until) || !equalEquityAmount(mark.Price, prices[s])) {
				return model.Decimal{}, ErrEquityWindow
			}
			mark = MarkObservation{Time: w.From, Price: prices[s]}
		}
		if !mark.Time.Equal(w.Until) {
			return model.Decimal{}, ErrEquityWindow
		}
		observed := model.LongMarkObservation{Symbol: s, ObservedAt: mark.Time, Price: mark.Price}
		end, err := model.ProjectLongValuation(p, observed, w.Until, time.Nanosecond)
		if err != nil {
			return model.Decimal{}, errors.Join(ErrEquityWindow, err)
		}
		value, err = value.Add(end.UnrealizedPnLUSDT)
		if err != nil {
			return model.Decimal{}, errors.Join(ErrEquityWindow, err)
		}
	}
	return value, nil
}

// applyFills применяет действительные исполнения один раз в подтверждённом порядке времени.
func (w EquityWindow) applyFills(positions map[string]model.LongPosition, value model.Decimal) (model.Decimal, error) {
	fills := slices.Clone(w.Fills)
	slices.SortStableFunc(fills, func(a, b model.ConfirmedFill) int { return a.ExecutedAt.Compare(b.ExecutedAt) })
	seen := map[string]model.ConfirmedFill{}
	last := map[string]model.ConfirmedFill{}
	for _, f := range fills {
		if !f.ExecutedAt.After(w.From) || f.ExecutedAt.After(w.Until) {
			return model.Decimal{}, ErrEquityWindow
		}
		if old, found := seen[f.ExecutionID]; found {
			if old.Symbol != f.Symbol || old.Side != f.Side || !old.ExecutedAt.Equal(f.ExecutedAt) ||
				!equalEquityAmount(old.FeeUSDT, f.FeeUSDT) || !equalEquityAmount(old.Quantity, f.Quantity) || !equalEquityAmount(old.ExecutionPrice, f.ExecutionPrice) {
				return model.Decimal{}, model.ErrLedgerFillConflict
			}
			continue
		}
		if prev := last[f.Symbol]; prev.ExecutedAt.Equal(f.ExecutedAt) && prev.Side != f.Side {
			return model.Decimal{}, ErrEquityWindow
		}
		p, ok := positions[f.Symbol]
		if !ok {
			p = model.LongPosition{Quantity: model.Zero(), CostBasisUSDT: model.Zero()}
		}
		post, err := model.ProjectLongFill(p, f)
		if err != nil {
			return model.Decimal{}, err
		}
		value, err = value.Add(post.CashDeltaUSDT)
		if err != nil {
			return model.Decimal{}, err
		}
		positions[f.Symbol], seen[f.ExecutionID], last[f.Symbol] = post.Position, f, f
	}
	return value, nil
}

// applyCash учитывает подписанные проводки funding и внешних переводов один раз по source ID.
func (w EquityWindow) applyCash(value model.Decimal) (model.Decimal, error) {
	rows := slices.Clone(w.Cash)
	slices.SortFunc(rows, func(a, b LedgerEntry) int {
		return cmp.Or(a.OccurredAt.Compare(b.OccurredAt), cmp.Compare(a.SourceID, b.SourceID))
	})
	seen := map[string]LedgerEntry{}
	for _, e := range rows {
		if e.SourceID == "" || strings.TrimSpace(e.SourceID) != e.SourceID || !e.OccurredAt.After(w.From) || e.OccurredAt.After(w.Until) ||
			(e.Kind != LedgerFunding && e.Kind != LedgerTransfer) || (e.Kind == LedgerFunding) != (e.Symbol != "") || strings.TrimSpace(e.Symbol) != e.Symbol {
			return model.Decimal{}, ErrEquityWindow
		}
		if old, found := seen[e.SourceID]; found {
			if old.Kind != e.Kind || old.Symbol != e.Symbol || !old.OccurredAt.Equal(e.OccurredAt) || !equalEquityAmount(old.AmountUSDT, e.AmountUSDT) {
				return model.Decimal{}, model.ErrLedgerEventConflict
			}
			continue
		}
		var err error
		value, err = value.Add(e.AmountUSDT)
		if err != nil {
			return model.Decimal{}, err
		}
		seen[e.SourceID] = e
	}
	return value, nil
}

// equalEquityAmount сравнивает два валидных точных значения.
func equalEquityAmount(a, b model.Decimal) bool {
	n, err := a.Cmp(b)
	return err == nil && n == 0
}
