package storage

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"

	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/model"
)

// testnetBindingFixture сохраняет запуск и готовит согласованный первый план.
func testnetBindingFixture(t *testing.T, otherAccount bool) (*sql.DB, ControlScope, model.PlanInput, []byte) {
	t.Helper()
	db, run := runRepositoryFixture(t)
	cfg, err := config.Load("../../../configs/momentum.testnet.example.yaml")
	migrationResult(t, err, nil)
	run.Config, run.AccountID = cfg, cfg.Values().Testnet.AccountID
	if otherAccount {
		run.AccountID = "other-account"
	}
	stored, err := CreateOrReadRebalanceRun(t.Context(), db, run)
	migrationResult(t, err, nil)
	in, _ := planRepositoryInput(t)
	old := in.Snapshot
	in.Metadata.RunID, in.Metadata.ScheduledAt, in.Metadata.ConfigHash = run.RunID, run.ScheduledAt, stored.ConfigHash
	in.Snapshot, err = model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "testnet", AccountID: run.AccountID,
		ConfigVersion: old.ConfigVersion(), CapturedAt: old.CapturedAt(), Equity: old.Equity(), Prices: old.Prices(), Positions: old.Positions()})
	migrationResult(t, err, nil)
	return db, ControlScope{"testnet", run.AccountID, run.StrategyID}, in, stored.ConfigPayload
}

