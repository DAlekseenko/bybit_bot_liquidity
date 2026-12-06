package storage

import (
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/paperwire"
)

// isResetRebalance распознаёт недельную двухфазную запись по неизменяемому входу.
func isResetRebalance(input paperwire.InputRecord) bool {
	if input.Hash() == "" {
		return false
	}
	d := input.Values()
	return d.Purpose.Kind == "rebalance" && d.Run.Config.Values().Profile == "isolated_weekly_reset"
}

// validResetReceipt сопоставляет каждое заявленное исполнение и конечный портфель с проводками обеих фаз.
func validResetReceipt(f PaperResetRecovery, rows PaperExecutionRows, record paperwire.ResolutionRecord) bool {
	d := record.Values()
	a := d.ActualAfter
	if f.Phase != "await_completion" || d.PlanHash != f.OpenPlan.Hash() || !resetEqual(a.WalletUSDT, f.Wallet) || len(a.Positions) != len(f.Positions) || len(d.Fills) != len(rows.fills) || !a.AsOf.Equal(f.Input.Header().ScheduledAt) || !a.FundingThrough.Equal(a.AsOf) {
		return false
	}
	for s, p := range f.Positions {
		q := a.Positions[s]
		if !resetEqual(p.Quantity, q.Quantity) || !resetEqual(p.CostBasisUSDT, q.CostBasisUSDT) {
			return false
		}
	}
	index := 0
	held := f.ClosePlan.Snapshot().Positions()
	for _, plan := range []model.TradePlan{f.ClosePlan, f.OpenPlan} {
		for _, target := range plan.Targets() {
			qty, side := target.Quantity, model.FillBuy
			if plan.Metadata().Revision == 1 {
				qty, side = held[target.Symbol], model.FillSell
			}
			if resetEqual(qty, model.Zero()) {
				continue
			}
			if index >= len(d.Remaining) {
				return false
			}
			r := d.Remaining[index]
			if r.IntentIndex != index || r.Symbol != target.Symbol || r.Side != side || !resetEqual(qty, r.Requested) || !resetEqual(qty, r.Confirmed) || !resetEqual(r.Remaining, model.Zero()) {
				return false
			}
			index++
		}
	}
	if index != len(d.Remaining) {
		return false
	}
	seen := make(map[string]bool, len(d.Fills))
	for _, fill := range d.Fills {
		r, ok := rows.fills[fill.ExecutionID]
		if !ok || seen[fill.ExecutionID] || r.Symbol != fill.Symbol || r.Side != string(fill.Side) || !r.ExecutedAt.Equal(fill.ExecutedAt) || !paperAmountEqual(r.Quantity, fill.Quantity) || !paperAmountEqual(r.ExecutionPrice, fill.ExecutionPrice) || !paperAmountEqual(r.FeeUSDT, fill.FeeUSDT) {
			return false
		}
		seen[fill.ExecutionID] = true
	}
	return true
}
