package storage

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
)

// TelegramEventScope связывает доставку с получателем и конкретной конфигурацией Paper.
type TelegramEventScope struct {
	BotID, ChatID int64
	Paper         ControlScope
	ConfigHash    string
}

// TelegramEventCursors содержат последние обработанные порядковые номера двух независимых источников.
type TelegramEventCursors struct{ Control, Cycle uint64 }

// TelegramEventJournal привязан к проверенной подписке и исходному пулу базы.
type TelegramEventJournal struct {
	db         *sql.DB
	id, chatID int64
}

// TelegramEventSource определяет порядковый номер в журнале управления или входов.
type TelegramEventSource string

const (
	// TelegramControlEvent использует ревизию управления Paper.
	TelegramControlEvent TelegramEventSource = "control"
	// TelegramCycleEvent использует sequence входа Paper.
	TelegramCycleEvent TelegramEventSource = "cycle"
)

const telegramEventSchema = `CREATE TABLE momentum.telegram_event_subscriptions (
 id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 bot_id BIGINT NOT NULL CHECK(bot_id>0), chat_id BIGINT NOT NULL CHECK(chat_id>0),
 environment TEXT NOT NULL CHECK(environment='paper'), account_id TEXT NOT NULL CHECK(account_id LIKE 'paper/_%'),
 strategy_id TEXT NOT NULL CHECK(strategy_id<>''), config_hash BYTEA NOT NULL CHECK(octet_length(config_hash)=32),
 control_cursor NUMERIC(20,0) NOT NULL CHECK(control_cursor BETWEEN 0 AND 18446744073709551615),
 cycle_cursor NUMERIC(20,0) NOT NULL CHECK(cycle_cursor BETWEEN 0 AND 18446744073709551615),
 UNIQUE(bot_id,chat_id,environment,account_id,strategy_id,config_hash)
);
CREATE TABLE momentum.telegram_event_deliveries (
 subscription_id BIGINT NOT NULL REFERENCES momentum.telegram_event_subscriptions(id),
 source TEXT NOT NULL CHECK(source IN ('control','cycle')),
 ordinal NUMERIC(20,0) NOT NULL CHECK(ordinal BETWEEN 1 AND 18446744073709551615),
 status TEXT NOT NULL CHECK(status IN ('UNKNOWN','SENT')),
 message_id BIGINT CHECK(message_id>0),
 PRIMARY KEY(subscription_id,source,ordinal),
 CHECK ((status='SENT')=(message_id IS NOT NULL))
);`

// OpenTelegramEvents закрепляет обе границы видимой истории одним оператором и возвращает сохранённые курсоры.
func OpenTelegramEvents(ctx context.Context, db *sql.DB, scope TelegramEventScope) (TelegramEventJournal, TelegramEventCursors, error) {
	var journal TelegramEventJournal
	var cursors TelegramEventCursors
	digest, err := hex.DecodeString(scope.ConfigHash)
	if ctx == nil || db == nil || scope.BotID <= 0 || scope.ChatID <= 0 || !paperControlScope(scope.Paper) ||
		err != nil || len(digest) != 32 || strings.ToLower(scope.ConfigHash) != scope.ConfigHash {
		return journal, cursors, ErrControlArgument
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return journal, cursors, paperInputFailure(ctx, ErrControl)
	}
	defer tx.Rollback()
	args := []any{scope.BotID, scope.ChatID, scope.Paper.Environment, scope.Paper.AccountID, scope.Paper.StrategyID, digest}
	_, err = tx.ExecContext(ctx, `INSERT INTO momentum.telegram_event_subscriptions
 (bot_id,chat_id,environment,account_id,strategy_id,config_hash,control_cursor,cycle_cursor)
 SELECT $1,$2,$3,$4,$5,$6,
 (SELECT COALESCE(max(revision),0) FROM momentum.control_revisions WHERE environment=$3 AND account_id=$4 AND strategy_id=$5),
 (SELECT COALESCE(max(i.sequence),0) FROM momentum.paper_run_inputs i JOIN momentum.run_completions c USING(run_id)
  WHERE i.environment=$3 AND i.account_id=$4 AND i.strategy_id=$5)
 ON CONFLICT(bot_id,chat_id,environment,account_id,strategy_id,config_hash) DO NOTHING`, args...)
	if err != nil {
		return journal, cursors, paperInputFailure(ctx, ErrControl)
	}
	var id int64
	err = tx.QueryRowContext(ctx, `SELECT id,control_cursor::text,cycle_cursor::text FROM momentum.telegram_event_subscriptions
 WHERE bot_id=$1 AND chat_id=$2 AND environment=$3 AND account_id=$4 AND strategy_id=$5 AND config_hash=$6`, args...).Scan(&id, &cursors.Control, &cursors.Cycle)
	if err != nil || tx.Commit() != nil {
		return journal, TelegramEventCursors{}, paperInputFailure(ctx, ErrControl)
	}
	return TelegramEventJournal{db: db, id: id, chatID: scope.ChatID}, cursors, nil
}

