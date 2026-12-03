package storage

import (
	"context"
	"database/sql"
	"errors"
)

// WithTelegramReader удерживает единственного читателя обновлений бота в общей операторской БД.
func WithTelegramReader(ctx context.Context, db *sql.DB, botID int64, run func(context.Context, func(context.Context) error) error) error {
	if db == nil || botID <= 0 || run == nil {
		return ErrControlArgument
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return errors.New("cannot open Telegram reader session")
	}
	defer conn.Close()
	// Транзакционная блокировка снимается также при потере сессии. Снимок данных не удерживаем.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		return errors.New("cannot start Telegram reader session")
	}
	defer tx.Rollback()
	var held bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_catalog.pg_try_advisory_xact_lock(pg_catalog.hashtextextended('momentum/telegram/' || $1::text, 0))", botID).Scan(&held); err != nil || !held {
		return errors.New("telegram reader session unavailable")
	}
	check := func(ctx context.Context) error {
		var one int
		if err := tx.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
			return errors.New("telegram reader session lost")
		}
		return nil
	}
	return run(ctx, check)
}
