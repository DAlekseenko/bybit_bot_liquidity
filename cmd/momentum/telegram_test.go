package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/paper"
	"bybit_bot_liquidity/internal/momentum/planner"
	s "bybit_bot_liquidity/internal/momentum/storage"
)

type telegramExchange func(*http.Request) (*http.Response, error)

// RoundTrip исполняет строго локальный обмен по ожидаемому адресу Telegram.
func (f telegramExchange) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type telegramFixture struct {
	paper.OperatorResult
	command paper.OperatorCommand
	err     error
	calls   int
}

// Status возвращает сохранённые данные тестового портфеля.
func (f *telegramFixture) Status(context.Context) (paper.OperatorResult, error) {
	f.calls++
	return f.OperatorResult, f.err
}

// Apply принимает только идентичную паузу и формирует историческое подтверждение.
func (f *telegramFixture) Apply(_ context.Context, cmd paper.OperatorCommand) (paper.OperatorResult, error) {
	f.calls++
	if f.command.ID != "" && f.command != cmd {
		return paper.OperatorResult{}, errors.New("different command")
	}
	f.command = cmd
	out := f.OperatorResult
	out.State = "APPLIED"
	out.History.Applied.CommandID = cmd.ID
	out.History.Applied.State = s.ControlState{Mode: "PAUSED_ENTRIES", Revision: cmd.ExpectedRevision + 1}
	return out, f.err
}

// telegramReply возвращает подтверждение без сетевого соединения.
func telegramReply(result string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":` + result + "}"))}
}

// telegramInput декодирует внешний Update в форме Bot API.
func telegramInput(t *testing.T, callback bool, user int, chat string, content string) telegramUpdate {
	t.Helper()
	m := fmt.Sprintf(`{"chat":{"type":%q,"id":7},"from":{"id":%d},"text":%q}`, chat, user, content)
	update := fmt.Sprintf(`{"update_id":91,"message":%s}`, m)
	if callback {
		update = fmt.Sprintf(`{"update_id":92,"callback_query":{"id":"12345","from":{"id":%d},"data":%q,"message":%s}}`, user, content, m)
	}
	var out telegramUpdate
	if err := json.Unmarshal([]byte(update), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// testTelegram создаёт HTTP-двойник, сохраняющий видимые пользователю ответы.
func testTelegram(t *testing.T, svc telegramOperator, messages *[]string) telegramPilot {
	t.Helper()
	client := &http.Client{Transport: telegramExchange(func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || r.URL.Host != "api.telegram.org" || r.URL.Scheme != "https" {
			t.Fatal("unexpected endpoint")
		}
		switch r.URL.Path {
		case "/botlocal/answerCallbackQuery":
			return telegramReply("true"), nil
		case "/botlocal/sendMessage":
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			*messages = append(*messages, string(b))
			return telegramReply(`{"message_id":71,"chat":{"id":7}}`), nil
		default:
			t.Fatal("unexpected method")
		}
		return nil, errors.New("unexpected method")
	})}
	return telegramPilot{user: 7, token: "local", scopeKey: "p:scope:", client: client, operator: svc}
}

// TestTelegramPaperPilot проверяет изоляцию чата, области, точные данные и повтор команды.
func TestTelegramPaperPilot(t *testing.T) {
	var messages []string
	f := &telegramFixture{OperatorResult: paper.OperatorResult{State: "STATUS", Actual: json.RawMessage(`{"EquityUSDT":{"numerator":"25","denominator":"2"},"Positions":{"BTCUSDT":"1/10"}}`)}}
	f.Control.State = s.ControlState{Mode: "ACTIVE", Revision: 3}
	p := testTelegram(t, f, &messages)
	for _, u := range []telegramUpdate{
		telegramInput(t, false, 8, "private", "/status"), telegramInput(t, true, 8, "private", "p:scope:3"),
		telegramInput(t, true, 7, "group", "p:scope:3"), telegramInput(t, true, 7, "private", "p:other:3"),
		telegramInput(t, false, 7, "private", "/resume"), telegramInput(t, true, 7, "private", "p:scope:03"),
	} {
		if err := p.handle(t.Context(), u); err != nil {
			t.Fatal(err)
		}
	}
	if f.calls != 0 || len(messages) != 0 {
		t.Fatal("access leak")
	}
	for _, tc := range [][2]string{{"/status", "Приостановить новые входы"}, {"/positions", "BTCUSDT"}, {"/risk", "denominator"}} {
		if err := p.handle(t.Context(), telegramInput(t, false, 7, "private", tc[0])); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(messages[len(messages)-1], tc[1]) {
			t.Fatal(messages)
		}
	}
	pause := telegramInput(t, true, 7, "private", "p:scope:3")
	for range 2 {
		if err := p.handle(t.Context(), pause); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(messages[len(messages)-1], "применена в ревизии 4") {
			t.Fatal(messages)
		}
	}
	f.Actual = nil
	if err := p.handle(t.Context(), telegramInput(t, false, 7, "private", "/positions")); err != nil || !strings.Contains(messages[len(messages)-1], "нет подтверждённых данных") {
		t.Fatal(err, messages)
	}
	if f.command.Kind != "pause" || !f.command.Confirmed || f.command.ExpectedRevision != 3 {
		t.Fatal(f.command)
	}
	f.err = errors.New("db unavailable")
	if err := p.handle(t.Context(), pause); err != nil || !strings.Contains(messages[len(messages)-1], "пока не подтверждён") {
		t.Fatal(err, messages)
	}
}

// TestTelegramPoll подтверждает update после ответа и проверяет потерю сессии перед применением.
func TestTelegramPoll(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &telegramFixture{}
	for _, broken := range []bool{true, false} {
		var polls, checks, sends int
		p := telegramPilot{user: 7, token: "redacted", operator: f}
		p.client = &http.Client{Transport: telegramExchange(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/sendMessage") {
				sends++
				return telegramReply(`{"message_id":1,"chat":{"id":7}}`), nil
			}
			var req struct{ Offset int64 }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatal(err)
			}
			polls++
			if polls == 1 && req.Offset == 0 {
				return telegramReply(`[{"update_id":9,"message":{"from":{"id":7},"chat":{"type":"private","id":7},"text":"/status"}}]`), nil
			}
			if req.Offset != 10 || sends != 1 {
				t.Fatalf("offset=%d sends=%d", req.Offset, sends)
			}
			cancel()
			return telegramReply("[]"), nil
		})}
		err := p.poll(ctx, func(context.Context) error {
			checks++
			if broken && checks == 2 {
				return errors.New("lost")
			}
			return nil
		})
		if err == nil || broken && (sends != 0 || polls != 1) || !broken && !errors.Is(err, context.Canceled) {
			t.Fatal(err, polls, sends)
		}
	}
}

