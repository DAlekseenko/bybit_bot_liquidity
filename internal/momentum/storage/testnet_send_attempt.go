package storage

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"
)

const testnetSendAttemptSchema = `CREATE TABLE momentum.testnet_send_attempts (
 environment TEXT COLLATE "C" NOT NULL CHECK (environment='testnet'),
 account_id TEXT COLLATE "C" NOT NULL,
 order_link_id TEXT COLLATE "C" NOT NULL,
 attempt_no BIGINT NOT NULL CHECK (attempt_no>0),
 started_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp() CHECK (isfinite(started_at)),
 PRIMARY KEY(environment,account_id,order_link_id,attempt_no),
 FOREIGN KEY(environment,account_id,order_link_id) REFERENCES momentum.order_intents(environment,account_id,order_link_id)
);
CREATE TRIGGER testnet_send_attempt_immutable BEFORE UPDATE OR DELETE ON momentum.testnet_send_attempts
 FOR EACH ROW EXECUTE FUNCTION momentum.reject_rebalance_run_mutation();
CREATE TRIGGER testnet_send_attempt_no_truncate BEFORE TRUNCATE ON momentum.testnet_send_attempts
 FOR EACH STATEMENT EXECUTE FUNCTION momentum.reject_rebalance_run_mutation();`

// ErrTestnetSendAttemptCommitUnknown означает, что COMMIT не подтверждён и отправка запрещена.
var ErrTestnetSendAttemptCommitUnknown = errors.New("testnet send attempt commit unconfirmed")

// TestnetSendAttempt хранит номер попытки и нижнюю границу поиска биржевой истории в UTC.
type TestnetSendAttempt struct {
	Number    int64
	StartedAt time.Time
}

// BeginTestnetSendAttempt фиксирует SENT и границу до обращения к транспорту.
// Ноль начинает первую попытку из PENDING. Для UNKNOWN вызывающий обязан подтвердить
// отсутствие на бирже для expectedPrevious. Только успешный COMMIT разрешает отправку.
func BeginTestnetSendAttempt(ctx context.Context, db *sql.DB, environment, accountID, orderLinkID string, expectedPrevious int64) (TestnetSendAttempt, error) {
	var zero TestnetSendAttempt
	if ctx == nil || db == nil || environment != "testnet" || !nonBlank(accountID, orderLinkID) || expectedPrevious < 0 || expectedPrevious == math.MaxInt64 {
		return zero, executionFailure(ctx, ErrExecutionArgument)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return zero, executionFailure(ctx, nil)
	}
	defer tx.Rollback()
	var state string
	err = tx.QueryRowContext(ctx, `SELECT state FROM momentum.order_intents
 WHERE environment=$1 AND account_id=$2 AND order_link_id=$3 FOR UPDATE`, environment, accountID, orderLinkID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return zero, executionFailure(ctx, ErrExecutionAbsent)
	}
	if err != nil {
		return zero, executionFailure(ctx, nil)
	}
	if expectedPrevious == 0 && state != "PENDING" || expectedPrevious > 0 && state != "UNKNOWN" {
		return zero, executionFailure(ctx, ErrExecutionConflict)
	}
	// Отдельный запрос после блокировки видит последнюю завершённую попытку.
	var attempt TestnetSendAttempt
	err = tx.QueryRowContext(ctx, `INSERT INTO momentum.testnet_send_attempts(environment,account_id,order_link_id,attempt_no)
 SELECT $1,$2,$3,$4::bigint+1 WHERE $4::bigint=(SELECT coalesce(max(attempt_no),0)
 FROM momentum.testnet_send_attempts WHERE environment=$1 AND account_id=$2 AND order_link_id=$3)
 RETURNING attempt_no,started_at`, environment, accountID, orderLinkID, expectedPrevious).Scan(&attempt.Number, &attempt.StartedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return zero, executionFailure(ctx, ErrExecutionConflict)
	}
	if err != nil {
		return zero, executionFailure(ctx, nil)
	}
	result, err := tx.ExecContext(ctx, `UPDATE momentum.order_intents SET state='SENT',updated_at=clock_timestamp()
 WHERE environment=$1 AND account_id=$2 AND order_link_id=$3`, environment, accountID, orderLinkID)
	if err != nil {
		return zero, executionFailure(ctx, nil)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return zero, executionFailure(ctx, nil)
	}
	if err := tx.Commit(); err != nil {
		return zero, executionFailure(ctx, ErrTestnetSendAttemptCommitUnknown)
	}
	attempt.StartedAt = attempt.StartedAt.UTC()
	return attempt, nil
}

// ReadTestnetSendAttempts читает попытки в порядке номера. Известное намерение без
// истории даёт пустой срез, отсутствующее намерение — ErrExecutionAbsent.
func ReadTestnetSendAttempts(ctx context.Context, db *sql.DB, environment, accountID, orderLinkID string) ([]TestnetSendAttempt, error) {
	if ctx == nil || db == nil || environment != "testnet" || !nonBlank(accountID, orderLinkID) {
		return nil, executionFailure(ctx, ErrExecutionArgument)
	}
	rows, err := db.QueryContext(ctx, `SELECT a.attempt_no,a.started_at FROM momentum.order_intents i
 LEFT JOIN momentum.testnet_send_attempts a USING(environment,account_id,order_link_id)
 WHERE i.environment=$1 AND i.account_id=$2 AND i.order_link_id=$3 ORDER BY a.attempt_no`, environment, accountID, orderLinkID)
	if err != nil {
		return nil, executionFailure(ctx, nil)
	}
	defer rows.Close()
	var attempts []TestnetSendAttempt
	for rows.Next() {
		var number sql.NullInt64
		var startedAt sql.NullTime
		if err := rows.Scan(&number, &startedAt); err != nil {
			return nil, executionFailure(ctx, nil)
		}
		if !number.Valid {
			attempts = []TestnetSendAttempt{}
			continue
		}
		attempts = append(attempts, TestnetSendAttempt{Number: number.Int64, StartedAt: startedAt.Time.UTC()})
	}
	if err := rows.Err(); err != nil {
		return nil, executionFailure(ctx, nil)
	}
	if attempts == nil {
		return nil, executionFailure(ctx, ErrExecutionAbsent)
	}
	return attempts, nil
}
