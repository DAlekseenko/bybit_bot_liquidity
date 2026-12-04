package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"bybit_bot_liquidity/internal/momentum/config"
)

// ErrHealth означает, что достоверный диагностический снимок получить не удалось.
var ErrHealth = errors.New("momentum health unavailable")

// HealthObservation содержит время последнего наблюдения и результат сравнения с его порогом.
type HealthObservation struct {
	At    *time.Time `json:"at_utc,omitempty"`
	State string     `json:"state"`
}

// MarkHealth показывает подтверждённое закрытие часа и более новые неподтверждённые данные.
type MarkHealth struct {
	Symbol          string            `json:"symbol"`
	Confirmed       HealthObservation `json:"confirmed_close"`
	FutureConfirmed bool              `json:"future_confirmed"`
	Unconfirmed     *time.Time        `json:"latest_unconfirmed_close_utc,omitempty"`
}

// HealthSnapshot содержит только наблюдения хранилища для выбранной области.
type HealthSnapshot struct {
	AsOf              time.Time         `json:"as_of_utc"`
	SchemaVersion     int               `json:"schema_version"`
	Mode              string            `json:"mode"`
	Account           string            `json:"account"`
	Strategy          string            `json:"strategy"`
	SourceEnvironment string            `json:"market_environment"`
	Dataset           string            `json:"dataset"`
	Control           string            `json:"control"`
	Revision          uint64            `json:"control_revision"`
	ConfigMatch       *bool             `json:"config_matches,omitempty"`
	Heartbeat         HealthObservation `json:"open_session_heartbeat"`
	Marks             []MarkHealth      `json:"hourly_marks"`
}

// HealthRequest задаёт профиль, источник рыночных данных и диагностические пороги.
type HealthRequest struct {
	Config                      config.Config
	Account, Dataset            string
	Now                         func() time.Time
	MaxHeartbeatAge, MaxMarkAge time.Duration
}

// healthObservation различает прошлое, будущее и отсутствие времени.
func healthObservation(ts sql.NullTime, now time.Time, limit time.Duration) HealthObservation {
	if !ts.Valid {
		return HealthObservation{State: "missing"}
	}
	stamp := ts.Time.UTC()
	state := "fresh"
	switch {
	case stamp.After(now):
		state = "future"
	case now.Sub(stamp) > limit:
		state = "stale"
	}
	return HealthObservation{At: &stamp, State: state}
}

// ReadHealth проверяет реальные миграции и читает контроль, heartbeat и mark в одном снимке.
func ReadHealth(ctx context.Context, db *sql.DB, req HealthRequest) (HealthSnapshot, error) {
	cfg := req.Config.Values()
	_, hash, err := req.Config.Snapshot()
	if ctx == nil || err != nil || !nonBlankOwner(req.Account, cfg.StrategyID) || req.Now == nil ||
		req.MaxHeartbeatAge <= 0 || req.MaxMarkAge <= 0 || cfg.DataSource.Environment != "testnet" ||
		(cfg.Mode != "paper" && (cfg.Mode != "testnet" || cfg.Testnet == nil || req.Account != cfg.Testnet.AccountID)) {
		return HealthSnapshot{}, ErrHealth
	}
	if err := datasetInput(ctx, db, cfg.DataSource.Environment, req.Dataset); err != nil {
		return HealthSnapshot{}, errors.Join(ErrHealth, ctx.Err())
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return HealthSnapshot{}, errors.Join(ErrHealth, ctx.Err())
	}
	defer tx.Rollback()
	catalog := momentumMigrations()
	history, err := readMigrationHistory(ctx, tx)
	if err != nil || len(history) != len(catalog) || validateMigrationHistory(catalog, history) != nil || validateMigrationTable(ctx, tx) != nil {
		return HealthSnapshot{}, errors.Join(ErrHealth, ctx.Err())
	}
	// Первый SELECT уже закрепил MVCC-снимок. После этого более свежий heartbeat в него не попадёт.
	asOf := req.Now().UTC()
	if asOf.IsZero() {
		return HealthSnapshot{}, ErrHealth
	}
	out := HealthSnapshot{AsOf: asOf, SchemaVersion: len(history), Mode: cfg.Mode, Account: req.Account,
		Strategy: cfg.StrategyID, SourceEnvironment: cfg.DataSource.Environment, Dataset: req.Dataset, Control: "missing"}
	var matches bool
	err = tx.QueryRowContext(ctx, `SELECT mode,revision,encode(config_hash,'hex')=$4 FROM momentum.control_revisions
 WHERE environment=$1 AND account_id=$2 AND strategy_id=$3 ORDER BY revision DESC LIMIT 1`, cfg.Mode, req.Account, cfg.StrategyID, hash).Scan(&out.Control, &out.Revision, &matches)
	if err == nil {
		out.ConfigMatch = &matches
	} else if !errors.Is(err, sql.ErrNoRows) {
		return HealthSnapshot{}, errors.Join(ErrHealth, ctx.Err())
	}
	var heartbeat sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT max(last_seen_at) FROM momentum.execution_owner_sessions
 WHERE environment=$1 AND account_id=$2 AND strategy_id=$3 AND ended_at IS NULL`, cfg.Mode, req.Account, cfg.StrategyID).Scan(&heartbeat)
	if err != nil {
		return HealthSnapshot{}, errors.Join(ErrHealth, ctx.Err())
	}
	out.Heartbeat = healthObservation(heartbeat, out.AsOf, req.MaxHeartbeatAge)
	for _, symbol := range cfg.Symbols {
		var closed, pending sql.NullTime
		mark := MarkHealth{Symbol: symbol}
		err = tx.QueryRowContext(ctx, `SELECT max(open_time) FILTER (WHERE confirmed AND open_time <= $4),
 coalesce(bool_or(confirmed AND open_time > $4),false),max(open_time) FILTER (WHERE NOT confirmed)
 FROM momentum.mark_prices WHERE environment=$1 AND dataset_id=$2 AND symbol=$3 AND interval_code='60'`,
			cfg.DataSource.Environment, req.Dataset, symbol, out.AsOf.Add(-time.Hour)).Scan(&closed, &mark.FutureConfirmed, &pending)
		if err != nil {
			return HealthSnapshot{}, errors.Join(ErrHealth, ctx.Err())
		}
		closed.Time = closed.Time.Add(time.Hour)
		mark.Confirmed = healthObservation(closed, out.AsOf, req.MaxMarkAge)
		if pending.Valid {
			stamp := pending.Time.UTC().Add(time.Hour)
			mark.Unconfirmed = &stamp
		}
		out.Marks = append(out.Marks, mark)
	}
	if err := tx.Commit(); err != nil {
		return HealthSnapshot{}, errors.Join(ErrHealth, ctx.Err())
	}
	return out, nil
}
