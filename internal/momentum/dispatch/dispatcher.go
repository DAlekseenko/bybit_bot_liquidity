// Package dispatch отправляет заявки Momentum на Testnet с durable намерением:
// намерение фиксируется до отправки, отправка разрешена только владельцу
// исполнения, неоднозначный исход сверяется по тому же orderLinkId.
package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/storage"
)

var (
	// ErrDispatch — общая категория ошибок отправки.
	ErrDispatch = errors.New("momentum dispatch failed")
	// ErrNotSent означает, что заявка гарантированно не отправлялась.
	ErrNotSent = errors.New("momentum order was not sent")
	// ErrResidualBlocked означает, что по символу есть неурегулированная заявка.
	ErrResidualBlocked = errors.New("momentum residual blocked by unsettled order")
	// ErrAttemptEvidence означает отсутствие согласованной истории отправки.
	ErrAttemptEvidence = errors.New("missing or inconsistent order attempt evidence")
)

// Store сохраняет намерения и их состояния (реализация — storage).
type Store interface {
	RecordIntent(ctx context.Context, intent execution.OrderIntent) error
	BeginAttempt(ctx context.Context, link string, previous int64) (storage.TestnetSendAttempt, error)
	ReadAttempts(ctx context.Context, intent execution.OrderIntent) ([]storage.TestnetSendAttempt, error)
	MarkState(ctx context.Context, orderLinkID string, state execution.OrderState) error
	// Acknowledge ставит ACKNOWLEDGED только из PENDING/SENT/UNKNOWN; продвинутое
	// состояние (fills, отмена) не понижается.
	Acknowledge(ctx context.Context, orderLinkID string) error
	// MarkUnknown ставит UNKNOWN только из PENDING/SENT: fill или отмена, сохранённые
	// во время ожидания ответа, не затираются.
	MarkUnknown(ctx context.Context, orderLinkID string) error
}

// Permit проверяет допуск владельца к плану фактически отправляемого намерения.
type Permit interface {
	PermitIntent(ctx context.Context, intent execution.OrderIntent) error
}

// Exchange — Testnet-адаптер. При lookup отрицательный ответ без ошибки допустим
// только для доказанного отсутствия. Неполнота истории возвращается ошибкой.
type Exchange interface {
	CreateMomentumOrder(ctx context.Context, request json.RawMessage) (bybit.OrderAck, error)
	LookupMomentumOrder(ctx context.Context, symbol, orderLinkID string, sentAt time.Time) (bybit.OrderRecord, bool, error)
}

// Dispatcher связывает хранилище, право владельца и биржу.
type Dispatcher struct {
	Store    Store
	Owner    Permit
	Exchange Exchange
	Slippage execution.Slippage
}

// Outcome — итог отправки или сверки; Record заполнен, если заявку нашли на бирже.
type Outcome struct {
	State  execution.OrderState
	Ack    *bybit.OrderAck
	Record *bybit.OrderRecord
}

// Send проверяет допуск для намерения, фиксирует его, помечает SENT и отправляет заявку
// один раз. Любой сбой до отправки возвращает ErrNotSent. Неизвестный исход
// помечается UNKNOWN и сразу сверяется по тому же orderLinkId.
func (d Dispatcher) Send(ctx context.Context, intent execution.OrderIntent) (Outcome, error) {
	body, err := execution.EncodeCreateOrder(intent, d.Slippage)
	if err != nil {
		return Outcome{}, errors.Join(ErrDispatch, ErrNotSent, err)
	}
	return d.sendAttempt(ctx, intent, body, 0)
}

// sendAttempt открывает ровно следующую попытку до обращения к транспорту.
func (d Dispatcher) sendAttempt(ctx context.Context, intent execution.OrderIntent, body json.RawMessage, previous int64) (Outcome, error) {
	if err := d.Owner.PermitIntent(ctx, intent); err != nil {
		return Outcome{}, errors.Join(ErrDispatch, ErrNotSent, err)
	}
	if previous == 0 {
		if err := d.Store.RecordIntent(ctx, intent); err != nil {
			return Outcome{}, errors.Join(ErrDispatch, ErrNotSent, err)
		}
	}
	attempt, err := d.Store.BeginAttempt(ctx, intent.OrderLinkID, previous)
	if err != nil {
		return Outcome{}, errors.Join(ErrDispatch, ErrNotSent, err)
	}
	if attempt.Number != previous+1 || attempt.StartedAt.IsZero() {
		return Outcome{}, errors.Join(ErrDispatch, ErrNotSent, ErrAttemptEvidence)
	}
	if err := d.Owner.PermitIntent(ctx, intent); err != nil {
		return Outcome{State: execution.StateSent}, errors.Join(ErrDispatch, ErrNotSent, err)
	}
	ack, err := d.Exchange.CreateMomentumOrder(ctx, body)
	switch {
	case err == nil:
		return Outcome{State: execution.StateAcknowledged, Ack: &ack}, d.ack(ctx, intent.OrderLinkID)
	case errors.Is(err, bybit.ErrOrderRejected):
		if markErr := d.mark(ctx, intent.OrderLinkID, execution.StateRejected); markErr != nil {
			return Outcome{State: execution.StateRejected}, markErr
		}
		return Outcome{State: execution.StateRejected}, errors.Join(ErrDispatch, err)
	}
	if markErr := d.Store.MarkUnknown(ctx, intent.OrderLinkID); markErr != nil {
		return Outcome{State: execution.StateUnknown}, errors.Join(ErrDispatch, markErr)
	}
	return d.Reconcile(ctx, intent, attempt.StartedAt)
}

