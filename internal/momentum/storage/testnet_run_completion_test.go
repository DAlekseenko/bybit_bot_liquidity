package storage

import (
	"bytes"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/planner"
)

// testnetCompletionPlan сохраняет очередную неделю с необязательной покупкой единицы BTC.
func testnetCompletionPlan(t *testing.T, db *sql.DB, cfg config.Config, run string, at time.Time, buy bool) (model.TradePlan, map[string]planner.MarketDeltaRules) {
	t.Helper()
	v := cfg.Values()
	r, err := CreateOrReadRebalanceRun(t.Context(), db, RebalanceRunInput{RunID: run, AccountID: v.Testnet.AccountID, StrategyID: v.StrategyID, ScheduledAt: at, Config: cfg})
	migrationResult(t, err, nil)
	q := testQty(t, "1")
	prices, pos, rules := map[string]model.Decimal{}, map[string]model.Decimal{}, map[string]planner.MarketDeltaRules{}
	targets := []model.Target{}
	for _, s := range v.Symbols {
		prices[s], pos[s] = q, model.Zero()
		rules[s] = planner.MarketDeltaRules{QtyStep: q, MinQty: q, MaxMarketQty: testQty(t, "100"), MinIncreaseNotional: model.Zero()}
		target := model.Zero()
		if buy && s == "BTCUSDT" {
			target = q
		}
		targets = append(targets, model.Target{Symbol: s, Quantity: target})
	}
	snap, err := model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "testnet", AccountID: v.Testnet.AccountID, ConfigVersion: "v1", CapturedAt: at, Equity: testQty(t, "100"), Prices: prices, Positions: pos})
	migrationResult(t, err, nil)
	plan, err := model.NewTradePlan(model.PlanInput{Snapshot: snap, Targets: targets, Metadata: model.PlanMetadata{RunID: run, StrategyID: v.StrategyID, ProfileID: v.Profile, ModelID: v.ModelID, FormulaID: "D-01", ScheduledAt: at, EquityCutoffAt: at, ConfigHash: r.ConfigHash, Revision: 1}})
	migrationResult(t, err, nil)
	_, err = StorePlanRevision(t.Context(), db, plan)
	migrationResult(t, err, nil)
	return plan, rules
}

