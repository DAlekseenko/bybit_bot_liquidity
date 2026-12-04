package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"bybit_bot_liquidity/internal/momentum/paperwire"
)

// TelegramPaperEvent содержит только подтверждённые поля для личного уведомления.
type TelegramPaperEvent struct {
	At                          time.Time
	Mode, Action, RunID, Result string
}

// ReadTelegramPaperEvent возвращает found для обработанного источника, пустое событие означает пропуск без отправки.
func ReadTelegramPaperEvent(ctx context.Context, db *sql.DB, scope TelegramEventScope, source TelegramEventSource, ordinal uint64) (TelegramPaperEvent, bool, error) {
	var event TelegramPaperEvent
	if ctx == nil || db == nil || ordinal == 0 || !paperControlScope(scope.Paper) {
		return event, false, ErrControlArgument
	}
	switch source {
	case TelegramControlEvent:
		c, err := readPaperCommandAt(ctx, db, scope.Paper, "", ordinal)
		if errors.Is(err, ErrControlAbsent) {
			return event, false, nil
		}
		if err != nil {
			return event, false, err
		}
		if !legalPaperControl(c) || c.State.Revision != ordinal {
			return event, false, ErrPaperCommandOutcomeCorrupt
		}
		if c.ConfigHash == scope.ConfigHash && c.Action != "INITIALIZE" {
			event = TelegramPaperEvent{At: c.CreatedAt, Mode: c.State.Mode, Action: c.Action}
		}
	case TelegramCycleEvent:
		row, ok, err := ReadPaperInput(ctx, db, paperwire.Scope(scope.Paper), ordinal)
		if err != nil || !ok {
			return event, false, err
		}
		res, ok, err := ReadPaperCompletion(ctx, db, row.Input)
		if err != nil || !ok {
			return event, false, err
		}
		h := row.Input.Header()
		if h.ConfigHash == scope.ConfigHash && row.Input.Values().Purpose.Kind == "rebalance" {
			event = TelegramPaperEvent{At: h.ScheduledAt, RunID: h.RunID, Result: res.Values().Kind}
		}
	default:
		return event, false, ErrControlArgument
	}
	return event, true, nil
}
