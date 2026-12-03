package storage

import (
	"strings"
	"testing"

	"bybit_bot_liquidity/internal/momentum/paperwire"
)

// TestTelegramEventSource читает точную ревизию, исключает INITIALIZE и требует сохранённый receipt цикла.
func TestTelegramEventSource(t *testing.T) {
	db, init := paperCommandFixture(t)
	ctx := t.Context()
	scope := TelegramEventScope{BotID: 1, ChatID: 2, Paper: init.Scope, ConfigHash: init.ConfigHash}
	paperRequire(t, db, init, nil)
	pause := init
	pause.Config = nil
	pause.Action, pause.Kind, pause.CommandID, pause.Actor, pause.ActorID = "PAUSE_ENTRIES", "pause", "bot-pause", "OPERATOR", "local"
	pause.ExpectedRevision, pause.Confirmed = 1, true
	paperRequire(t, db, pause, nil)
	read := func(k TelegramEventSource, at uint64, found bool) TelegramPaperEvent {
		t.Helper()
		e, ok, err := ReadTelegramPaperEvent(ctx, db, scope, k, at)
		if err != nil || ok != found {
			t.Fatal(k, at, e, ok, err)
		}
		return e
	}
	if e := read(TelegramControlEvent, 1, true); e != (TelegramPaperEvent{}) {
		t.Fatal(e)
	}
	if e := read(TelegramControlEvent, 2, true); e.Mode != "PAUSED_ENTRIES" || e.Action != "PAUSE_ENTRIES" {
		t.Fatal(e)
	}
	read(TelegramControlEvent, 3, false)
	first := paperInputFixture(t, db, 1, paperwire.InputRecord{}, "", init.Scope.AccountID, true)
	paperInputSeed(t, db, first)
	read(TelegramCycleEvent, 1, false)
	receipt, _ := paperInputCompletion(t, db, first, "COMPLETED")
	_, err := CompleteRebalanceRun(ctx, db, receipt)
	migrationResult(t, err, nil)
	scope.ConfigHash = first.Header().ConfigHash
	if e := read(TelegramCycleEvent, 1, true); e.RunID != first.Header().RunID || e.Result != "COMPLETED" || !e.At.Equal(first.Header().ScheduledAt) {
		t.Fatal(e)
	}
	scope.ConfigHash = strings.Repeat("f", 64)
	if e := read(TelegramCycleEvent, 1, true); e != (TelegramPaperEvent{}) {
		t.Fatal(e)
	}
	if e := read(TelegramControlEvent, 2, true); e != (TelegramPaperEvent{}) {
		t.Fatal(e)
	}
	scope.Paper.AccountID = "paper/other"
	read(TelegramCycleEvent, 1, false)
	read(TelegramControlEvent, 1, false)
}
