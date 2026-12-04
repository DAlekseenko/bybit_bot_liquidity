package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
)

// readTestnetPlanningSnapshot подтверждает один свежий рыночный срез и исходные количества для проектирования целей.
func readTestnetPlanningSnapshot(ctx context.Context, c *bybit.Client, v config.Values, slot time.Time, clock func() time.Time) (model.PortfolioSnapshot, map[string]model.Decimal, error) {
	var empty model.PortfolioSnapshot
	uidAt, err := c.VerifyMomentumAccountUID(ctx, bybit.StartupAccountMapping{AccountID: v.Testnet.AccountID, UID: os.Getenv("MOMENTUM_TESTNET_ACCOUNT_UID")})
	if err != nil {
		return empty, nil, safeJournalError(ctx, "Testnet planning UID not verified", err)
	}
	mode, err := c.GetMomentumAccountMode(ctx)
	if err != nil {
		return empty, nil, safeJournalError(ctx, "Testnet planning mode unavailable", err)
	}
	inv, err := c.GetMomentumAccountInventory(ctx)
	if err != nil {
		return empty, nil, safeJournalError(ctx, "Testnet planning inventory unavailable", err)
	}
	bySymbol := map[string]model.AccountPosition{}
	for _, pos := range inv.Positions {
		if _, dup := bySymbol[pos.Symbol]; dup {
			return empty, nil, errors.New("ambiguous Testnet position")
		}
		bySymbol[pos.Symbol] = pos
	}
	prices, qty, steps := map[string]model.Decimal{}, map[string]model.Decimal{}, map[string]model.Decimal{}
	in := execution.PreflightInput{Mode: mode, Inventory: inv, Symbols: v.Symbols, Expected: qty}
	one, _ := model.ParsePrice("1")
	stamps := []time.Time{uidAt, mode.ServerTime, inv.ServerTime}
	for _, s := range v.Symbols {
		fact, e := c.GetMomentumSymbolFacts(ctx, s)
		if e != nil {
			return empty, nil, safeJournalError(ctx, "Testnet planning facts unavailable for "+s, e)
		}
		p := fact.Position
		lev, e := p.Leverage.Cmp(one)
		if !sameTestnetPosition(bySymbol[s], p) || e != nil || lev != 0 || p.Status != "Normal" || p.PositionIdx != 0 || p.AutoAddMargin || fact.Status != "Trading" || p.Side != "" && p.Side != "Buy" {
			return empty, nil, fmt.Errorf("incompatible Testnet position or instrument: %s", s)
		}
		qty[s], prices[s], steps[s] = p.Size, fact.MarkPrice, fact.QtyStep
		stamps = append(stamps, fact.RulesTime, fact.MarkTime, p.ServerTime)
	}
	b, err := c.GetMomentumIsolatedBalance(ctx)
	if err != nil {
		return empty, nil, safeJournalError(ctx, "Testnet planning equity unavailable", err)
	}
	in.Balance = b
	now := clock().UTC()
	for _, at := range append(stamps, b.ServerTime) {
		if at.Before(slot) || at.After(b.ServerTime) || at.After(now) || now.Sub(at) > v.Testnet.MaxDataAge {
			return empty, nil, errors.New("testnet planning observations outside cutoff")
		}
	}
	check := execution.Preflight(in, execution.PreflightParams{Now: now, MaxDataAge: v.Testnet.MaxDataAge, TargetLeverage: one, MarginBufferRate: model.Zero(), OrderLinkNamespace: "cm-"})
	if !check.Allowed {
		return empty, nil, fmt.Errorf("testnet planning preflight blocked: %s", check.Denials[0].Reason)
	}
	snap, err := model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "testnet", AccountID: v.Testnet.AccountID, ConfigVersion: v.ProfileVersion, CapturedAt: b.ServerTime, Equity: b.Equity, Prices: prices, Positions: qty})
	return snap, steps, err
}