// Reconcile сверяет все сохранённые попытки. Ненулевая подсказка sentAt должна
// совпасть с последней попыткой. Найденная запись подтверждает только заявку.
func (d Dispatcher) Reconcile(ctx context.Context, intent execution.OrderIntent, sentAt time.Time) (Outcome, error) {
	outcome, _, err := d.lookupAttempts(ctx, intent, sentAt)
	return outcome, err
}

// Retry использует подтверждённое отсутствие по всем сохранённым попыткам
// и атомарную проверку номера последней попытки и состояния UNKNOWN.
func (d Dispatcher) Retry(ctx context.Context, intent execution.OrderIntent, sentAt time.Time) (Outcome, error) {
	body, err := execution.EncodeCreateOrder(intent, d.Slippage)
	if err != nil {
		return Outcome{}, errors.Join(ErrDispatch, ErrNotSent, err)
	}
	outcome, previous, err := d.lookupAttempts(ctx, intent, sentAt)
	if err != nil || outcome.State != execution.StateUnknown {
		return outcome, err
	}
	return d.sendAttempt(ctx, intent, body, previous)
}

// lookupAttempts привязывает окна поиска к durable-истории точного намерения.
func (d Dispatcher) lookupAttempts(ctx context.Context, intent execution.OrderIntent, hint time.Time) (Outcome, int64, error) {
	unknown := Outcome{State: execution.StateUnknown}
	attempts, err := d.Store.ReadAttempts(ctx, intent)
	if err != nil {
		return unknown, 0, errors.Join(ErrDispatch, err)
	}
	if len(attempts) == 0 || !hint.IsZero() && !hint.Equal(attempts[len(attempts)-1].StartedAt) {
		return unknown, 0, errors.Join(ErrDispatch, ErrAttemptEvidence)
	}
	var matched *bybit.OrderRecord
	var incomplete error
	for i, a := range attempts {
		if a.Number != int64(i+1) || a.StartedAt.IsZero() {
			return unknown, 0, errors.Join(ErrDispatch, ErrAttemptEvidence)
		}
		record, found, err := d.Exchange.LookupMomentumOrder(ctx, intent.Symbol, intent.OrderLinkID, a.StartedAt)
		if err != nil {
			if !errors.Is(err, bybit.ErrOrderAbsenceUnconfirmed) {
				return unknown, 0, errors.Join(ErrDispatch, err)
			}
			incomplete = errors.Join(incomplete, err)
			continue
		}
		if found {
			cmp, err := record.Qty.Cmp(intent.Quantity)
			if err != nil || cmp != 0 || record.OrderID == "" || record.OrderLinkID != intent.OrderLinkID ||
				record.Symbol != intent.Symbol || strings.ToUpper(record.Side) != string(intent.Side) ||
				matched != nil && matched.OrderID != record.OrderID {
				return unknown, 0, errors.Join(ErrDispatch, ErrAttemptEvidence)
			}
			matched = &record
		}
	}
	if matched != nil {
		return Outcome{State: execution.StateAcknowledged, Record: matched}, 0, d.ack(ctx, intent.OrderLinkID)
	}
	if incomplete != nil {
		return unknown, 0, errors.Join(ErrDispatch, incomplete)
	}
	return unknown, attempts[len(attempts)-1].Number, nil
}

// ack сохраняет подтверждение биржи, не понижая продвинутое состояние.
func (d Dispatcher) ack(ctx context.Context, orderLinkID string) error {
	if err := d.Store.Acknowledge(ctx, orderLinkID); err != nil {
		return errors.Join(ErrDispatch, err)
	}
	return nil
}

// mark сохраняет состояние после ответа биржи; сбой не отменяет факт отправки.
func (d Dispatcher) mark(ctx context.Context, orderLinkID string, state execution.OrderState) error {
	if err := d.Store.MarkState(ctx, orderLinkID, state); err != nil {
		return errors.Join(ErrDispatch, err)
	}
	return nil
}

// ResidualAllowed разрешает новую заявку по символу, только если все прежние
// заявки урегулированы: UNKNOWN или ожидающие fills блокируют новый остаток.
// Остаток после урегулированной заявки планируется новой revision TradePlan и
// поэтому получает новый orderLinkId (execution.OrderLinkID зависит от revision).
func ResidualAllowed(previous []execution.Lifecycle) error {
	for _, l := range previous {
		if !l.Settled() {
			return errors.Join(ErrDispatch, ErrResidualBlocked)
		}
	}
	return nil
}
