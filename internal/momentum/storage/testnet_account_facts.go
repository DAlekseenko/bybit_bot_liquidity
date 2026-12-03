package storage

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/paperwire"
)

// ErrTestnetFactsLimit означает, что факты счёта превысили заданный предел.
var ErrTestnetFactsLimit = errors.New("testnet account facts limit exceeded")

// TestnetFactsLimits задаёт положительные пределы полного набора фактов.
type TestnetFactsLimits struct{ MaxIntents, MaxFills int }

// TestnetIntentFact хранит исходное намерение, его состояние и сумму подтверждённых исполнений.
type TestnetIntentFact struct {
	OrderIntent
	State          string
	CreatedAt      time.Time
	FilledQuantity model.Decimal
}

// TestnetFillFact привязывает подтверждённую операцию к ссылке заявки на счёте.
type TestnetFillFact struct {
	OrderLinkID string
	model.ConfirmedFill
}

// TestnetAccountFacts содержит историю счёта. NetFilledQty — изменение количества от подтверждённых fills.
type TestnetAccountFacts struct {
	Binding      TestnetRunBinding
	Intents      []TestnetIntentFact
	Fills        []TestnetFillFact
	NetFilledQty map[string]model.Decimal
}

// ReadTestnetAccountFacts читает историю всех запусков и текущий план в одном снимке PostgreSQL.
func ReadTestnetAccountFacts(ctx context.Context, db *sql.DB, scope ControlScope, runID string, limits TestnetFactsLimits) (TestnetAccountFacts, error) {
	if ctx == nil || db == nil || scope.Environment != "testnet" || !validRebalanceRunID(scope.AccountID) ||
		!validRebalanceRunID(scope.StrategyID) || !validRebalanceRunID(runID) || limits.MaxIntents <= 0 || limits.MaxFills <= 0 {
		return TestnetAccountFacts{}, executionFailure(ctx, ErrExecutionArgument)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return TestnetAccountFacts{}, executionFailure(ctx, nil)
	}
	defer tx.Rollback()
	facts, err := readTestnetAccountFacts(ctx, tx, scope, runID, limits)
	if err != nil {
		return TestnetAccountFacts{}, err
	}
	if err := tx.Commit(); err != nil {
		return TestnetAccountFacts{}, executionFailure(ctx, nil)
	}
	return facts, nil
}

// readTestnetAccountFacts проверяет связи каждого факта до возврата результата.
func readTestnetAccountFacts(ctx context.Context, tx *sql.Tx, scope ControlScope, runID string, limits TestnetFactsLimits) (TestnetAccountFacts, error) {
	binding, err := readTestnetRunBinding(ctx, tx, scope, runID)
	if err != nil {
		return TestnetAccountFacts{}, err
	}
	f := TestnetAccountFacts{Binding: binding, NetFilledQty: make(map[string]model.Decimal)}
	if err = f.readIntents(ctx, tx, scope, limits.MaxIntents); err != nil {
		return TestnetAccountFacts{}, err
	}
	links := make(map[string]int, len(f.Intents))
	for n, it := range f.Intents {
		links[it.OrderLinkID] = n
		// Записи отсортированы по запуску и ревизии. План каждой группы проверяется один раз.
		if n > 0 && it.RunID == f.Intents[n-1].RunID && it.PlanRevision == f.Intents[n-1].PlanRevision && it.PlanHash == f.Intents[n-1].PlanHash {
			continue
		}
		plan, err := readPlanRevision(ctx, tx, it.RunID, it.PlanRevision)
		if err != nil {
			return TestnetAccountFacts{}, err
		}
		if plan.Plan.Hash() != it.PlanHash || plan.Plan.Snapshot().Environment() != scope.Environment ||
			plan.Plan.Snapshot().AccountID() != scope.AccountID || plan.Plan.Metadata().StrategyID != scope.StrategyID {
			return TestnetAccountFacts{}, executionFailure(ctx, ErrExecutionConflict)
		}
	}
	if err = f.readFills(ctx, tx, scope, limits.MaxFills, links); err != nil {
		return TestnetAccountFacts{}, err
	}
	for _, it := range f.Intents {
		if !it.consistentQuantity() {
			return TestnetAccountFacts{}, executionFailure(ctx, ErrExecutionConflict)
		}
	}
	return f, nil
}