// Cursors возвращает последние сохранённые границы без повторного чтения источников.
func (j TelegramEventJournal) Cursors(ctx context.Context) (TelegramEventCursors, error) {
	if ctx == nil || j.db == nil {
		return TelegramEventCursors{}, ErrControlArgument
	}
	var at TelegramEventCursors
	err := j.db.QueryRowContext(ctx, "SELECT control_cursor::text,cycle_cursor::text FROM momentum.telegram_event_subscriptions WHERE id=$1", j.id).Scan(&at.Control, &at.Cycle)
	if err != nil {
		return TelegramEventCursors{}, paperInputFailure(ctx, ErrControl)
	}
	return at, nil
}

// Advance продвигает только следующий ordinal и возвращает право отправки после commit новой попытки.
func (j TelegramEventJournal) Advance(ctx context.Context, source TelegramEventSource, ordinal uint64, notify bool) (bool, error) {
	if ctx == nil || j.db == nil || ordinal == 0 || source != TelegramControlEvent && source != TelegramCycleEvent {
		return false, ErrControlArgument
	}
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return false, paperInputFailure(ctx, ErrControl)
	}
	defer tx.Rollback()
	// Оба назначения используют текущее заблокированное значение строки, поэтому чужой курсор сохраняется.
	at := strconv.FormatUint(ordinal, 10)
	var moved bool
	err = tx.QueryRowContext(ctx, `UPDATE momentum.telegram_event_subscriptions SET
 control_cursor=CASE WHEN $2='control' THEN $3::numeric ELSE control_cursor END,
 cycle_cursor=CASE WHEN $2='cycle' THEN $3::numeric ELSE cycle_cursor END
 WHERE id=$1 AND (CASE WHEN $2='control' THEN control_cursor ELSE cycle_cursor END)=$3::numeric-1 RETURNING true`, j.id, source, at).Scan(&moved)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, paperInputFailure(ctx, ErrControl)
	}
	if notify {
		_, err = tx.ExecContext(ctx, `INSERT INTO momentum.telegram_event_deliveries(subscription_id,source,ordinal,status) VALUES($1,$2,$3,'UNKNOWN')`, j.id, source, at)
		if err != nil {
			return false, paperInputFailure(ctx, ErrControl)
		}
	}
	if tx.Commit() != nil {
		return false, paperInputFailure(ctx, ErrControl)
	}
	return notify, nil
}

// Confirm принимает только подтверждение ожидаемого получателя и отклоняет конфликтующий message ID.
func (j TelegramEventJournal) Confirm(ctx context.Context, source TelegramEventSource, ordinal uint64, chatID, messageID int64) error {
	if ctx == nil || j.db == nil || ordinal == 0 || chatID != j.chatID || messageID <= 0 || source != TelegramControlEvent && source != TelegramCycleEvent {
		return ErrControlArgument
	}
	var confirmed bool
	err := j.db.QueryRowContext(ctx, `UPDATE momentum.telegram_event_deliveries SET status='SENT', message_id=$4
 WHERE subscription_id=$1 AND source=$2 AND ordinal=$3 AND (status='UNKNOWN' OR message_id=$4) RETURNING true`, j.id, source, strconv.FormatUint(ordinal, 10), messageID).Scan(&confirmed)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrControlConflict
	}
	if err != nil {
		return paperInputFailure(ctx, ErrControl)
	}
	return nil
}
