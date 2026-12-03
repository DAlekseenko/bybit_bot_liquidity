package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"bybit_bot_liquidity/internal/momentum/paper"
	s "bybit_bot_liquidity/internal/momentum/storage"
)

type telegramOperator interface {
	Status(context.Context) (paper.OperatorResult, error)
	Apply(context.Context, paper.OperatorCommand) (paper.OperatorResult, error)
}

type telegramUser struct {
	ID    int64
	IsBot bool `json:"is_bot"`
}
type telegramMessage struct {
	Chat struct {
		ID   int64
		Type string
	}
	From telegramUser
	Text string
}
type telegramUpdate struct {
	ID       int64 `json:"update_id"`
	Message  *telegramMessage
	Callback *struct {
		ID, Data string
		From     telegramUser
		Message  *telegramMessage
	} `json:"callback_query"`
}

type telegramPilot struct {
	token, scopeKey string
	user            int64
	client          *http.Client
	operator        telegramOperator
}

// runPaperTelegram запускает независимый процесс оператора для одного бумажного журнала.
func runPaperTelegram(ctx context.Context, svc paper.OperatorService) error {
	token := os.Getenv("MOMENTUM_PAPER_TELEGRAM_TOKEN")
	userID, err := strconv.ParseInt(os.Getenv("MOMENTUM_PAPER_TELEGRAM_USER_ID"), 10, 64)
	prefix, secret, ok := strings.Cut(token, ":")
	botID, botErr := strconv.ParseInt(prefix, 10, 64)
	if err != nil || userID <= 0 || !ok || botErr != nil || prefix != strconv.FormatInt(botID, 10) || botID <= 0 ||
		!regexp.MustCompile(`^[A-Za-z0-9_-]{20,128}$`).MatchString(secret) || svc.Scope.Environment != "paper" {
		return errors.New("invalid Paper Telegram settings")
	}
	key := sha256.Sum256([]byte(svc.Scope.AccountID + "\x00" + svc.Scope.StrategyID + "\x00" + svc.ConfigHash))
	client := &http.Client{Timeout: 35 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	p := telegramPilot{token: token, scopeKey: fmt.Sprintf("p:%x:", key[:12]), user: userID, client: client, operator: svc}
	scope := s.TelegramEventScope{BotID: botID, ChatID: userID, Paper: svc.Scope, ConfigHash: svc.ConfigHash}
	return s.WithTelegramReader(ctx, svc.DB, botID, func(ctx context.Context, check func(context.Context) error) error {
		return p.pollWithEvents(ctx, check, func(ctx context.Context) {
			p.runEvents(ctx, svc.DB, scope, check)
		})
	})
}

// call скрывает токен из URL и требует успешный ответ Telegram.
func (p telegramPilot) call(ctx context.Context, method string, input any, output any) error {
	b, err := json.Marshal(input)
	if err != nil {
		return errors.New("invalid Telegram request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.telegram.org/bot"+p.token+"/"+method, bytes.NewReader(b))
	if err != nil {
		return errors.New("invalid Telegram endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return errors.New("telegram connection unavailable")
	}
	defer resp.Body.Close()
	var envelope struct {
		OK     bool
		Result json.RawMessage
	}
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit || resp.StatusCode != http.StatusOK || json.Unmarshal(body, &envelope) != nil ||
		!envelope.OK || len(envelope.Result) == 0 || string(envelope.Result) == "null" {
		return errors.New("unconfirmed Telegram response")
	}
	if output != nil && json.Unmarshal(envelope.Result, output) != nil {
		return errors.New("invalid Telegram result")
	}
	return nil
}

// poll подтверждает обновление только следующим запросом после завершения обработки.
func (p telegramPilot) poll(ctx context.Context, check func(context.Context) error) error {
	var offset int64
	for ctx.Err() == nil {
		if err := check(ctx); err != nil {
			return err
		}
		var batch []telegramUpdate
		if err := p.call(ctx, "getUpdates", map[string]any{"offset": offset, "timeout": 25, "limit": 1, "allowed_updates": []string{"message", "callback_query"}}, &batch); err != nil {
			return err
		}
		if len(batch) == 0 {
			offset = 0 // После подтверждения Telegram может выбрать новый диапазон ID.
			continue
		}
		u := batch[0]
		if len(batch) != 1 || u.ID <= 0 || u.ID < offset || u.ID > 1<<52 {
			return errors.New("invalid Telegram update")
		}
		if err := check(ctx); err != nil {
			return err
		}
		if err := p.handle(ctx, u); err != nil {
			return err
		}
		offset = u.ID + 1
	}
	return ctx.Err()
}

// handle привязывает паузу к разрешённому личному чату, конфигурации и показанной ревизии.
func (p telegramPilot) handle(ctx context.Context, u telegramUpdate) error {
	msg := u.Message
	var from telegramUser
	if q := u.Callback; q != nil {
		if msg != nil || q.ID == "" {
			return nil
		}
		msg, from = q.Message, q.From
	} else if msg != nil {
		from = msg.From
	}
	if msg == nil || from.ID != p.user || from.IsBot || msg.Chat.Type != "private" || msg.Chat.ID != p.user {
		return nil
	}
	reply := map[string]any{"chat_id": p.user}
	if q := u.Callback; q != nil {
		revisionText, ok := strings.CutPrefix(q.Data, p.scopeKey)
		rev, err := strconv.ParseUint(revisionText, 10, 63)
		if !ok || err != nil || rev == 0 || revisionText != strconv.FormatUint(rev, 10) {
			return nil
		}
		key := sha256.Sum256([]byte(p.scopeKey + q.ID))
		cmd := paper.OperatorCommand{Kind: "pause", ID: fmt.Sprintf("telegram/%x", key[:16]), ActorID: fmt.Sprintf("telegram/%d", p.user), Reason: "Пауза из Telegram", ExpectedRevision: rev, Confirmed: true}
		result, err := p.operator.Apply(ctx, cmd)
		reply["text"] = "Результат паузы пока не подтверждён. Проверьте /status."
		if err == nil && result.State == "APPLIED" && result.History.Applied.CommandID == cmd.ID && result.History.Applied.State.Mode == "PAUSED_ENTRIES" {
			reply["text"] = fmt.Sprintf("Пауза новых входов применена в ревизии %d. Текущий режим %s.", result.History.Applied.State.Revision, result.Control.State.Mode)
		}
		// Просроченный callback при повторной доставке не мешает показать подтверждённую историю.
		_ = p.call(ctx, "answerCallbackQuery", map[string]string{"callback_query_id": q.ID}, nil)
	} else {
		switch msg.Text {
		case "/start", "/status", "/positions", "/risk":
		default:
			return nil
		}
		status, err := p.operator.Status(ctx)
		reply["text"] = "Состояние бумажного журнала недоступно."
		if err == nil && status.State == "STATUS" && status.Control.State.Revision > 0 {
			control := status.Control.State
			text := fmt.Sprintf("Paper. Управление: %s (ревизия %d). Закрытие: %s.", control.Mode, control.Revision, status.Close.State)
			if msg.Text == "/positions" || msg.Text == "/risk" {
				field, label := "Positions", "Позиции"
				if msg.Text == "/risk" {
					field, label = "EquityUSDT", "Капитал USDT"
				}
				var snapshot map[string]json.RawMessage
				value := "нет подтверждённых данных"
				if json.Unmarshal(status.Actual, &snapshot) == nil && len(snapshot[field]) > 0 && len(snapshot[field]) < 3000 {
					value = string(snapshot[field])
				}
				text += "\n" + label + ": " + value
			}
			reply["text"] = text
			if control.Mode == "ACTIVE" {
				button := map[string]string{"text": "Приостановить новые входы", "callback_data": p.scopeKey + strconv.FormatUint(control.Revision, 10)}
				reply["reply_markup"] = map[string]any{"inline_keyboard": [][]map[string]string{{button}}}
			}
		}
	}
	var sent struct {
		ID   int64 `json:"message_id"`
		Chat struct{ ID int64 }
	}
	if err := p.call(ctx, "sendMessage", reply, &sent); err != nil || sent.ID <= 0 || sent.Chat.ID != p.user {
		return errors.New("telegram message delivery unconfirmed")
	}
	return nil
}
