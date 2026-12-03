package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
)

// TestTestnetStartupRepairs проверяет единый commit, повтор, откат, потерю owner и конфликт поколений на PostgreSQL.
func TestTestnetStartupRepairs(t *testing.T) {
	for _, mode := range []string{"commit", "closed-old-plan", "committed-no-response", "rollback", "foreign", "different-db", "stale-control", "stale-attempt", "lost", "cancel", "commit-unknown"} {
		t.Run(mode, func(t *testing.T) {
			db, s, plan := factsFixture(t)
			ctx := t.Context()
			sourcePlan := plan
			if mode == "closed-old-plan" {
				sourcePlan = historicalPlan(t, db, s, plan)
			}
			it := factIntent(t, db, s, sourcePlan, "cm-intent", model.FillBuy, "4")
			_, err := BeginTestnetSendAttempt(ctx, db, s.Environment, s.AccountID, it.OrderLinkID, 0)
			migrationResult(t, err, nil)
			if mode == "closed-old-plan" {
				migrationResult(t, SetOrderIntentState(ctx, db, s.Environment, s.AccountID, it.OrderLinkID, "CANCELLED"), nil)
			}
			limits := TestnetFactsLimits{MaxIntents: 5, MaxFills: 5}
			f, err := ReadTestnetAccountFacts(ctx, db, s, plan.Metadata.RunID, limits)
			migrationResult(t, err, nil)
			id := OwnerIdentity{Environment: s.Environment, AccountID: s.AccountID, StrategyID: s.StrategyID, SessionID: "session", Host: "host", ProcessID: 7}
			if mode == "foreign" {
				id.AccountID = "other"
			}
			owner := acquireOwner(t, db, id, time.Now().UTC())
			dbArg := db
			p := TestnetRepairProof{Facts: f, Limits: limits, LastAttempts: map[string]int64{it.OrderLinkID: 1}}
			repairs := []execution.Repair{{Kind: execution.RepairMarkState, OrderLinkID: it.OrderLinkID, State: execution.StateAcknowledged}, {Kind: execution.RepairRecordFill, OrderLinkID: it.OrderLinkID, Fill: testFill(t, "fill", "2")}}
			var want error
			switch mode {
			case "closed-old-plan":
				repairs = repairs[1:]
			case "foreign":
				want = ErrOwnerArgument
			case "different-db":
				dbArg = completionPool(t, db)
				want = ErrOwnerArgument
			case "rollback":
				repairs[1].Fill.Symbol = "OTHER"
				want = ErrExecutionConflict
			case "stale-control":
				bindControl(t, db, s, 2, "HALTED", "HALT", plan.Metadata.ConfigHash)
				want = ErrTestnetRepairsStale
			case "stale-attempt":
				p.LastAttempts[it.OrderLinkID] = 2
				want = ErrTestnetRepairsStale
			case "lost":
				migrationResult(t, owner.Release(ctx, time.Now().UTC()), nil)
				want = ErrOwnerLost
			case "cancel":
				c, cancel := context.WithCancel(ctx)
				cancel()
				ctx = c
				want = context.Canceled
			case "commit-unknown":
				marketStatement(t, db, `CREATE FUNCTION public.fail_repair_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'deferred'; END $$`, true)
				marketStatement(t, db, `CREATE CONSTRAINT TRIGGER fail_repair_commit AFTER INSERT ON momentum.fills DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.fail_repair_commit()`, true)
				want = ErrTestnetRepairsUnknown
			}
			if mode == "committed-no-response" {
				want = ErrTestnetRepairsUnknown
				err = applyTestnetStartupRepairs(ctx, dbArg, owner, p, repairs, func(tx *sql.Tx) error {
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
					return driver.ErrBadConn
				})
			} else {
				err = ApplyTestnetStartupRepairs(ctx, dbArg, owner, p, repairs)
			}
			migrationResult(t, err, want)
			query := "SELECT state FROM momentum.order_intents WHERE order_link_id='cm-intent'"
			if mode == "closed-old-plan" {
				migrationValue(t, db, query, "CANCELLED")
				migrationValue(t, db, "SELECT count(*) FROM momentum.fills", "1")
				migrationValue(t, db, "SELECT count(*) FROM momentum.ledger_entries", "2")
			} else if mode == "commit" || mode == "committed-no-response" {
				migrationValue(t, db, query, "PARTIALLY_FILLED")
				migrationValue(t, db, "SELECT count(*) FROM momentum.fills", "1")
				migrationValue(t, db, "SELECT string_agg(kind,',' ORDER BY kind) FROM momentum.ledger_entries", "FEE,FILL")
				migrationResult(t, ApplyTestnetStartupRepairs(ctx, db, owner, p, repairs), ErrTestnetRepairsStale)
				migrationValue(t, db, "SELECT count(*) FROM momentum.ledger_entries", "2")
			} else {
				migrationValue(t, db, query, "SENT")
				migrationValue(t, db, "SELECT count(*) FROM momentum.fills", "0")
				migrationValue(t, db, "SELECT count(*) FROM momentum.ledger_entries", "0")
			}
			if mode != "foreign" && mode != "different-db" && mode != "lost" {
				migrationResult(t, owner.Permit(t.Context()), ErrOwnerReconciliationRequired)
			}
		})
	}
}
