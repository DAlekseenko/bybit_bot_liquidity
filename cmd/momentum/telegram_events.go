package main

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	s "bybit_bot_liquidity/internal/momentum/storage"
)

// telegramDelivery фиксирует право отправки и точный ответ в долговременном журнале.
type telegramDelivery interface {
	Advance(context.Context, s.TelegramEventSource, uint64, bool) (bool, error)
	Confirm(context.Context, s.TelegramEventSource, uint64, int64, int64) error
}

// pollWithEvents отделяет задержки событий от команд и завершает обе работы под одной блокировкой.
func (p telegramPilot) pollWithEvents(ctx context.Context, check func(context.Context) error, events func(context.Context)) error {
	run, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); events(run) }()
	err := p.poll(run, check)
	cancel()
	<-done
	return err
}

// runEvents опрашивает два независимых источника с сохранённых курсоров в рамках текущей сессии бота.
func (p telegramPilot) runEvents(ctx context.Context, db *sql.DB, scope s.TelegramEventScope, check func(context.Context) error) {
	ticks := time.NewTicker(time.Second)
	defer ticks.Stop()
	var journal s.TelegramEventJournal
	opened := false
	for ctx.Err() == nil {
		if check(ctx) != nil {
			return
		}
		if !opened {
			var err error
			journal, _, err = s.OpenTelegramEvents(ctx, db, scope)
			opened = err == nil
		}
		if opened {
			at, err := journal.Cursors(ctx)
			if err == nil {
				for _, item := range []struct {
					source s.TelegramEventSource
					cursor uint64
				}{{s.TelegramControlEvent, at.Control}, {s.TelegramCycleEvent, at.Cycle}} {
					next := item.cursor + 1
					if next == 0 {
						continue
					}
					event, found, err := s.ReadTelegramPaperEvent(ctx, db, scope, item.source, next)
					if err == nil && found && check(ctx) == nil {
						_ = p.sendEvent(ctx, journal, item.source, next, event)
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
		}
	}
}

// sendEvent отправляет только после сохранённой попытки, оставляя неизвестный исход без автоповтора.
func (p telegramPilot) sendEvent(ctx context.Context, journal telegramDelivery, source s.TelegramEventSource, ordinal uint64, e s.TelegramPaperEvent) error {
	var message string
	if e.Mode != "" {
		message = fmt.Sprintf("Paper. Ревизия %d. Действие %s, режим %s.", ordinal, e.Action, e.Mode)
	} else if e.RunID != "" {
		message = fmt.Sprintf("Paper. Недельный цикл %s от %s. Результат %s.", e.RunID, e.At.UTC().Format(time.RFC3339Nano), e.Result)
	}
	claimed, err := journal.Advance(ctx, source, ordinal, message != "")
	if err != nil || !claimed {
		return err
	}
	var sent struct {
		ID   int64 `json:"message_id"`
		Chat struct {
			ID   int64
			Type string
		}
	}
	if err := p.call(ctx, "sendMessage", map[string]any{"chat_id": p.user, "text": message}, &sent); err != nil {
		return err
	}
	if sent.ID <= 0 || sent.Chat.ID != p.user || sent.Chat.Type != "private" {
		return fmt.Errorf("telegram event delivery unconfirmed")
	}
	return journal.Confirm(ctx, source, ordinal, sent.Chat.ID, sent.ID)
}