// bindControl добавляет очередную ревизию с заданным хэшем исходной конфигурации.
func bindControl(t *testing.T, db *sql.DB, s ControlScope, rev int, mode, action, hash string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO momentum.control_revisions
 (environment,account_id,strategy_id,revision,mode,action,actor,reason,config_hash)
 VALUES ($1,$2,$3,$4,$5,$6,'SYSTEM','binding test',decode($7,'hex'))`,
		s.Environment, s.AccountID, s.StrategyID, rev, mode, action, hash)
	migrationResult(t, err, nil)
}

// requireBindingFailure проверяет, что ошибка не выдаёт ни одного частичного факта.
func requireBindingFailure(t *testing.T, ctx context.Context, db *sql.DB, scope ControlScope, runID string, want error) {
	t.Helper()
	got, err := ReadTestnetRunBinding(ctx, db, scope, runID)
	if !errors.Is(err, ErrTestnetRunBinding) || !errors.Is(err, want) || !reflect.DeepEqual(got, TestnetRunBinding{}) {
		t.Fatalf("binding=%+v err=%v want=%v", got, err, want)
	}
}

// TestTestnetRunBinding проверяет отсутствие записи из reader и снимок при смене ревизий.
func TestTestnetRunBinding(t *testing.T) {
	db, scope, in, payload := testnetBindingFixture(t, false)
	ctx, runID := t.Context(), in.Metadata.RunID
	requireBindingFailure(t, ctx, db, scope, runID, ErrPlanRevisionAbsent)
	migrationValue(t, db, "SELECT count(*) FROM momentum.plan_revisions", "0")
	first := planRepositoryPlan(t, in)
	_, err := StorePlanRevision(ctx, db, first)
	migrationResult(t, err, nil)
	requireBindingFailure(t, ctx, db, scope, runID, ErrControlAbsent)
	migrationValue(t, db, "SELECT count(*) FROM momentum.control_revisions", "0")
	bindControl(t, db, scope, 1, "ACTIVE", "INITIALIZE", in.Metadata.ConfigHash)
	bindControl(t, db, scope, 2, "PAUSED_ENTRIES", "PAUSE_ENTRIES", in.Metadata.ConfigHash)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	migrationResult(t, err, nil)
	defer tx.Rollback()
	old, err := readTestnetRunBinding(ctx, tx, scope, runID)
	migrationResult(t, err, nil)
	fresh := completionPool(t, db)
	in.Metadata.Revision, in.Metadata.PreviousHash = 2, first.Hash()
	second := planRepositoryPlan(t, in)
	_, err = StorePlanRevision(ctx, fresh, second)
	migrationResult(t, err, nil)
	bindControl(t, fresh, scope, 3, "HALTED", "HALT", in.Metadata.ConfigHash)
	still, err := readTestnetRunBinding(ctx, tx, scope, runID)
	migrationResult(t, err, nil)
	if !reflect.DeepEqual(old, still) || still.Plan.Plan.Hash() != first.Hash() || still.Control != (ControlState{2, "PAUSED_ENTRIES"}) {
		t.Fatal("изменился согласованный снимок предыдущей ревизии")
	}
	migrationResult(t, tx.Commit(), nil)
	got, err := ReadTestnetRunBinding(ctx, fresh, scope, runID)
	migrationResult(t, err, nil)
	configBytes, hash, err := got.Config.Snapshot()
	migrationResult(t, err, nil)
	if got.RunID != runID || got.Scope != scope || got.ConfigHash != hash || !bytes.Equal(configBytes, payload) ||
		!bytes.Equal(got.ConfigPayload, payload) || got.Plan.Plan.Hash() != second.Hash() || got.Control != (ControlState{3, "HALTED"}) {
		t.Fatal("новый пул прочитал несогласованные план, управление или конфигурацию")
	}
	for _, other := range []ControlScope{{"testnet", "another", scope.StrategyID}, {"testnet", scope.AccountID, "another"}} {
		requireBindingFailure(t, ctx, db, other, runID, ErrPlanRevisionAbsent)
	}
	requireBindingFailure(t, ctx, db, scope, "absent", ErrPlanRevisionAbsent)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	requireBindingFailure(t, canceled, db, scope, runID, context.Canceled)
}

// TestTestnetRunBindingRejects проверяет границы режима, счёта и конфигурации управления.
func TestTestnetRunBindingRejects(t *testing.T) {
	ctx := t.Context()
	paperDB, pin := planRepositoryFixture(t)
	_, err := StorePlanRevision(ctx, paperDB, planRepositoryPlan(t, pin))
	migrationResult(t, err, nil)
	ps := ControlScope{"testnet", pin.Snapshot.AccountID(), pin.Metadata.StrategyID}
	requireBindingFailure(t, ctx, paperDB, ps, pin.Metadata.RunID, ErrRebalanceRunCorrupt)
	ps.Environment = "paper"
	requireBindingFailure(t, ctx, paperDB, ps, pin.Metadata.RunID, ErrRebalanceRunArgument)
	db, scope, in, _ := testnetBindingFixture(t, true)
	_, err = StorePlanRevision(ctx, db, planRepositoryPlan(t, in))
	migrationResult(t, err, nil)
	requireBindingFailure(t, ctx, db, scope, in.Metadata.RunID, ErrRebalanceRunCorrupt)
	db, scope, in, _ = testnetBindingFixture(t, false)
	_, err = StorePlanRevision(ctx, db, planRepositoryPlan(t, in))
	migrationResult(t, err, nil)
	other, hash, err := runRepositoryConfig(t, true).Snapshot()
	migrationResult(t, err, nil)
	_, err = db.Exec("INSERT INTO momentum.config_snapshots(config_hash,payload) VALUES(decode($1,'hex'),$2)", hash, other)
	migrationResult(t, err, nil)
	bindControl(t, db, scope, 1, "ACTIVE", "INITIALIZE", hash)
	requireBindingFailure(t, ctx, db, scope, in.Metadata.RunID, ErrControlConflict)
}

// TestTestnetRunBindingCorrupt проверяет отказ при повреждённом теле или доменном хэше плана.
func TestTestnetRunBindingCorrupt(t *testing.T) {
	for _, corruptPayload := range []bool{true, false} {
		db, scope, in, _ := testnetBindingFixture(t, false)
		plan := planRepositoryPlan(t, in)
		payload, err := model.EncodeTradePlan(plan)
		migrationResult(t, err, nil)
		hash := plan.Hash()
		if corruptPayload {
			payload = []byte("corrupt")
		} else {
			hash = strings.Repeat("0", 64)
		}
		_, err = db.Exec(`INSERT INTO momentum.plan_revisions(run_id,revision,plan_hash,payload,payload_sha256)
 VALUES($1,1.000,decode($2,'hex'),$3,sha256($3::bytea))`, in.Metadata.RunID, hash, payload)
		migrationResult(t, err, nil)
		bindControl(t, db, scope, 1, "ACTIVE", "INITIALIZE", in.Metadata.ConfigHash)
		requireBindingFailure(t, t.Context(), db, scope, in.Metadata.RunID, ErrPlanRevisionCorrupt)
	}
}