// TestTelegramRejectsSettings проверяет ограничения среды и маскирование токена при ошибке.
func TestTelegramRejectsSettings(t *testing.T) {
	t.Setenv("MOMENTUM_PAPER_TELEGRAM_USER_ID", "7")
	t.Setenv("MOMENTUM_PAPER_TELEGRAM_TOKEN", "123:fake_only_token_for_local_tests")
	for _, env := range []string{"testnet", "live", ""} {
		svc := paper.OperatorService{RecoveryRequest: paper.RecoveryRequest{Scope: s.ControlScope{Environment: env}}}
		if err := runPaperTelegram(t.Context(), svc); err == nil {
			t.Fatal(env)
		}
	}
	p := telegramPilot{token: "fakeSensitiveValue", client: &http.Client{Transport: telegramExchange(func(r *http.Request) (*http.Response, error) { return nil, errors.New(r.URL.String()) })}}
	if err := p.call(t.Context(), "getUpdates", nil, nil); err == nil || strings.Contains(err.Error(), p.token) {
		t.Fatal("token leaked")
	}
}

// TestTelegramPostgres проверяет исключительную сессию и историю повторной паузы общим Paper-сервисом.
func TestTelegramPostgres(t *testing.T) {
	j := useCLIJournal(t)
	pool := j.Pool()
	var owners int
	run := func(ctx context.Context, check func(context.Context) error) error { owners++; return check(ctx) }
	err := s.WithTelegramReader(t.Context(), pool, 13, func(ctx context.Context, check func(context.Context) error) error {
		if err := check(ctx); err != nil {
			return err
		}
		if err := s.WithTelegramReader(ctx, pool, 13, run); err == nil {
			t.Fatal("duplicate owner")
		}
		return s.WithTelegramReader(ctx, pool, 14, run)
	})
	if err != nil || s.WithTelegramReader(t.Context(), pool, 13, run) != nil || owners != 2 {
		t.Fatal(err, owners)
	}
	m := &cliMarket{T: t, now: time.Now().UTC().Truncate(time.Minute).Add(-20 * time.Minute), rising: "BTCUSDT"}
	m.funding = m.now
	args := cliPaperArgs(t, "now", m.now)
	if err := s.MigrateMomentumPostgres(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	if err := runPaperCLI(j, m, args, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	cfg, err := config.Load(args[2])
	if err != nil {
		t.Fatal(err)
	}
	_, hash, err := cfg.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	svc := paper.OperatorService{ConfigHash: hash, RecoveryRequest: paper.RecoveryRequest{DB: pool, Scope: s.ControlScope{Environment: "paper", AccountID: "paper/cli", StrategyID: cfg.Values().StrategyID}, PlanBuilder: planner.BuildBaselinePaperPlan, Admission: planner.AdmitBaselineExecution}}
	status, err := svc.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var messages []string
	p := testTelegram(t, svc, &messages)
	q := telegramInput(t, true, 7, "private", "p:scope:"+strconv.FormatUint(status.Control.State.Revision, 10))
	for range 2 {
		if err := p.handle(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	stale := telegramInput(t, true, 7, "private", q.Callback.Data)
	stale.Callback.ID = "second-press"
	if err := p.handle(t.Context(), stale); err != nil || !strings.Contains(messages[len(messages)-1], "пока не подтверждён") {
		t.Fatal(err, messages)
	}
	after, err := svc.Status(t.Context())
	if err != nil || after.Control.State.Mode != "PAUSED_ENTRIES" || after.Control.State.Revision != status.Control.State.Revision+1 || after.DataHash != status.DataHash || messages[0] != messages[1] {
		t.Fatal(after.Control.State, err, messages)
	}
}
