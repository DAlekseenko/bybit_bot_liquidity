package storage

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"bybit_bot_liquidity/internal/momentum/paperwire"
)

// TestTelegramEventJournal проверяет обе границы, конкурентную доставку, неизвестный исход и переподключение.
func TestTelegramEventJournal(t *testing.T) {
	ctx := t.Context()
	db, init := paperCommandFixture(t)
	migrationValue(t, db, "SELECT count(*) FROM momentum.schema_migrations WHERE version=17", "1")
	scope := TelegramEventScope{BotID: 11, ChatID: 22, Paper: init.Scope, ConfigHash: init.ConfigHash}
	j, zero, err := OpenTelegramEvents(ctx, db, scope)
	if err != nil || zero != (TelegramEventCursors{}) {
		t.Fatal(zero, err)
	}
	paperRequire(t, db, init, nil)
	first := paperInputFixture(t, db, 1, paperwire.InputRecord{}, "", init.Scope.AccountID, true)
	paperInputSeed(t, db, first)
	receipt, hash := paperInputCompletion(t, db, first, "COMPLETED")
	_, err = CompleteRebalanceRun(ctx, db, receipt)
	migrationResult(t, err, nil)
	open := paperInputFixture(t, db, 2, first, hash, init.Scope.AccountID, true)
	paperInputSeed(t, db, open)
	other := scope
	other.ChatID++
	fresh, start, err := OpenTelegramEvents(ctx, db, other)
	if err != nil || start != (TelegramEventCursors{1, 1}) {
		t.Fatal(start, err)
	}
	res, err := fresh.Advance(ctx, TelegramControlEvent, 1, true)
	if err != nil || res {
		t.Fatal("историческое уведомление", err)
	}
	receipt, _ = paperInputCompletion(t, db, open, "COMPLETED")
	_, err = CompleteRebalanceRun(ctx, db, receipt)
	migrationResult(t, err, nil)
	res, err = fresh.Advance(ctx, TelegramCycleEvent, 2, true)
	if err != nil || !res {
		t.Fatal("завершившийся после включения цикл", err)
	}
	for _, k := range []TelegramEventScope{
		{11, 22, ControlScope{"testnet", "paper/test", scope.Paper.StrategyID}, scope.ConfigHash},
		{11, 22, scope.Paper, "bad"}, {0, 22, scope.Paper, scope.ConfigHash},
	} {
		if _, _, err := OpenTelegramEvents(ctx, db, k); !errors.Is(err, ErrControlArgument) {
			t.Fatal(k, err)
		}
	}
	more := scope
	more.ConfigHash = strings.Repeat("a", 64)
	independent, seen, err := OpenTelegramEvents(ctx, db, more)
	if err != nil || seen != (TelegramEventCursors{1, 2}) || independent.id == j.id {
		t.Fatal(seen, err)
	}
	otherAccount := scope
	otherAccount.Paper.AccountID = "paper/other"
	_, seen, err = OpenTelegramEvents(ctx, db, otherAccount)
	if err != nil || seen != (TelegramEventCursors{}) {
		t.Fatal(seen, err)
	}
	pool := completionPool(t, db)
	reopened, seen, err := OpenTelegramEvents(ctx, pool, scope)
	if err != nil || seen != (TelegramEventCursors{}) {
		t.Fatal("повтор изменил курсоры", seen, err)
	}
	res, err = j.Advance(ctx, TelegramCycleEvent, 2, true)
	if err != nil || res {
		t.Fatal("пропущен ordinal", err)
	}
	res, err = j.Advance(ctx, TelegramCycleEvent, 1, false)
	if err != nil || res {
		t.Fatal("skip выдал отправку", err)
	}
	var wg sync.WaitGroup
	results := make(chan bool, 2)
	errs := make(chan error, 2)
	for _, journal := range []TelegramEventJournal{j, reopened} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			win, err := journal.Advance(ctx, TelegramControlEvent, 1, true)
			results <- win
			errs <- err
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	var winners int
	for win := range results {
		if win {
			winners++
		}
	}
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	if winners != 1 {
		t.Fatal(winners)
	}
	migrationValue(t, db, "SELECT count(*) FROM momentum.telegram_event_deliveries WHERE status='UNKNOWN'", "2")
	positions, err := reopened.Cursors(ctx)
	if err != nil || positions != (TelegramEventCursors{1, 1}) {
		t.Fatal(positions, err)
	}
	j, seen, err = OpenTelegramEvents(ctx, pool, scope)
	if err != nil || seen != (TelegramEventCursors{1, 1}) {
		t.Fatal(seen, err)
	}
	res, err = j.Advance(ctx, TelegramControlEvent, 1, true)
	if err != nil || res {
		t.Fatal("повтор неизвестной доставки", err)
	}
	for _, tc := range []struct {
		chat, message int64
		want          error
	}{
		{scope.ChatID + 1, 7, ErrControlArgument}, {scope.ChatID, 0, ErrControlArgument}, {scope.ChatID, 7, nil}, {scope.ChatID, 7, nil}, {scope.ChatID, 8, ErrControlConflict},
	} {
		migrationResult(t, j.Confirm(ctx, TelegramControlEvent, 1, tc.chat, tc.message), tc.want)
	}
	migrationResult(t, j.Confirm(ctx, TelegramCycleEvent, 1, scope.ChatID, 7), ErrControlConflict)
	migrationValue(t, db, "SELECT message_id FROM momentum.telegram_event_deliveries WHERE status='SENT'", "7")
	// Имитируем отказ вставки попытки после UPDATE курсора внутри той же транзакции.
	paperSchemaExec(t, db, "", `ALTER TABLE momentum.telegram_event_deliveries ADD CHECK (ordinal<3)`)
	res, err = fresh.Advance(ctx, TelegramCycleEvent, 3, true)
	if !errors.Is(err, ErrControl) || res {
		t.Fatal(err)
	}
	_, seen, err = OpenTelegramEvents(ctx, db, other)
	if err != nil || seen.Cycle != 2 {
		t.Fatal("частичное продвижение", seen, err)
	}
}
