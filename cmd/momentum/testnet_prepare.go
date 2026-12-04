package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/paper"
	"bybit_bot_liquidity/internal/momentum/planner"
	"bybit_bot_liquidity/internal/momentum/storage"
)

type testnetClosedThrough struct{ at time.Time }

// ClosedThrough возвращает границу полностью проверенного пакета ROC30.
func (c testnetClosedThrough) ClosedThrough(context.Context) (time.Time, error) { return c.at, nil }

type preparedTestnetPlan struct {
	RunID      string            `json:"run_id"`
	ConfigHash string            `json:"config_sha256"`
	PlanHash   string            `json:"plan_sha256"`
	Cutoff     time.Time         `json:"equity_cutoff_utc"`
	Targets    map[string]string `json:"target_qty"`
	Source     string            `json:"source_batch_sha256,omitempty"`
	Fee        string            `json:"one_sided_fee_rate,omitempty"`
	Existing   bool              `json:"existing"`
}

// writePreparedPlan печатает сохранённые цели и, только при построении, источник исходного расчёта.
func writePreparedPlan(out io.Writer, plan model.TradePlan, batch, fee string) error {
	m := plan.Metadata()
	r := preparedTestnetPlan{RunID: m.RunID, ConfigHash: m.ConfigHash, PlanHash: plan.Hash(), Cutoff: m.EquityCutoffAt, Source: batch, Fee: fee, Existing: batch == "", Targets: map[string]string{}}
	for _, t := range plan.Targets() {
		q, e := t.Quantity.WireDecimal()
		if e != nil {
			return e
		}
		r.Targets[t.Symbol] = q
	}
	return json.NewEncoder(out).Encode(r)
}

