package storage

import (
	"context"
	"database/sql"
	"errors"
	"reflect"

	"bybit_bot_liquidity/internal/momentum/execution"
)

// ErrTestnetRepairsStale означает, что подтверждение уже не соответствует журналу.
var ErrTestnetRepairsStale = errors.New("testnet startup repair proof is stale")

// ErrTestnetRepairsUnknown означает, что итог COMMIT требует нового чтения фактов и биржи.
var ErrTestnetRepairsUnknown = errors.New("testnet startup repair commit unconfirmed")

// TestnetRepairProof содержит проверенный журнал счёта и номера последних сверенных попыток.
type TestnetRepairProof struct {
	Facts        TestnetAccountFacts
	Limits       TestnetFactsLimits
	LastAttempts map[string]int64
}

// ApplyTestnetStartupRepairs атомарно записывает подтверждённые действия; владелец остаётся заблокирован.
func ApplyTestnetStartupRepairs(ctx context.Context, db *sql.DB, o *ExecutionOwner, p TestnetRepairProof, repairs []execution.Repair) error {
	return applyTestnetStartupRepairs(ctx, db, o, p, repairs, (*sql.Tx).Commit)
}

// applyTestnetStartupRepairs принимает границу COMMIT для воспроизведения потери ответа PostgreSQL.
func applyTestnetStartupRepairs(ctx context.Context, db *sql.DB, o *ExecutionOwner, p TestnetRepairProof, repairs []execution.Repair, commit func(*sql.Tx) error) error {
	s := p.Facts.Binding.Scope
	if ctx == nil || db == nil || o == nil || s.Environment != "testnet" || p.Limits.MaxFills <= 0 || p.Limits.MaxIntents <= 0 || len(repairs) == 0 {
		return ErrExecutionArgument
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.db != db || s != (ControlScope{o.id.Environment, o.id.AccountID, o.id.StrategyID}) {
		return ErrOwnerArgument
	}
	o.reconcile = true
	if err := o.checkLocked(ctx); err != nil {
		return errors.Join(ErrOwnerLost, ctx.Err(), err)
	}
	tx, err := o.conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return executionFailure(ctx, nil)
	}
	defer tx.Rollback()
	if err := verifyTestnetRecoveryFacts(ctx, tx, o, p); err != nil {
		return err
	}
	current := p.Facts
	intents := make(map[string]TestnetIntentFact, len(current.Intents))
	for _, it := range current.Intents {
		intents[it.OrderLinkID] = it
	}
	recording := false
	marked := map[string]bool{}
	for _, r := range repairs {
		it, ok := intents[r.OrderLinkID]
		historicalFill := r.Kind == execution.RepairRecordFill && it.State == "CANCELLED"
		if !ok || (!historicalFill && it.PlanHash != current.Binding.Plan.Plan.Hash()) {
			return ErrTestnetRepairsStale
		}
		if err := verifyRecoveryAttempt(ctx, tx, s, r.OrderLinkID, p.LastAttempts[r.OrderLinkID]); err != nil {
			return err
		}
		switch r.Kind {
		case execution.RepairMarkState:
			if recording || marked[r.OrderLinkID] || (r.State != execution.StateAcknowledged && r.State != execution.StateCancelled && r.State != execution.StateRejected) {
				return ErrExecutionArgument
			}
			if it.State != "SENT" && it.State != "UNKNOWN" && it.State != "ACKNOWLEDGED" && it.State != "PARTIALLY_FILLED" {
				return ErrTestnetRepairsStale
			}
			if it.State == "PARTIALLY_FILLED" && r.State != execution.StateCancelled {
				return ErrTestnetRepairsStale
			}
			res, err := tx.ExecContext(ctx, `UPDATE momentum.order_intents SET state=$4,updated_at=CURRENT_TIMESTAMP WHERE environment=$1 AND account_id=$2 AND order_link_id=$3 AND state=$5`, s.Environment, s.AccountID, r.OrderLinkID, string(r.State), it.State)
			if n, err := rowsAffected(res, err); err != nil || n != 1 {
				return executionFailure(ctx, ErrExecutionConflict)
			}
			marked[r.OrderLinkID] = true
			it.State = string(r.State)
			intents[r.OrderLinkID] = it
		case execution.RepairRecordFill:
			recording = true
			if it.State != "ACKNOWLEDGED" && it.State != "PARTIALLY_FILLED" && it.State != "CANCELLED" {
				return ErrTestnetRepairsStale
			}
			values, err := fillWireValues(ctx, s.Environment, s.AccountID, r.OrderLinkID, r.Fill)
			if err != nil {
				return err
			}
			res, err := recordFillTx(ctx, tx, s.Environment, s.AccountID, r.OrderLinkID, r.Fill, values, nil)
			if err != nil {
				return err
			}
			if !res.inserted {
				return ErrTestnetRepairsStale
			}
			it.State = res.state
			intents[r.OrderLinkID] = it
		default:
			return ErrExecutionArgument
		}
	}
	if err := commit(tx); err != nil {
		return errors.Join(ErrTestnetRepairsUnknown, ctx.Err())
	}
	return nil
}

// verifyTestnetRecoveryFacts блокирует изменения и сверяет proof с реальным состоянием PostgreSQL.
func verifyTestnetRecoveryFacts(ctx context.Context, tx *sql.Tx, o *ExecutionOwner, p TestnetRepairProof) error {
	s := p.Facts.Binding.Scope
	// Запираем новые ревизии и записи до сравнения: отдельный INSERT не обязан менять прежнюю строку.
	_, err := tx.ExecContext(ctx, `LOCK TABLE momentum.control_revisions, momentum.plan_revisions, momentum.order_intents,
 momentum.testnet_send_attempts, momentum.fills, momentum.ledger_entries IN SHARE ROW EXCLUSIVE MODE`)
	if err != nil {
		return executionFailure(ctx, nil)
	}
	var active bool
	err = tx.QueryRowContext(ctx, `SELECT ended_at IS NULL FROM momentum.execution_owner_sessions WHERE session_id=$1 AND environment=$2 AND account_id=$3 AND strategy_id=$4 FOR SHARE`, o.id.SessionID, s.Environment, s.AccountID, s.StrategyID).Scan(&active)
	if err != nil || !active {
		return errors.Join(ErrOwnerLost, ctx.Err())
	}
	current, err := readTestnetAccountFacts(ctx, tx, s, p.Facts.Binding.RunID, p.Limits)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, p.Facts) {
		return ErrTestnetRepairsStale
	}

	return nil
}

// verifyRecoveryAttempt проверяет последнее поколение журнала попыток заданного намерения.
func verifyRecoveryAttempt(ctx context.Context, tx *sql.Tx, s ControlScope, link string, want int64) error {
	var count, latest int64
	err := tx.QueryRowContext(ctx, `SELECT count(*),coalesce(max(attempt_no),0) FROM momentum.testnet_send_attempts WHERE environment=$1 AND account_id=$2 AND order_link_id=$3`, s.Environment, s.AccountID, link).Scan(&count, &latest)
	if err != nil {
		return executionFailure(ctx, nil)
	}
	if want <= 0 || count != want || latest != want {
		return ErrTestnetRepairsStale
	}

	return nil
}