// queryFacts перечисляет ограниченный результат и закрывает курсор перед следующим запросом транзакции.
func queryFacts(ctx context.Context, tx *sql.Tx, query string, args []any, limit int, scan func(*sql.Rows) error) error {
	bound := limit
	if limit < math.MaxInt {
		bound++
	}
	rows, err := tx.QueryContext(ctx, query, append(args, bound)...)
	if err != nil {
		return executionFailure(ctx, nil)
	}
	defer rows.Close()
	for n := 0; rows.Next(); n++ {
		if n == limit {
			return executionFailure(ctx, ErrTestnetFactsLimit)
		}
		if err := scan(rows); err != nil {
			return executionFailure(ctx, err)
		}
	}
	if rows.Err() != nil {
		return executionFailure(ctx, nil)
	}
	return nil
}

// readIntents включает ссылки в обе стороны, чтобы конфликт scope не исчез при выборке.
func (f *TestnetAccountFacts) readIntents(ctx context.Context, tx *sql.Tx, scope ControlScope, limit int) error {
	const query = `SELECT i.intent_id,i.environment,i.account_id,i.order_link_id,i.run_id,trunc(i.plan_revision)::text,
 encode(i.plan_hash,'hex'),i.symbol,i.side,i.reduce_only,trim_scale(i.quantity)::text,i.state,i.created_at,
 coalesce(i.quantity>0 AND i.side IN ('BUY','SELL') AND i.plan_revision=trunc(i.plan_revision)
 AND r.account_id=$2 AND r.strategy_id=$3 AND convert_from(c.payload,'UTF8')::jsonb#>>'{testnet,account_id}'=$2,false)
 FROM momentum.order_intents i LEFT JOIN momentum.rebalance_runs r USING(run_id)
 LEFT JOIN momentum.config_snapshots c ON c.config_hash=r.config_hash
 WHERE (i.environment=$1 AND i.account_id=$2) OR CASE WHEN r.account_id=$2 AND r.strategy_id=$3
 THEN convert_from(c.payload,'UTF8')::jsonb->>'mode'=$1 ELSE false END
 ORDER BY i.run_id,i.plan_revision,i.order_link_id LIMIT $4`
	return queryFacts(ctx, tx, query, []any{scope.Environment, scope.AccountID, scope.StrategyID}, limit, func(rows *sql.Rows) error {
		var it TestnetIntentFact
		var quantity string
		var valid bool
		err := rows.Scan(&it.IntentID, &it.Environment, &it.AccountID, &it.OrderLinkID, &it.RunID, &it.PlanRevision,
			&it.PlanHash, &it.Symbol, &it.Side, &it.ReduceOnly, &quantity, &it.State, &it.CreatedAt, &valid)
		if err != nil || !valid || it.AccountID != scope.AccountID || it.Environment != scope.Environment || it.CreatedAt.IsZero() {
			return ErrExecutionConflict
		}
		it.Quantity, err = paperwire.ParseRecordedAmount(quantity)
		if err != nil {
			return ErrExecutionConflict
		}
		it.FilledQuantity, it.CreatedAt = model.Zero(), it.CreatedAt.UTC()
		f.Intents = append(f.Intents, it)
		return nil
	})
}

// consistentQuantity проверяет полноту и допустимый частичный остаток по состоянию заявки.
func (it TestnetIntentFact) consistentQuantity() bool {
	cmp, err := it.FilledQuantity.Cmp(it.Quantity)
	zero, zerr := it.FilledQuantity.Cmp(model.Zero())
	if err != nil || zerr != nil || cmp > 0 {
		return false
	}
	switch it.State {
	case "FILLED":
		return cmp == 0
	case "PARTIALLY_FILLED":
		return zero > 0 && cmp < 0
	case "CANCELLED":
		return cmp < 0
	case "PENDING", "SENT", "ACKNOWLEDGED", "REJECTED", "UNKNOWN":
		return zero == 0
	}
	return false
}
