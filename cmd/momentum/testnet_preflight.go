package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/planner"
	"bybit_bot_liquidity/internal/momentum/storage"
)

type testnetPreflightReport struct {
	Equity  string                      `json:"equity_check"`
	Status  string                      `json:"status"`
	RunID   string                      `json:"run_id"`
	Plan    string                      `json:"plan_sha256"`
	Control uint64                      `json:"control_revision"`
	Denials []execution.PreflightDenial `json:"denials"`
}

// runTestnetPreflight проверяет закреплённую ревизию в режиме диагностики без торгового транспорта.
func runTestnetPreflight(ctx context.Context, args []string, out io.Writer, rt paperRuntime) error {
	f := flag.NewFlagSet("testnet preflight", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	path := f.String("config", "", "")
	runID := f.String("run", "", "")
	pin := f.String("plan-hash", "", "")
	if f.Parse(args) != nil || f.NArg() != 0 || *path == "" || *runID == "" || len(*pin) != 64 {
		return errors.New("invalid testnet preflight arguments")
	}
	cfg, err := config.Load(*path)
	if err != nil {
		return errors.New("invalid testnet configuration")
	}
	v := cfg.Values()
	if v.Mode != "testnet" || v.Profile != "baseline_delta_1x" || v.Testnet == nil {
		return errors.New("testnet baseline required")
	}
	_, configHash, err := cfg.Snapshot()
	if err != nil {
		return errors.New("invalid testnet configuration")
	}
	ctx, cancel := context.WithTimeout(ctx, v.Testnet.RESTDeadline)
	defer cancel()
	db, err := storage.OpenMomentumPostgres(ctx, os.Getenv("MOMENTUM_POSTGRES_DSN"))
	if err != nil {
		return safeJournalError(ctx, "cannot open testnet journal", err)
	}
	defer db.Close()
	scope := storage.ControlScope{Environment: "testnet", AccountID: v.Testnet.AccountID, StrategyID: v.StrategyID}
	read := func() (storage.TestnetRunBinding, error) {
		return storage.ReadTestnetRunBinding(ctx, db, scope, *runID)
	}
	binding, err := read()
	if err != nil {
		return safeJournalError(ctx, "testnet run binding unavailable", err)
	}
	result := testnetPreflightReport{Equity: "unavailable", RunID: *runID, Plan: binding.Plan.Plan.Hash(), Control: binding.Control.Revision, Status: "blocked", Denials: []execution.PreflightDenial{}}
	deny := func(reason execution.PreflightReason, subject string) {
		result.Denials = append(result.Denials, execution.PreflightDenial{Reason: reason, Subject: subject})
	}
	if result.Plan != *pin || binding.ConfigHash != configHash {
		deny("plan_or_config_mismatch", "binding")
	}
	if binding.Control.Mode != "ACTIVE" {
		deny("control_blocked", binding.Control.Mode)
	}
	if len(result.Denials) == 0 {
		client, err := bybit.NewAuthenticatedClient("https://api-testnet.bybit.com", os.Getenv("MOMENTUM_TESTNET_API_KEY"), os.Getenv("MOMENTUM_TESTNET_API_SECRET"), &http.Client{Transport: rt.transport, Timeout: v.Testnet.RESTDeadline})
		if err != nil {
			return errors.New("cannot configure testnet reader")
		}
		uid := bybit.StartupAccountMapping{AccountID: scope.AccountID, UID: os.Getenv("MOMENTUM_TESTNET_ACCOUNT_UID")}
		stamp, err := client.VerifyMomentumAccountUID(ctx, uid)
		if err != nil {
			return safeJournalError(ctx, "testnet account UID not verified", err)
		}
		recheck := func() error {
			again, err := read()
			if err != nil {
				return errors.New("cannot verify final testnet binding")
			}
			if again.Control != binding.Control || again.Plan.Plan.Hash() != *pin || again.ConfigHash != configHash {
				deny("binding_changed", "control_or_plan")
			}
			return nil
		}
		denials, equity, err := readTestnetPreflight(ctx, client, binding, rt.now, stamp, recheck)
		if err != nil {
			return safeJournalError(ctx, "testnet preflight facts unavailable", err)
		}
		result.Denials = append(result.Denials, denials...)
		result.Equity = equity
	}
	if len(result.Denials) == 0 {
		result.Status = "checks_passed"
		if result.Equity == "not_comparable" {
			result.Status = "partial"
		}
	}
	if err := json.NewEncoder(out).Encode(result); err != nil {
		return errors.New("cannot write testnet preflight result")
	}
	if result.Status != "checks_passed" {
		return errors.New("testnet preflight incomplete")
	}
	return nil
}

// readTestnetPreflight использует только методы чтения и применяет порог возраста после всех запросов.
func readTestnetPreflight(ctx context.Context, c *bybit.Client, binding storage.TestnetRunBinding, clock func() time.Time, uidAt time.Time, recheck func() error) ([]execution.PreflightDenial, string, error) {
	return checkTestnetPreflight(ctx, c, binding, clock, uidAt, recheck, nil)
}

// checkTestnetPreflight проверяет риск одним набором наблюдений для CLI и недельного исполнения.
func checkTestnetPreflight(ctx context.Context, c *bybit.Client, binding storage.TestnetRunBinding, clock func() time.Time, uidAt time.Time, recheck func() error, weekly *weeklyPreflight) ([]execution.PreflightDenial, string, error) {
	v := binding.Config.Values()
	plan := binding.Plan.Plan
	in := execution.PreflightInput{Symbols: v.Symbols, Expected: plan.Snapshot().Positions(), Marks: map[string]execution.MarkObservation{},
		Settings: map[string]model.AccountPosition{}, InstrumentStatus: map[string]string{}}
	if weekly != nil {
		if weekly.positions == nil || weekly.active == nil || weekly.equityAt == nil {
			return nil, "", errors.New("verified weekly ledger unavailable")
		}
		in.Expected = weekly.positions
	}
	var err error
	in.Mode, err = c.GetMomentumAccountMode(ctx)
	if err != nil {
		return nil, "", err
	}
	in.Balance, err = c.GetMomentumIsolatedBalance(ctx)
	if err != nil {
		return nil, "", err
	}
	in.Inventory, err = c.GetMomentumAccountInventory(ctx)
	if err != nil {
		return nil, "", err
	}
	inventory := map[string]model.AccountPosition{}
	for _, p := range in.Inventory.Positions {
		inventory[p.Symbol] = p
	}
	rules := map[string]planner.MarketDeltaRules{}
	type observation struct {
		source string
		at     time.Time
	}
	stamps := []observation{{"account_uid", uidAt}}
	denials := []execution.PreflightDenial{}
	tolerance, err := model.ParseQty(v.Testnet.EquityToleranceUSDT)
	if err != nil {
		return nil, "", err
	}
	equity := "matched"
	ledgerAt, ledgerEquity := plan.Snapshot().CapturedAt(), plan.Snapshot().Equity()
	if weekly != nil {
		ledgerAt = in.Balance.ServerTime
		ledgerEquity, err = weekly.equityAt(ctx, ledgerAt)
		if err != nil {
			return nil, "not_comparable", err
		}
	}
	if !ledgerAt.Equal(in.Balance.ServerTime) {
		equity = "not_comparable"
	} else if err := execution.CheckEquity(execution.EquityCheck{LedgerEquity: ledgerEquity, BrokerEquity: in.Balance.Equity,
		LedgerAt: ledgerAt, BrokerAt: in.Balance.ServerTime, Tolerance: tolerance}); err != nil {
		equity = "mismatch"
		denials = append(denials, execution.PreflightDenial{Reason: "equity_mismatch", Subject: "USDT"})
	}
	for _, s := range v.Symbols {
		facts, err := c.GetMomentumSymbolFacts(ctx, s)
		if err != nil {
			return nil, "", err
		}
		rules[s] = planner.MarketDeltaRules{QtyStep: facts.QtyStep, MinQty: facts.MinQty, MaxMarketQty: facts.MaxMarketQty, MinIncreaseNotional: facts.MinNotional}
		in.Marks[s] = execution.MarkObservation{Price: facts.MarkPrice, Time: facts.MarkTime}
		in.Settings[s] = facts.Position
		in.InstrumentStatus[s] = facts.Status
		stamps = append(stamps, observation{"rules:" + s, facts.RulesTime}, observation{"mark:" + s, facts.MarkTime}, observation{"settings:" + s, facts.Position.ServerTime})
		if facts.Position.Status != "Normal" {
			denials = append(denials, execution.PreflightDenial{Reason: execution.ReasonPositionStatus, Subject: s})
		}
		if !sameTestnetPosition(inventory[s], facts.Position) {
			denials = append(denials, execution.PreflightDenial{Reason: execution.ReasonPositionMismatch, Subject: s})
		}
	}
	projection, err := planner.ProjectBaselineDeltas(v.Symbols, plan, rules)
	if err != nil {
		return nil, "", err
	}
	in.Deltas = projection.Deltas()
	if weekly != nil {
		if err := weekly.prepare(&in, binding, rules); err != nil {
			return nil, "", err
		}
	}
	buffer, err := model.ParseRate(v.Testnet.MarginBufferRate)
	if err != nil {
		return nil, "", err
	}
	leverage, err := model.ParsePrice(strconv.Itoa(v.Leverage))
	if err != nil {
		return nil, "", err
	}
	if err := recheck(); err != nil {
		return nil, "", err
	}
	at := clock().UTC()
	for _, obs := range stamps {
		if obs.at.IsZero() || obs.at.After(at) || at.Sub(obs.at) > v.Testnet.MaxDataAge {
			denials = append(denials, execution.PreflightDenial{Reason: execution.ReasonStaleData, Subject: obs.source})
		}
	}
	if weekly != nil {
		oldest := in.Balance.ServerTime
		for _, stamp := range append(stamps, observation{"mode", in.Mode.ServerTime}, observation{"inventory", in.Inventory.ServerTime}) {
			if stamp.at.Before(oldest) {
				oldest = stamp.at
			}
		}
		weekly.validUntil = oldest.Add(v.Testnet.MaxDataAge)
	}
	check := execution.Preflight(in, execution.PreflightParams{Now: at, MaxDataAge: v.Testnet.MaxDataAge, TargetLeverage: leverage, MarginBufferRate: buffer, OrderLinkNamespace: "cm-"})
	return append(denials, check.Denials...), equity, nil
}

// sameTestnetPosition сверяет выборки settleCoin и symbol, где явная нулевая позиция возвращается по symbol.
func sameTestnetPosition(inventory, settings model.AccountPosition) bool {
	if inventory.Symbol == "" {
		cmp, err := settings.Size.Cmp(model.Zero())
		return err == nil && cmp == 0
	}
	size, err := inventory.Size.Cmp(settings.Size)
	lev, errLev := inventory.Leverage.Cmp(settings.Leverage)
	return err == nil && errLev == nil && size == 0 && lev == 0 && inventory.PositionIdx == settings.PositionIdx && inventory.Side == settings.Side && inventory.AutoAddMargin == settings.AutoAddMargin && inventory.Status == settings.Status
}
