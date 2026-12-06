package storage

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"time"

	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
)

// ErrTestnetRepairsStale означает, что подтверждение уже не соответствует журналу.
var ErrTestnetRepairsStale = errors.New("testnet startup repair proof is stale")

// ErrTestnetRepairsUnknown означает, что итог COMMIT требует нового чтения фактов и биржи.
var ErrTestnetRepairsUnknown = errors.New("testnet startup repair commit unconfirmed")

// TestnetRepairProof содержит проверенный журнал счёта и номера последних сверенных попыток.
type TestnetRepairProof struct {
	Facts             TestnetAccountFacts
	Limits            TestnetFactsLimits
	LastAttempts      map[string]int64
	Cash              []execution.LedgerEntry // Cash — подтверждённые независимым источником проводки; nil означает отсутствие данных.
	CashFrom, CashEnd time.Time               // границы покрытия (CashFrom, CashEnd)
}

// ApplyTestnetStartupRepairs атомарно записывает подтверждённые действия; владелец остаётся заблокирован.
func ApplyTestnetStartupRepairs(ctx context.Context, db *sql.DB, o *ExecutionOwner, p TestnetRepairProof, repairs []execution.Repair) error {
	return applyTestnetStartupRepairs(ctx, db, o, p, repairs, (*sql.Tx).Commit)
}

// applyTestnetStartupRepairs принимает границу COMMIT для воспроизведения потери ответа PostgreSQL.
func applyTestnetStartupRepairs(ctx context.Context, db *sql.DB, o *ExecutionOwner, p TestnetRepairProof, repairs []execution.Repair, commit func(*sql.Tx) error) error {
	s := p.Facts.Binding.Scope
	if ctx == nil || db == nil || o == nil || s.Environment != "testnet" || p.Limits.MaxFills <= 0 || p.Limits.MaxIntents <= 0 || (len(repairs) == 0 && p.Cash == nil) {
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
	if p.Cash != nil {
		if err := verifyCashProof(p); err != nil {
			return err
		}
		if err := verifyPersistedStartupCash(ctx, tx, s, p, false); err != nil {
			return err
		}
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
	for _, e := range p.Cash {
		if err := recordStartupCashTx(ctx, tx, s, e); err != nil {
			return err
		}
	}
	if p.Cash != nil {
		if err := verifyPersistedStartupCash(ctx, tx, s, p, true); err != nil {
			return err
		}
	}
	if err := commit(tx); err != nil {
		return errors.Join(ErrTestnetRepairsUnknown, ctx.Err())
	}
	return nil
}

// verifyCashProof проверяет интервал покрытия и уникальность денежных событий.
func verifyCashProof(p TestnetRepairProof) error {
	if p.CashFrom.IsZero() || p.CashEnd.IsZero() || !p.CashEnd.After(p.CashFrom) {
		return ErrTestnetRepairsStale
	}
	seen := map[string]execution.LedgerEntry{}
	for _, e := range p.Cash {
		key := string(e.Kind) + "\x00" + e.SourceID
		if e.OccurredAt.IsZero() || !e.OccurredAt.After(p.CashFrom) || !e.OccurredAt.Before(p.CashEnd) {
			return ErrTestnetRepairsStale
		}
		if old, ok := seen[key]; ok && (old.Symbol != e.Symbol || !old.OccurredAt.Equal(e.OccurredAt) || !equalStartupCashAmount(old.AmountUSDT, e.AmountUSDT)) {
			return ErrExecutionConflict
		}
		seen[key] = e
	}
	return nil
}

// verifyPersistedStartupCash сравнивает сохранённый интервал с доказанным набором проводок.
func verifyPersistedStartupCash(ctx context.Context, tx *sql.Tx, s ControlScope, p TestnetRepairProof, exact bool) error {
	want := map[string]execution.LedgerEntry{}
	for _, e := range p.Cash {
		want[string(e.Kind)+"\x00"+e.SourceID] = e
	}
	rows, err := tx.QueryContext(ctx, `SELECT kind,source_id,symbol,amount_usdt::text,occurred_at FROM momentum.ledger_entries
 WHERE environment=$1 AND account_id=$2 AND kind IN ('FUNDING','TRANSFER') AND occurred_at>$3 AND occurred_at<$4
 ORDER BY kind,source_id`, s.Environment, s.AccountID, p.CashFrom.UTC(), p.CashEnd.UTC())
	if err != nil {
		return executionFailure(ctx, nil)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var kind, source, amount string
		var symbol sql.NullString
		var at time.Time
		if err := rows.Scan(&kind, &source, &symbol, &amount, &at); err != nil {
			return executionFailure(ctx, nil)
		}
		key := kind + "\x00" + source
		e, ok := want[key]
		if !ok {
			return ErrTestnetRepairsStale
		}
		d, parseErr := model.ParseAmount(amount)
		if parseErr != nil || seen[key] || symbol.String != e.Symbol || !at.Equal(e.OccurredAt) || !equalStartupCashAmount(d, e.AmountUSDT) {
			return ErrExecutionConflict
		}
		seen[key] = true
	}
	if err := rows.Err(); err != nil {
		return executionFailure(ctx, nil)
	}
	if exact && len(seen) != len(want) {
		return ErrTestnetRepairsStale
	}
	return nil
}

// equalStartupCashAmount сравнивает точные денежные суммы.
func equalStartupCashAmount(a, b model.Decimal) bool {
	n, err := a.Cmp(b)
	return err == nil && n == 0
}

// recordStartupCashTx атомарно импортирует проверенную проводку в область владельца.
func recordStartupCashTx(ctx context.Context, tx *sql.Tx, s ControlScope, e execution.LedgerEntry) error {
	amount, err := e.AmountUSDT.WireDecimal()
	if err != nil || e.SourceID == "" || strings.TrimSpace(e.SourceID) != e.SourceID || e.OccurredAt.IsZero() ||
		(e.Kind != execution.LedgerFunding && e.Kind != execution.LedgerTransfer) ||
		(e.Kind == execution.LedgerFunding) != (e.Symbol != "") || strings.TrimSpace(e.Symbol) != e.Symbol {
		return ErrExecutionArgument
	}
	var symbol any
	if e.Symbol != "" {
		symbol = e.Symbol
	}
	at := e.OccurredAt.UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `INSERT INTO momentum.ledger_entries(environment,account_id,kind,source_id,symbol,amount_usdt,occurred_at)
 VALUES ($1,$2,$3,$4,$5,$6::numeric,$7::timestamptz) ON CONFLICT DO NOTHING`,
		s.Environment, s.AccountID, string(e.Kind), e.SourceID, symbol, amount, at)
	if err != nil {
		return executionFailure(ctx, ErrExecutionArgument)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	var same bool
	err = tx.QueryRowContext(ctx, `SELECT symbol IS NOT DISTINCT FROM $5 AND amount_usdt=$6::numeric AND occurred_at=$7::timestamptz
 FROM momentum.ledger_entries WHERE environment=$1 AND account_id=$2 AND kind=$3 AND source_id=$4`,
		s.Environment, s.AccountID, string(e.Kind), e.SourceID, symbol, amount, at).Scan(&same)
	if err != nil || !same {
		return executionFailure(ctx, ErrExecutionConflict)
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
