package main

import (
	"bybit_bot_liquidity/internal/momentum/config"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	s "bybit_bot_liquidity/internal/momentum/storage"
)

type fakeDelivery struct {
	at      uint64
	unknown bool
	id      int64
}

// Advance моделирует единственное право отправки после записи неизвестного исхода.
func (f *fakeDelivery) Advance(_ context.Context, _ s.TelegramEventSource, n uint64, notify bool) (bool, error) {
	if f.at+1 != n {
		return false, nil
	}
	f.at = n
	f.unknown = notify
	return notify, nil
}

// Confirm отмечает только положительный ответ получателя текущей попытки.
func (f *fakeDelivery) Confirm(_ context.Context, _ s.TelegramEventSource, n uint64, chat, id int64) error {
	if n != f.at || chat != 77 || id <= 0 {
		return errors.New("bad fake ack")
	}
	f.unknown = false
	f.id = id
	return nil
}

// TestTelegramEventDelivery подтверждает принадлежность ack; неопределённый ответ никогда не переотправляется.
func TestTelegramEventDelivery(t *testing.T) {
	for _, tc := range []struct {
		ack     string
		success bool
	}{
		{`{"chat":{"id":77,"type":"private"},"message_id":9}`, true}, {`{"chat":{"id":77,"type":"group"},"message_id":9}`, false},
		{`{"chat":{"id":78,"type":"private"},"message_id":9}`, false}, {`{"chat":{"id":77,"type":"private"},"message_id":0}`, false}, {"", false},
	} {
		var sends int
		f := &fakeDelivery{}
		p := telegramPilot{user: 77, token: "fixture", client: &http.Client{Transport: telegramExchange(func(req *http.Request) (*http.Response, error) {
			if !f.unknown || req.URL.Path != "/botfixture/sendMessage" {
				t.Fatal("отправка до записи попытки")
			}
			sends++
			if tc.ack == "" {
				return nil, errors.New("timeout")
			}
			return telegramReply(tc.ack), nil
		})}}
		e := s.TelegramPaperEvent{At: time.Now(), RunID: "local-cycle", Result: "COMPLETED"}
		err := p.sendEvent(t.Context(), f, s.TelegramCycleEvent, 1, e)
		if (err == nil) != tc.success || f.unknown == tc.success || (f.id == 9) != tc.success {
			t.Fatal(tc, err)
		}
		err = p.sendEvent(t.Context(), f, s.TelegramCycleEvent, 1, e)
		if err != nil || sends != 1 {
			t.Fatal(sends, err)
		}
		if err = p.sendEvent(t.Context(), f, s.TelegramCycleEvent, 2, s.TelegramPaperEvent{}); err != nil || sends != 1 {
			t.Fatal(sends, err)
		}
	}
}

// TestTelegramEventPolling проверяет обработку команды при одновременно зависшей сетевой доставке события.
func TestTelegramEventPolling(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started, command := make(chan struct{}), make(chan struct{})
	user := &telegramFixture{}
	f := &fakeDelivery{}
	calls := 0
	p := telegramPilot{user: 77, token: "fake", operator: user, client: &http.Client{Transport: telegramExchange(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "getUpdates") {
			select {
			case <-started:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			calls++
			if calls == 1 {
				return telegramReply(`[{"update_id":1,"message":{"from":{"id":77},"chat":{"id":77,"type":"private"},"text":"/status"}}]`), nil
			}
			return nil, errors.New("конец фикстуры")
		}
		if req.Context().Value(noticeTestKey{}) != nil {
			close(started)
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		close(command)
		return telegramReply(`{"message_id":9,"chat":{"id":77,"type":"private"}}`), nil
	})}}
	err := p.pollWithEvents(ctx, func(context.Context) error { return nil }, func(ctx context.Context) {
		_ = p.sendEvent(context.WithValue(ctx, noticeTestKey{}, true), f, s.TelegramControlEvent, 1, s.TelegramPaperEvent{Mode: "HALTED", Action: "HALT"})
	})
	if err == nil || ctx.Err() != nil || user.calls != 1 || !f.unknown {
		t.Fatal(err, ctx.Err(), user.calls)
	}
	select {
	case <-command:
	default:
		t.Fatal("команда заблокирована")
	}
}

type noticeTestKey struct{}

// TestTelegramEventWorkerPostgres доставляет события настоящего Paper-журнала в fake Bot API.
func TestTelegramEventWorkerPostgres(t *testing.T) {
	j := useCLIJournal(t)
	ctx := t.Context()
	j.Require(s.MigrateMomentumPostgres(ctx, j.Pool()) == nil, "миграции БД")
	monday := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	m := &cliMarket{T: t, now: monday.Add(-72*time.Hour + 13*time.Minute), funding: monday, rising: "BTCUSDT"}
	args := cliPaperArgs(t, "now", monday)
	cfg, err := config.Load(args[2])
	j.Require(err == nil, err)
	_, sha, err := cfg.Snapshot()
	j.Require(err == nil, err)
	scope := s.TelegramEventScope{BotID: 15, ChatID: 77, Paper: s.ControlScope{Environment: "paper", AccountID: "paper/cli", StrategyID: "momentum-v1"}, ConfigHash: sha}
	journal, initial, err := s.OpenTelegramEvents(ctx, j.Pool(), scope)
	j.Require(err == nil && initial == (s.TelegramEventCursors{}), "первое включение")
	j.Require(errors.Is(runPaperCLI(j, m, args, nil), context.Canceled), "первый цикл Paper")
	j.Done(s.ApplyPaperCommandState(ctx, j.Pool(), s.PaperCommandRequest{Scope: scope.Paper, ExpectedRevision: 1, ConfigHash: sha, Action: "PAUSE_ENTRIES", Actor: "OPERATOR", ActorID: "operator/test", CommandID: "pause", Kind: "pause", Reason: "test", Confirmed: true}))
	messages := make(chan string, 8)
	p := telegramPilot{user: 77, token: "fake", client: &http.Client{Transport: telegramExchange(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		messages <- string(raw)
		if strings.Contains(string(raw), "PAUSED_ENTRIES") {
			return nil, errors.New("ответ потерян")
		}
		return telegramReply(`{"message_id":9,"chat":{"id":77,"type":"private"}}`), nil
	})}}
	run, cancel := context.WithTimeout(ctx, 8*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.runEvents(run, j.Pool(), scope, func(context.Context) error { return nil })
	}()
	defer func() { cancel(); <-done }()
	for _, want := range []string{"Недельный цикл", "PAUSED_ENTRIES"} {
		select {
		case text := <-messages:
			j.Require(strings.Contains(text, want), text)
		case <-run.Done():
			t.Fatal(run.Err())
		}
	}
	cancel()
	<-done
	at, err := journal.Cursors(ctx)
	j.Require(err == nil && at == (s.TelegramEventCursors{Control: 2, Cycle: 1}), at, err)
	j.Require(errors.Is(journal.Confirm(ctx, s.TelegramCycleEvent, 1, 77, 10), s.ErrControlConflict), "ожидается сохранённый ack 9")
	j.Require(journal.Confirm(ctx, s.TelegramCycleEvent, 1, 77, 9) == nil, "повтор подтверждения")
	// Два прохода worker после рестарта с тем же курсором не получают права на resend.
	checks := 0
	p.runEvents(ctx, j.Pool(), scope, func(context.Context) error {
		checks++
		if checks == 2 {
			return context.Canceled
		}
		return nil
	})
	select {
	case text := <-messages:
		t.Fatal("повтор после рестарта", text)
	default:
	}
}
