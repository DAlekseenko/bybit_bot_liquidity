package storage

import (
	"context"
	"database/sql"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/paperwire"
)

// readFills сверяет биржевые идентификаторы и обе проводки независимо от суммы комиссии.
func (f *TestnetAccountFacts) readFills(ctx context.Context, tx *sql.Tx, scope ControlScope, limit int, links map[string]int) error {
	const query = `WITH postings AS (SELECT * FROM momentum.ledger_entries WHERE environment=$1 AND account_id=$2 AND kind IN ('FILL','FEE'))
 SELECT f.order_link_id,f.execution_id,f.symbol,f.side,f.executed_at,
 trim_scale(f.quantity)::text,trim_scale(f.execution_price)::text,trim_scale(f.fee_usdt)::text,
 coalesce(trim_scale(cash.amount_usdt)::text,''),coalesce(trim_scale(fee.amount_usdt)::text,''),f.quantity>0 AND f.execution_price>0
 FROM (SELECT * FROM momentum.fills WHERE environment=$1 AND account_id=$2) f
 FULL JOIN (SELECT * FROM postings WHERE kind='FILL') cash ON (cash.environment,cash.account_id,cash.source_id,cash.execution_id,cash.symbol,cash.occurred_at)
 =(f.environment,f.account_id,f.execution_id,f.execution_id,f.symbol,f.executed_at)
 FULL JOIN (SELECT * FROM postings WHERE kind='FEE') fee ON (fee.environment,fee.account_id,fee.source_id,fee.execution_id,fee.symbol,fee.occurred_at)
 =(f.environment,f.account_id,f.execution_id,f.execution_id,f.symbol,f.executed_at)
 ORDER BY f.executed_at NULLS FIRST,f.execution_id LIMIT $3`
	return queryFacts(ctx, tx, query, []any{scope.Environment, scope.AccountID}, limit, func(rows *sql.Rows) error {
		var fill TestnetFillFact
		var quantity, price, fee, cashPosting, feePosting string
		var positive bool
		err := rows.Scan(&fill.OrderLinkID, &fill.ExecutionID, &fill.Symbol, &fill.Side, &fill.ExecutedAt,
			&quantity, &price, &fee, &cashPosting, &feePosting, &positive)
		index, ok := links[fill.OrderLinkID]
		if err != nil || !ok || !positive || fill.ExecutedAt.IsZero() {
			return ErrExecutionConflict
		}
		it := &f.Intents[index]
		if fill.Symbol != it.Symbol || fill.Side != it.Side {
			return ErrExecutionConflict
		}
		fill.ExecutedAt = fill.ExecutedAt.UTC()
		var quantityErr, priceErr, feeErr error
		fill.Quantity, quantityErr = paperwire.ParseRecordedAmount(quantity)
		fill.ExecutionPrice, priceErr = paperwire.ParseRecordedAmount(price)
		fill.FeeUSDT, feeErr = paperwire.ParseRecordedAmount(fee)
		if quantityErr != nil || priceErr != nil || feeErr != nil {
			return ErrExecutionConflict
		}
		cash, err := fill.Quantity.Mul(fill.ExecutionPrice)
		if err != nil {
			return ErrExecutionConflict
		}
		change := fill.Quantity
		if fill.Side == model.FillSell {
			change, err = model.Zero().Sub(change)
		} else {
			cash, err = model.Zero().Sub(cash)
		}
		expense, feeErr := model.Zero().Sub(fill.FeeUSDT)
		if err != nil || feeErr != nil || !paperAmountEqual(cashPosting, cash) || !paperAmountEqual(feePosting, expense) {
			return ErrExecutionConflict
		}
		it.FilledQuantity, err = it.FilledQuantity.Add(fill.Quantity)
		if err != nil {
			return ErrExecutionConflict
		}
		net, exists := f.NetFilledQty[fill.Symbol]
		if !exists {
			net = model.Zero()
		}
		f.NetFilledQty[fill.Symbol], err = net.Add(change)
		if err != nil {
			return ErrExecutionConflict
		}
		f.Fills = append(f.Fills, fill)
		return nil
	})
}
