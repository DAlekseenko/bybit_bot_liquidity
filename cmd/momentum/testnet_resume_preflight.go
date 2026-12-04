package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/planner"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// weeklyPreflight принимает только подтверждённый снимок startup и отдаёт следующий допустимый шаг.
type weeklyPreflight struct {
	facts      storage.TestnetAccountFacts
	positions  map[string]model.Decimal
	active     map[string]model.AccountOrder
	equityAt   func(context.Context, time.Time) (model.Decimal, error)
	step       execution.Step
	rules      map[string]planner.MarketDeltaRules
	validUntil time.Time
}

// prepare сверяет сохранённую идентичность открытых заявок и оставляет маржу для единственной следующей отправки.
func (w *weeklyPreflight) prepare(in *execution.PreflightInput, b storage.TestnetRunBinding, rules map[string]planner.MarketDeltaRules) error {
	f := w.facts.Binding
	if f.Scope != b.Scope || f.RunID != b.RunID || f.ConfigHash != b.ConfigHash || f.Control != b.Control || f.Plan.Plan.Hash() != b.Plan.Plan.Hash() {
		return errors.New("resume preflight journal binding changed")
	}
	step, err := nextWeeklyPhase(w.facts, in.Symbols, rules, nil)
	if err != nil {
		return err
	}
	open := make(map[string]storage.TestnetIntentFact)
	for _, it := range w.facts.Intents {
		switch execution.OrderState(it.State) {
		case execution.StateUnknown, execution.StateSent:
			return errors.New("unresolved Testnet send outcome")
		case execution.StateAcknowledged, execution.StatePartiallyFilled:
			if it.RunID != b.RunID || it.PlanHash != b.Plan.Plan.Hash() {
				return errors.New("open order belongs to another plan")
			}
			open[it.OrderLinkID] = it
		}
	}
	if len(w.active) != len(open) {
		return errors.New("verified Testnet open order inventory incomplete")
	}
	for link, proof := range w.active {
		it, ok := open[link]
		left, err := it.Quantity.Sub(it.FilledQuantity)
		if !ok || proof.OrderID == "" || proof.OrderLinkID != link || proof.Symbol != it.Symbol || strings.ToUpper(proof.Side) != string(it.Side) ||
			proof.ReduceOnly != it.ReduceOnly || proof.PositionIdx != 0 || proof.CloseOnTrigger || !weeklyEqual(proof.Qty, it.Quantity) || err != nil || !weeklyEqual(proof.LeavesQty, left) {
			return errors.New("verified Testnet open order conflicts with intent")
		}
	}
	seen := make(map[string]bool)
	for _, o := range in.Inventory.Orders {
		previous, known := w.active[o.OrderLinkID]
		if !known || seen[o.OrderLinkID] || !sameWeeklyOrder(previous, o) {
			return errors.New("unverified Testnet open order")
		}
		seen[o.OrderLinkID] = true
	}
	// Исчезнувшая или всё ещё открытая собственная заявка требует нового аудита перед любой отправкой.
	if len(open) > 0 {
		if step.Phase == execution.PhaseDone {
			return errors.New("open order conflicts with completed phase")
		}
		step.Send = nil
		in.Inventory.Orders = nil
	}
	w.step, w.rules = step, rules
	deltas := in.Deltas
	in.Deltas = nil
	if len(step.Send) == 0 {
		return nil
	}
	next := step.Send[0]
	for _, delta := range deltas {
		if delta.Symbol == next.Symbol && delta.ReduceOnly == next.ReduceOnly && weeklyEqual(delta.CandidateQty, next.Quantity) {
			w.step.Send = w.step.Send[:1]
			in.Deltas = []planner.PositionDelta{delta}
			return nil
		}
	}
	return errors.New("next Testnet intent has no verified market delta")
}

// sameWeeklyOrder требует ту же биржевую заявку и неизменённый остаток с момента полной сверки.
func sameWeeklyOrder(a, b model.AccountOrder) bool {
	return a.OrderID == b.OrderID && a.OrderLinkID == b.OrderLinkID && a.Symbol == b.Symbol && a.Side == b.Side && a.Status == b.Status &&
		a.PositionIdx == b.PositionIdx && a.ReduceOnly == b.ReduceOnly && a.CloseOnTrigger == b.CloseOnTrigger && a.CreatedTime.Equal(b.CreatedTime) && a.UpdatedTime.Equal(b.UpdatedTime) &&
		weeklyEqual(a.Qty, b.Qty) && weeklyEqual(a.LeavesQty, b.LeavesQty) && weeklyEqual(a.Price, b.Price)
}