// runTestnetPrepare сохраняет первый детерминированный план понедельника и возвращает его для проверки оператору.
func runTestnetPrepare(ctx context.Context, args []string, out io.Writer, rt paperRuntime) error {
	f := flag.NewFlagSet("testnet prepare", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	path := f.String("config", "", "")
	batchHash := f.String("signals", "", "")
	slot := f.String("scheduled", "", "")
	feeText := f.String("fee-rate", "", "")
	window := f.Duration("window", 0, "")
	timeout := f.Duration("timeout", 0, "")
	if f.Parse(args) != nil || f.NArg() != 0 || *path == "" || len(*batchHash) != 64 || *window <= 0 || *window > 7*24*time.Hour || *timeout <= 0 {
		return errors.New("invalid testnet prepare parameters")
	}
	scheduled, err := time.Parse(time.RFC3339Nano, *slot)
	scheduled = scheduled.UTC()
	if err != nil || scheduled.Weekday() != time.Monday || !scheduled.Truncate(24*time.Hour).Equal(scheduled) {
		return errors.New("scheduled time must be Monday 00:00 UTC")
	}
	fee, err := model.ParseRate(*feeText)
	zero, e := fee.Cmp(model.Zero())
	one, _ := model.ParseRate("1")
	cmp, _ := fee.Cmp(one)
	if err != nil || e != nil || zero < 0 || cmp >= 0 {
		return errors.New("invalid one-sided fee rate")
	}
	cfg, err := config.Load(*path)
	if err != nil {
		return errors.New("invalid Testnet configuration")
	}
	v := cfg.Values()
	if v.Mode != "testnet" || v.Testnet == nil || v.Profile != "baseline_delta_1x" || v.ModelID != "roc30" || v.StartPolicy != "next_monday" {
		return errors.New("testnet baseline next_monday required")
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	db, err := storage.OpenMomentumPostgres(ctx, os.Getenv("MOMENTUM_POSTGRES_DSN"))
	if err != nil {
		return safeJournalError(ctx, "cannot open Testnet plan journal", err)
	}
	defer db.Close()
	_, hash, err := cfg.Snapshot()
	if err != nil {
		return err
	}
	pending, found, err := storage.ReadUnfinishedPlannedRun(ctx, db, v.Testnet.AccountID, v.StrategyID)
	if err != nil {
		return safeJournalError(ctx, "cannot verify existing Testnet plans", err)
	}
	if found {
		return readPreparedTestnetPlan(ctx, db, out, pending, hash, scheduled)
	}
	if !v.Testnet.TradingEnabled {
		return errors.New("disabled testnet configuration cannot reserve an executable weekly plan")
	}
	inWindow := func() bool { at := rt.now().UTC(); return !at.Before(scheduled) && at.Before(scheduled.Add(*window)) }
	if !inWindow() {
		return errors.New("outside approved weekly preparation window")
	}
	signal, err := storage.ReadSignalBatch(ctx, db, *batchHash)
	if err != nil {
		return safeJournalError(ctx, "weekly signal batch unavailable", err)
	}
	active, err := signal.Batch.ActiveAt(cfg, scheduled)
	if err != nil {
		return errors.New("signal configuration or cutoff mismatch")
	}
	schedule := paper.Scheduler{Store: paper.DBRunStore{DB: db}, Data: testnetClosedThrough{scheduled}, Config: cfg, AccountID: v.Testnet.AccountID, Deadline: *window, Poll: v.Testnet.PollInterval}
	decision, err := schedule.Tick(ctx, rt.now().UTC())
	if err != nil {
		return safeJournalError(ctx, "weekly schedule unavailable", err)
	}
	if decision.Action != paper.ActionRun || !decision.Run.ScheduledAt.Equal(scheduled) || decision.Run.ConfigHash != hash {
		return errors.New("weekly slot unavailable or already complete")
	}
	if decision.Resume {
		return readPreparedTestnetPlan(ctx, db, out, decision.Run, hash, scheduled)
	}
	client, err := bybit.NewAuthenticatedClient("https://api-testnet.bybit.com", os.Getenv("MOMENTUM_TESTNET_API_KEY"), os.Getenv("MOMENTUM_TESTNET_API_SECRET"), &http.Client{Transport: rt.transport, Timeout: v.Testnet.RESTDeadline})
	if err != nil {
		return errors.New("cannot initialize Testnet planning reader")
	}
	snap, steps, err := readTestnetPlanningSnapshot(ctx, client, v, scheduled, rt.now)
	if err != nil {
		return err
	}
	targets, err := planner.BaselineTargets(v.Symbols, snap, active, steps, fee)
	if err != nil {
		return fmt.Errorf("compute D-01 targets: %w", err)
	}
	p, err := model.NewTradePlan(model.PlanInput{Snapshot: snap, Targets: targets, Metadata: model.PlanMetadata{RunID: decision.Run.RunID, StrategyID: v.StrategyID, ProfileID: v.Profile, ModelID: v.ModelID, FormulaID: "D-01", ConfigHash: hash, ScheduledAt: scheduled, EquityCutoffAt: snap.CapturedAt(), Revision: 1}})
	if err != nil {
		return fmt.Errorf("build Testnet plan: %w", err)
	}
	if !inWindow() {
		return errors.New("weekly preparation window expired")
	}
	saved, err := storage.StorePlanRevision(ctx, db, p)
	if errors.Is(err, storage.ErrPlanRevisionConflict) {
		return readPreparedTestnetPlan(ctx, db, out, decision.Run, hash, scheduled)
	}
	if err != nil {
		return safeJournalError(ctx, "cannot confirm stored Testnet plan", err)
	}
	return writePreparedPlan(out, saved.Plan, *batchHash, *feeText)
}

// readPreparedTestnetPlan возвращает именно выбранный незавершённый недельный план после проверки исходного run.
func readPreparedTestnetPlan(ctx context.Context, db *sql.DB, out io.Writer, r storage.StoredRebalanceRun, hash string, scheduled time.Time) error {
	if r.ConfigHash != hash || !r.ScheduledAt.Equal(scheduled) {
		return errors.New("different unfinished Testnet plan or configuration")
	}
	p, found, err := storage.ReadLatestPlanRevision(ctx, db, r.RunID)
	if err != nil || !found {
		return safeJournalError(ctx, "existing Testnet plan unavailable", err)
	}
	if p.Plan.Snapshot().Environment() != "testnet" || p.Plan.Metadata().ConfigHash != hash || !p.Plan.Metadata().ScheduledAt.Equal(r.ScheduledAt) {
		return errors.New("stored Testnet plan mismatch")
	}
	if _, done, err := storage.ReadRunCompletion(ctx, db, r.RunID); err != nil || done {
		return errors.New("testnet run completed or unavailable")
	}
	return writePreparedPlan(out, p.Plan, "", "")
}