// TestTestnetRunCompletion проверяет атомарность, отказ при устаревших фактах и следующие слоты scheduler.
func TestTestnetRunCompletion(t *testing.T) {
	for _, mode := range []string{"success", "missing", "partial", "changed", "cash-changed", "halted", "expired", "lost", "conflict", "commit-unknown", "rollback", "flat"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db := ownerDatabase(t)
			raw, err := os.ReadFile("../../../configs/momentum.testnet.example.yaml")
			migrationResult(t, err, nil)
			cfg, err := config.Parse(bytes.Replace(raw, []byte("trading_enabled: false"), []byte("trading_enabled: true"), 1))
			migrationResult(t, err, nil)
			v := cfg.Values()
			s := ControlScope{"testnet", v.Testnet.AccountID, v.StrategyID}
			at := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
			plan, rules := testnetCompletionPlan(t, db, cfg, "week1", at, mode != "flat")
			testnetCompletionPlan(t, db, cfg, "week2", at.Add(7*24*time.Hour), false)
			meta := plan.Metadata()
			bindControl(t, db, s, 1, "ACTIVE", "INITIALIZE", meta.ConfigHash)
			if mode != "missing" && mode != "flat" {
				dp, err := planner.ProjectBaselineDeltas(v.Symbols, plan, rules)
				migrationResult(t, err, nil)
				batch, err := execution.BuildOrderIntents(plan, dp, rules)
				migrationResult(t, err, nil)
				in := batch.Intents[0]
				err = RecordOrderIntent(ctx, db, OrderIntent{IntentID: in.IntentID, OrderLinkID: in.OrderLinkID, Environment: in.Environment, AccountID: in.AccountID, RunID: in.RunID, PlanRevision: in.PlanRevision, PlanHash: in.PlanHash, Symbol: in.Symbol, Side: in.Side, Quantity: in.Quantity, ReduceOnly: in.ReduceOnly})
				migrationResult(t, err, nil)
				_, err = BeginTestnetSendAttempt(ctx, db, s.Environment, s.AccountID, in.OrderLinkID, 0)
				migrationResult(t, err, nil)
				qty := "1"
				if mode == "partial" {
					qty = "0.4"
				}
				fill := testFill(t, "exec", qty)
				fill.Symbol, fill.Side = in.Symbol, in.Side
				_, err = RecordFill(ctx, db, s.Environment, s.AccountID, in.OrderLinkID, fill)
				migrationResult(t, err, nil)
			}
			limits := TestnetFactsLimits{MaxIntents: 10, MaxFills: 10}
			f, err := ReadTestnetAccountFacts(ctx, db, s, meta.RunID, limits)
			migrationResult(t, err, nil)
			proof := TestnetRepairProof{Facts: f, Limits: limits, LastAttempts: map[string]int64{}}
			if mode == "cash-changed" {
				proof.Cash = []execution.LedgerEntry{}
				proof.CashFrom, proof.CashEnd = at, at.Add(7*24*time.Hour)
			}
			for _, it := range f.Intents {
				proof.LastAttempts[it.OrderLinkID] = 1
			}
			id := ownerID("completion", s.StrategyID)
			id.AccountID = s.AccountID
			o := acquireOwner(t, db, id, time.Now().UTC())
			session, err := BeginTestnetRecovery(ctx, db, o, s)
			migrationResult(t, err, nil)
			migrationResult(t, session.Complete(ctx, proof, time.Now().UTC()), nil)
			a := TestnetPlanApproval{Scope: s, RunID: meta.RunID, PlanHash: plan.Hash(), ConfigHash: meta.ConfigHash, ControlRevision: 1, Until: time.Now().Add(time.Minute)}
			permit, err := NewTestnetPlanPermit(ctx, db, o, a)
			migrationResult(t, err, nil)
			if mode == "cash-changed" {
				_, err = RecordCashLedgerEntry(ctx, db, CashLedgerEntry{Environment: s.Environment, AccountID: s.AccountID, Kind: "TRANSFER",
					SourceID: "unproven-transfer", AmountUSDT: testQty(t, "1"), OccurredAt: at.Add(24 * time.Hour)})
				migrationResult(t, err, nil)
			}
			var want error
			commit := (*sql.Tx).Commit
			switch mode {
			case "partial", "missing":
				want = ErrRunCompletionConflict
			case "cash-changed":
				want = ErrTestnetRepairsStale
			case "changed":
				proof.Facts.Intents = nil
				want = ErrTestnetRepairsStale
			case "halted":
				bindControl(t, db, s, 2, "HALTED", "HALT", meta.ConfigHash)
				want = ErrTestnetRepairsStale
			case "expired":
				permit.approval.Until = time.Now().Add(-time.Second)
				want = ErrTestnetPlanPermit
			case "lost":
				_, err = o.conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", o.key)
				migrationResult(t, err, nil)
				want = ErrOwnerLost
			case "conflict":
				_, err = CompleteRebalanceRun(ctx, db, RunCompletion{RunID: meta.RunID, Outcome: RunFailed, PlanRevision: 1, PlanHash: plan.Hash(), Reason: "other"})
				migrationResult(t, err, nil)
				want = ErrRunCompletionConflict
			case "commit-unknown":
				commit = func(tx *sql.Tx) error { migrationResult(t, tx.Commit(), nil); return driver.ErrBadConn }
				want = ErrTestnetCompletionUnknown
			case "rollback":
				commit = func(tx *sql.Tx) error { migrationResult(t, tx.Rollback(), nil); return driver.ErrBadConn }
				want = ErrTestnetCompletionUnknown
			}
			got, err := permit.completeRun(ctx, proof, rules, commit)
			migrationResult(t, err, want)
			saved, found, err := ReadRunCompletion(ctx, db, meta.RunID)
			migrationResult(t, err, nil)
			if mode == "conflict" {
				if !found || saved.Outcome != RunFailed {
					t.Fatal("изменён прежний итог", saved)
				}
				return
			}
			if want != nil && mode != "commit-unknown" {
				if found {
					t.Fatal("итог сохранён при отказе", saved)
				}
				return
			}
			if !found || saved.Outcome != RunCompleted || saved.PlanRevision != 1 || saved.PlanHash != plan.Hash() || saved.Reason != TestnetRunCompletionReason || saved.CompletedAt.IsZero() {
				t.Fatal("не подтверждён итог", saved)
			}
			if want == nil && saved != got {
				t.Fatal("прочитан другой результат", got, saved)
			}
			migrationResult(t, permit.Permit(ctx), ErrTestnetPlanPermit)
			replayed, err := permit.CompleteRun(ctx, proof, rules)
			if err != nil || replayed != saved {
				t.Fatal("повтор утратил результат", replayed, err)
			}
			next, yes, err := ReadUnfinishedPlannedRun(ctx, db, s.AccountID, s.StrategyID)
			if err != nil || !yes || next.RunID != "week2" {
				t.Fatal("не освобождён следующий слот", next.RunID, err)
			}
			if mode == "success" {
				second, err := ReadTestnetAccountFacts(ctx, db, s, next.RunID, limits)
				migrationResult(t, err, nil)
				secondProof := TestnetRepairProof{Facts: second, Limits: limits}
				secondSession, err := BeginTestnetRecovery(ctx, db, o, s)
				migrationResult(t, err, nil)
				migrationResult(t, secondSession.Complete(ctx, secondProof, time.Now().UTC()), nil)
				a.RunID, a.PlanHash = next.RunID, second.Binding.Plan.Plan.Hash()
				secondPermit, err := NewTestnetPlanPermit(ctx, db, o, a)
				migrationResult(t, err, nil)
				_, err = secondPermit.CompleteRun(ctx, secondProof, rules)
				migrationResult(t, err, nil)
				_, found, err = ReadUnfinishedPlannedRun(ctx, db, s.AccountID, s.StrategyID)
				if err != nil || found {
					t.Fatal("вторая неделя не завершена", err)
				}
			}
			if errors.Is(want, ErrTestnetCompletionUnknown) && got.RunID != "" {
				t.Fatal("неизвестный COMMIT был подтверждён")
			}
		})
	}
}
