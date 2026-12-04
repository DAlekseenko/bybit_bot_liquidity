package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ErrTestnetPlanPermit обозначает неподтверждённый или уже утративший силу допуск к указанному плану.
var ErrTestnetPlanPermit = errors.New("testnet plan dispatch not permitted")

// TestnetPlanApproval связывает отдельное операторское разрешение с точной областью и сроком исключительного конца.
type TestnetPlanApproval struct {
	Scope                       ControlScope
	RunID, PlanHash, ConfigHash string
	ControlRevision             uint64
	Until                       time.Time
}

// testnetPlanStamp хранится под mutex владельца после полностью завершённой сверки.
type testnetPlanStamp struct {
	runID, planHash, configHash string
	control                     ControlState
	observedAt                  time.Time
	maxAge                      time.Duration
}

// accepts требует срок действия операторского разрешения, свежую сверку и совпадение её неизменяемых параметров.
func (s testnetPlanStamp) accepts(a TestnetPlanApproval, now time.Time) bool {
	return s.control.Mode == "ACTIVE" && s.control.Revision == a.ControlRevision && s.runID == a.RunID &&
		s.planHash == a.PlanHash && s.configHash == a.ConfigHash && s.maxAge > 0 && !s.observedAt.IsZero() &&
		!s.observedAt.After(now) && now.Sub(s.observedAt) <= s.maxAge && now.Before(a.Until)
}

// TestnetPlanPermit проверяет то же владение и ту же завершённую сверку перед каждой попыткой отправки.
type TestnetPlanPermit struct {
	session  *TestnetRecoverySession
	approval TestnetPlanApproval
}

// NewTestnetPlanPermit привязывает разрешение к конкретному успешно проверенному поколению startup.
func NewTestnetPlanPermit(ctx context.Context, db *sql.DB, owner *ExecutionOwner, a TestnetPlanApproval) (*TestnetPlanPermit, error) {
	if ctx == nil || db == nil || owner == nil {
		return nil, ErrTestnetPlanPermit
	}
	owner.mu.Lock()
	session := owner.testnetStartup
	valid := db == owner.db && a.Scope.Environment == "testnet" && session != nil && session.scope == a.Scope && !owner.reconcile && !session.active && session.verified.accepts(a, time.Now().UTC())
	owner.mu.Unlock()
	if !valid {
		return nil, ErrTestnetPlanPermit
	}
	permit := &TestnetPlanPermit{session: session, approval: a}
	if err := permit.Permit(ctx); err != nil {
		return nil, err
	}
	return permit, nil
}

// Permit повторно проверяет актуальную ревизию на выделенном backend и срок сразу перед возвратом.
func (p *TestnetPlanPermit) Permit(ctx context.Context) error {
	if ctx == nil || p == nil || p.session == nil || p.session.owner == nil {
		return ErrTestnetPlanPermit
	}
	o := p.session.owner
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.testnetStartup != p.session || o.reconcile || p.session.active || !p.session.verified.accepts(p.approval, time.Now().UTC()) {
		return ErrTestnetPlanPermit
	}
	if err := o.checkLocked(ctx); err != nil {
		return errors.Join(ErrTestnetPlanPermit, err)
	}
	tx, err := o.conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return errors.Join(ErrTestnetPlanPermit, ctx.Err())
	}
	defer tx.Rollback()
	catalog := momentumMigrations()
	history, err := readMigrationHistory(ctx, tx)
	if err != nil || len(history) != len(catalog) || validateMigrationTable(ctx, tx) != nil || validateMigrationHistory(catalog, history) != nil {
		return errors.Join(ErrTestnetPlanPermit, ErrMigration, ctx.Err())
	}
	b, err := readTestnetRunBinding(ctx, tx, p.approval.Scope, p.approval.RunID)
	if err != nil {
		return errors.Join(ErrTestnetPlanPermit, err)
	}
	var finished bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM momentum.run_completions WHERE run_id=$1)`, b.RunID).Scan(&finished); err != nil || finished {
		return errors.Join(ErrTestnetPlanPermit, ctx.Err())
	}
	cfg := b.Config.Values().Testnet
	if cfg == nil || !cfg.TradingEnabled || b.ConfigHash != p.approval.ConfigHash || b.Plan.Plan.Hash() != p.approval.PlanHash || b.Control != p.session.verified.control {
		return ErrTestnetPlanPermit
	}
	if err = tx.Commit(); err != nil {
		return errors.Join(ErrTestnetPlanPermit, ctx.Err())
	}
	if err = o.checkLocked(ctx); err != nil {
		return errors.Join(ErrTestnetPlanPermit, err)
	}
	if !p.session.verified.accepts(p.approval, time.Now().UTC()) {
		return ErrTestnetPlanPermit
	}
	return nil
}
