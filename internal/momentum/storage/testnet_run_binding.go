package storage

import (
	"context"
	"database/sql"
	"errors"

	"bybit_bot_liquidity/internal/momentum/config"
)

// ErrTestnetRunBinding обозначает неподтверждённый снимок запуска и управления.
var ErrTestnetRunBinding = errors.New("testnet run binding unavailable")

// TestnetRunBinding содержит подтверждённые данные одного запуска на момент чтения.
type TestnetRunBinding struct {
	Scope         ControlScope
	RunID         string
	Config        config.Config
	ConfigPayload []byte
	ConfigHash    string
	Plan          StoredPlanRevision
	Control       ControlState
}

// ReadTestnetRunBinding читает исходную конфигурацию и последние ревизии плана и управления.
func ReadTestnetRunBinding(ctx context.Context, db *sql.DB, scope ControlScope, runID string) (TestnetRunBinding, error) {
	if ctx == nil || db == nil || scope.Environment != "testnet" || !validRebalanceRunID(scope.AccountID) ||
		!validRebalanceRunID(scope.StrategyID) || !validRebalanceRunID(runID) {
		return TestnetRunBinding{}, errors.Join(ErrTestnetRunBinding, ErrRebalanceRunArgument)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return TestnetRunBinding{}, errors.Join(ErrTestnetRunBinding, ctx.Err())
	}
	defer tx.Rollback()
	binding, err := readTestnetRunBinding(ctx, tx, scope, runID)
	if err != nil {
		return TestnetRunBinding{}, errors.Join(ErrTestnetRunBinding, err)
	}
	if err := tx.Commit(); err != nil {
		return TestnetRunBinding{}, errors.Join(ErrTestnetRunBinding, ctx.Err())
	}
	return binding, nil
}

// readTestnetRunBinding сверяет конфигурацию и идентичность в одном снимке транзакции.
func readTestnetRunBinding(ctx context.Context, tx *sql.Tx, scope ControlScope, runID string) (TestnetRunBinding, error) {
	b := TestnetRunBinding{Scope: scope, RunID: runID}
	var planRevision uint64
	err := tx.QueryRowContext(ctx, `SELECT c.payload, trunc(p.revision)::text FROM momentum.rebalance_runs r
 JOIN momentum.config_snapshots c ON c.config_hash = r.config_hash
 JOIN momentum.plan_revisions p ON p.run_id = r.run_id
 WHERE r.run_id=$1 AND r.account_id=$2 AND r.strategy_id=$3
 ORDER BY p.revision DESC LIMIT 1`, runID, scope.AccountID, scope.StrategyID).Scan(&b.ConfigPayload, &planRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return TestnetRunBinding{}, ErrPlanRevisionAbsent
	}
	if err != nil {
		return TestnetRunBinding{}, rebalanceRunFailure(ctx, nil)
	}
	// Штатный читатель сверяет payload/hash плана и канонические байты его run/config.
	b.Plan, err = readPlanRevision(ctx, tx, runID, planRevision)
	if err != nil {
		return TestnetRunBinding{}, err
	}
	b.ConfigHash = b.Plan.Plan.Metadata().ConfigHash
	b.Config, err = config.Parse(b.ConfigPayload)
	cfg := b.Config.Values()
	if err != nil || cfg.Mode != scope.Environment || cfg.Testnet == nil ||
		cfg.Testnet.AccountID != scope.AccountID || cfg.StrategyID != scope.StrategyID {
		return TestnetRunBinding{}, ErrRebalanceRunCorrupt
	}
	var controlHash string
	err = tx.QueryRowContext(ctx, `SELECT revision, mode, encode(config_hash,'hex')
 FROM momentum.control_revisions WHERE environment=$1 AND account_id=$2 AND strategy_id=$3
 ORDER BY revision DESC LIMIT 1`, scope.Environment, scope.AccountID, scope.StrategyID).
		Scan(&b.Control.Revision, &b.Control.Mode, &controlHash)
	if errors.Is(err, sql.ErrNoRows) {
		return TestnetRunBinding{}, ErrControlAbsent
	}
	if err != nil {
		return TestnetRunBinding{}, controlFailure(ctx, nil)
	}
	if controlHash != b.ConfigHash {
		return TestnetRunBinding{}, ErrControlConflict
	}
	return b, nil
}
