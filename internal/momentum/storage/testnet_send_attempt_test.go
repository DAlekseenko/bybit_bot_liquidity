package storage

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"testing"
	"time"
)

// expectAttemptHistory сверяет точные границы и состояние намерения из fixture.
func expectAttemptHistory(t *testing.T, db *sql.DB, state string, want ...TestnetSendAttempt) {
	t.Helper()
	got, err := ReadTestnetSendAttempts(context.Background(), db, "testnet", "acc", "link-1")
	if err != nil || got == nil || len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
		t.Fatalf("history %v want %v err %v", got, want, err)
	}
	migrationValue(t, db, "SELECT state FROM momentum.order_intents WHERE intent_id='i1'", state)
}

// TestTestnetSendAttemptMigration сохраняет каталог 1–15 и старую заявку без искусственной попытки.
func TestTestnetSendAttemptMigration(t *testing.T) {
	ctx := context.Background()
	db := openTestPostgres(t)
	migrationResult(t, migrateMomentumPostgres(ctx, db, momentumMigrations()[:15]), nil)
	planSchemaRuns(t, db)
	marketStatement(t, db, `INSERT INTO momentum.plan_revisions(run_id,revision,plan_hash,previous_hash,payload,payload_sha256)
 VALUES ('run',1,sha256('one'::bytea),NULL,'p'::bytea,sha256('p'::bytea))`, true)
	marketStatement(t, db, intentInsert+"('i1','testnet','acc','link-1',"+planRef+",'BTCUSDT','BUY',false,0.01)", true)
	migrationResult(t, SetOrderIntentState(ctx, db, "testnet", "acc", "link-1", "UNKNOWN"), nil)
	before := migrationState(t, db)
	migrationResult(t, MigrateMomentumPostgres(ctx, db), nil)
	migrationValue(t, db, `SELECT json_agg(r ORDER BY version)::text FROM (SELECT version,encode(checksum,'hex') AS checksum,applied_at
 FROM momentum.schema_migrations WHERE version<=15) r`, before)
	migrationValue(t, db, "SELECT count(*) FROM momentum.schema_migrations WHERE version=16", "1")
	for _, previous := range []int64{0, 1} {
		_, err := BeginTestnetSendAttempt(ctx, db, "testnet", "acc", "link-1", previous)
		requireExecutionErr(t, err, ErrExecutionConflict)
	}
	expectAttemptHistory(t, db, "UNKNOWN")
}

// TestTestnetSendAttemptCAS проверяет конкурентные отправки, CAS после UNKNOWN и неизменность после fill.
func TestTestnetSendAttemptCAS(t *testing.T) {
	db := executionLedgerDatabase(t)
	ctx := context.Background()
	begin := func(previous int64) (TestnetSendAttempt, error) {
		return BeginTestnetSendAttempt(ctx, db, "testnet", "acc", "link-1", previous)
	}
	type outcome struct {
		attempt TestnetSendAttempt
		err     error
	}
	barrier := make(chan struct{})
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			<-barrier
			a, err := begin(0)
			results <- outcome{a, err}
		}()
	}
	close(barrier)
	first, other := <-results, <-results
	if first.err != nil {
		first, other = other, first
	}
	if first.err != nil || first.attempt.Number != 1 || first.attempt.StartedAt.IsZero() || first.attempt.StartedAt.Location() != time.UTC || first.attempt.StartedAt.Nanosecond()%1000 != 0 {
		t.Fatalf("first: %+v", first)
	}
	requireExecutionErr(t, other.err, ErrExecutionConflict)
	expectAttemptHistory(t, db, "SENT", first.attempt)
	_, err := MarkOrderIntentUnknown(ctx, db, "testnet", "acc", "link-1")
	migrationResult(t, err, nil)
	second, err := begin(1)
	if err != nil || second.Number != 2 {
		t.Fatalf("retry: %+v %v", second, err)
	}
	_, err = MarkOrderIntentUnknown(ctx, db, "testnet", "acc", "link-1")
	migrationResult(t, err, nil)
	_, err = begin(1)
	requireExecutionErr(t, err, ErrExecutionConflict)
	expectAttemptHistory(t, db, "UNKNOWN", first.attempt, second)
	_, err = AcknowledgeOrderIntent(ctx, db, "testnet", "acc", "link-1")
	migrationResult(t, err, nil)
	_, err = begin(2)
	requireExecutionErr(t, err, ErrExecutionConflict)
	expectAttemptHistory(t, db, "ACKNOWLEDGED", first.attempt, second)
	for i, state := range []string{"PARTIALLY_FILLED", "FILLED"} {
		_, err := RecordFill(ctx, db, "testnet", "acc", "link-1", testFill(t, state, []string{"0.004", "0.006"}[i]))
		migrationResult(t, err, nil)
		_, err = begin(2)
		requireExecutionErr(t, err, ErrExecutionConflict)
		expectAttemptHistory(t, db, state, first.attempt, second)
	}
	for _, operation := range []string{"UPDATE momentum.testnet_send_attempts SET started_at=now()", "DELETE FROM momentum.testnet_send_attempts", "TRUNCATE momentum.testnet_send_attempts"} {
		runSchemaSQLState(t, db, "55000", operation)
	}
}

// TestTestnetSendAttemptRollback проверяет отказ от отправки при ошибке COMMIT, изоляцию и ошибки чтения.
func TestTestnetSendAttemptRollback(t *testing.T) {
	db := executionLedgerDatabase(t)
	ctx := context.Background()
	marketStatement(t, db, `CREATE CONSTRAINT TRIGGER reject_attempt AFTER INSERT ON momentum.testnet_send_attempts
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION momentum.reject_rebalance_run_mutation()`, true)
	a, err := BeginTestnetSendAttempt(ctx, db, "testnet", "acc", "link-1", 0)
	requireExecutionErr(t, err, ErrTestnetSendAttemptCommitUnknown)
	if a != (TestnetSendAttempt{}) {
		t.Fatalf("unconfirmed attempt %+v", a)
	}
	expectAttemptHistory(t, db, "PENDING")
	for _, tc := range []struct {
		env, account string
		want         error
	}{{"mainnet", "acc", ErrExecutionArgument}, {"testnet", "other", ErrExecutionAbsent}} {
		_, err := BeginTestnetSendAttempt(ctx, db, tc.env, tc.account, "link-1", 0)
		requireExecutionErr(t, err, tc.want)
		history, err := ReadTestnetSendAttempts(ctx, db, tc.env, tc.account, "link-1")
		requireExecutionErr(t, err, tc.want)
		if history != nil {
			t.Fatal("unexpected history on error")
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	h, err := ReadTestnetSendAttempts(cancelled, db, "testnet", "acc", "link-1")
	if !errors.Is(err, context.Canceled) || h != nil {
		t.Fatalf("cancelled read: %v %v", h, err)
	}
}
