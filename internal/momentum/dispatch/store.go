package dispatch

import (
	"context"
	"database/sql"

	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// DBStore реализует Store через функции storage для одной пары environment/account.
type DBStore struct {
	DB                     *sql.DB
	Environment, AccountID string
}

// RecordIntent сохраняет намерение в PENDING через storage.RecordOrderIntent.
func (s DBStore) RecordIntent(ctx context.Context, in execution.OrderIntent) error {
	if s.Environment != "testnet" || in.Environment != s.Environment || in.AccountID != s.AccountID {
		return storage.ErrExecutionArgument
	}
	return storage.RecordOrderIntent(ctx, s.DB, storage.OrderIntent{IntentID: in.IntentID, Environment: in.Environment,
		AccountID: in.AccountID, OrderLinkID: in.OrderLinkID, RunID: in.RunID, PlanRevision: in.PlanRevision,
		PlanHash: in.PlanHash, Symbol: in.Symbol, Side: in.Side, ReduceOnly: in.ReduceOnly, Quantity: in.Quantity})
}

// BeginAttempt фиксирует время отправки для заданного Testnet-счёта.
func (s DBStore) BeginAttempt(ctx context.Context, link string, previous int64) (storage.TestnetSendAttempt, error) {
	return storage.BeginTestnetSendAttempt(ctx, s.DB, s.Environment, s.AccountID, link, previous)
}

// ReadAttempts сверяет scope и неизменяемые поля существующего намерения.
func (s DBStore) ReadAttempts(ctx context.Context, intent execution.OrderIntent) ([]storage.TestnetSendAttempt, error) {
	if s.Environment != "testnet" || intent.Environment != s.Environment || intent.AccountID != s.AccountID {
		return nil, storage.ErrExecutionArgument
	}
	attempts, err := storage.ReadTestnetSendAttempts(ctx, s.DB, s.Environment, s.AccountID, intent.OrderLinkID)
	if err != nil || len(attempts) == 0 {
		return attempts, err
	}
	// FK существующей попытки удерживает intent. RecordIntent проверяет точное совпадение.
	if err := s.RecordIntent(ctx, intent); err != nil {
		return nil, err
	}
	return attempts, nil
}

// MarkState сохраняет состояние через storage.SetOrderIntentState.
func (s DBStore) MarkState(ctx context.Context, orderLinkID string, state execution.OrderState) error {
	return storage.SetOrderIntentState(ctx, s.DB, s.Environment, s.AccountID, orderLinkID, string(state))
}

// Acknowledge делегирует storage.AcknowledgeOrderIntent.
func (s DBStore) Acknowledge(ctx context.Context, orderLinkID string) error {
	_, err := storage.AcknowledgeOrderIntent(ctx, s.DB, s.Environment, s.AccountID, orderLinkID)
	return err
}

// MarkUnknown делегирует storage.MarkOrderIntentUnknown.
func (s DBStore) MarkUnknown(ctx context.Context, orderLinkID string) error {
	_, err := storage.MarkOrderIntentUnknown(ctx, s.DB, s.Environment, s.AccountID, orderLinkID)
	return err
}
