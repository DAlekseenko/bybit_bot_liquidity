package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// TestnetRecoverySession удерживает одну проверку startup на собственном backend владельца.
type TestnetRecoverySession struct {
	owner    *ExecutionOwner
	scope    ControlScope
	active   bool
	verified testnetPlanStamp
}

// BeginTestnetRecovery блокирует Permit ещё до обращения к источникам startup.
func BeginTestnetRecovery(ctx context.Context, db *sql.DB, o *ExecutionOwner, s ControlScope) (*TestnetRecoverySession, error) {
	if ctx == nil || db == nil || o == nil || s.Environment != "testnet" {
		return nil, ErrOwnerArgument
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.db != db || s != (ControlScope{o.id.Environment, o.id.AccountID, o.id.StrategyID}) {
		return nil, ErrOwnerArgument
	}
	if o.testnetStartup != nil && o.testnetStartup.active {
		return nil, ErrOwnerBusy
	}
	o.reconcile = true
	session := &TestnetRecoverySession{owner: o, scope: s}
	o.testnetStartup = session
	if err := o.checkLocked(ctx); err != nil {
		return nil, errors.Join(err, ctx.Err())
	}
	session.active = true
	return session, nil
}

// Close завершает попытку проверки и сохраняет действующий запрет до следующей успешной сверки.
func (s *TestnetRecoverySession) Close() {
	o := s.owner
	o.mu.Lock()
	defer o.mu.Unlock()
	s.active = false
}

// Complete снимает только блокировку восстановления после проверки повторного снимка на своём backend.
func (s *TestnetRecoverySession) Complete(ctx context.Context, p TestnetRepairProof, observedAt time.Time) error {
	if s == nil || s.owner == nil || ctx == nil || observedAt.IsZero() || p.Facts.Binding.Scope != s.scope || p.Limits.MaxIntents <= 0 || p.Limits.MaxFills <= 0 {
		return ErrOwnerArgument
	}
	o := s.owner
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.testnetStartup != s || !s.active || !o.reconcile {
		return ErrTestnetRepairsStale
	}
	if err := o.checkLocked(ctx); err != nil {
		return err
	}
	cfg := p.Facts.Binding.Config.Values().Testnet
	if cfg == nil || !cfg.TradingEnabled || p.Facts.Binding.Control.Mode != "ACTIVE" {
		return ErrOwnerReconciliationRequired
	}
	tx, err := o.conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return executionFailure(ctx, nil)
	}
	defer tx.Rollback()
	if err := verifyTestnetRecoveryFacts(ctx, tx, o, p); err != nil {
		return err
	}
	for _, it := range p.Facts.Intents {
		switch it.State {
		case "FILLED", "CANCELLED", "REJECTED", "PENDING":
			continue
		}
		if err := verifyRecoveryAttempt(ctx, tx, s.scope, it.OrderLinkID, p.LastAttempts[it.OrderLinkID]); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return errors.Join(ErrTestnetRepairsUnknown, ctx.Err())
	}
	if err := o.checkLocked(ctx); err != nil {
		return err
	}
	now := time.Now().UTC()
	if observedAt.After(now) || now.Sub(observedAt) > cfg.MaxDataAge {
		return ErrTestnetRepairsStale
	}
	s.verified = testnetPlanStamp{runID: p.Facts.Binding.RunID, planHash: p.Facts.Binding.Plan.Plan.Hash(), configHash: p.Facts.Binding.ConfigHash, control: p.Facts.Binding.Control, observedAt: observedAt, maxAge: cfg.MaxDataAge}
	s.active = false
	o.reconcile = false
	return nil
}
