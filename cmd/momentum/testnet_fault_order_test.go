package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	orderdispatch "bybit_bot_liquidity/internal/momentum/dispatch"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// faultOrderBroker принимает запрос, теряет ответ и с задержкой показывает исполнение и отмену остатка.
type faultOrderBroker struct {
	auditTransport
	link      string
	postCount int
}

// RoundTrip теряет ответ после приёма единственной заявки, остальные запросы обслуживает имитатор истории.
func (b *faultOrderBroker) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path != "/v5/order/create" {
		return b.auditTransport.RoundTrip(r)
	}
	var wire struct {
		OrderLinkID string
		Qty         string
	}
	if r.URL.Host != "api-testnet.bybit.com" || r.Method != "POST" || r.Header.Get("X-BAPI-SIGN") == "" || json.NewDecoder(r.Body).Decode(&wire) != nil || wire.OrderLinkID != b.link || wire.Qty != "1" {
		b.t.Fatal("неверная заявка")
	}
	b.postCount++
	b.at = time.Now().UTC().Truncate(time.Millisecond)
	return nil, context.DeadlineExceeded
}

// TestTestnetOrderFaults подтверждает один частичный fill после потери ответа, поздней истории и рестарта.
func TestTestnetOrderFaults(t *testing.T) {
	db, req := auditFixture(t, true)
	ctx := t.Context()
	link, err := execution.OrderLinkID(req.PlanHash, 1, "BTCUSDT", execution.LegIncrease)
	auditCheck(t, err)
	q, err := model.ParseQty("1")
	auditCheck(t, err)
	intent := execution.OrderIntent{IntentID: "fault-intent", OrderLinkID: link, Environment: "testnet", AccountID: req.Account.AccountID, RunID: req.RunID, PlanRevision: 1, PlanHash: req.PlanHash, Symbol: "BTCUSDT", Leg: execution.LegIncrease, Side: model.FillBuy, Quantity: q}
	broker := &faultOrderBroker{auditTransport: auditTransport{t: t, uid: 42, marketRows: map[string][]any{}}, link: link}
	client, err := bybit.NewAuthenticatedClient(testnetOrigin, "fixture", "fixture", &http.Client{Transport: broker})
	auditCheck(t, err)
	openOwner := func(pool *sql.DB, id string) *storage.ExecutionOwner {
		t.Helper()
		o, err := storage.AcquireExecutionOwner(ctx, pool, storage.OwnerIdentity{Environment: "testnet", AccountID: req.Account.AccountID, StrategyID: req.Scope.StrategyID, SessionID: id, Host: "test", ProcessID: 1}, time.Now().UTC())
		auditCheck(t, err)
		return o
	}
	refresh := func(context.Context) (startupAuditRequest, error) {
		next := req
		next.End = req.End.Add(time.Millisecond)
		time.Sleep(time.Until(next.End))
		next.CoveredUntil = next.End
		broker.at = next.End
		return next, nil
	}
	broker.at = req.End
	old := openOwner(db, "first")
	ready := recoverTestnetStartup(ctx, db, old, client, req, refresh)
	if !ready.Reconciled {
		t.Fatalf("первоначальная сверка %+v", ready.Audit.Findings)
	}
	binding := ready.Audit.facts.Binding
	approval := storage.TestnetPlanApproval{Scope: req.Scope, RunID: req.RunID, PlanHash: req.PlanHash,
		ConfigHash: binding.ConfigHash, ControlRevision: binding.Control.Revision, Until: time.Now().Add(time.Minute)}
	permit, err := storage.NewTestnetPlanPermit(ctx, db, old, approval)
	auditCheck(t, err)
	d := orderdispatch.Dispatcher{Store: orderdispatch.DBStore{DB: db, Environment: "testnet", AccountID: req.Account.AccountID}, Owner: permit, Exchange: client}
	out, err := d.Send(ctx, intent)
	if out.State != execution.StateUnknown || !errors.Is(err, bybit.ErrOrderAbsenceUnconfirmed) || broker.postCount != 1 {
		t.Fatalf("отправка %+v %v, POST=%d", out, err, broker.postCount)
	}
	auditCheck(t, old.Release(ctx, time.Now().UTC()))
	auditCheck(t, db.Close())
	reopen := func() *sql.DB {
		t.Helper()
		pool, err := storage.OpenMomentumPostgres(ctx, os.Getenv("MOMENTUM_POSTGRES_DSN"))
		auditCheck(t, err)
		t.Cleanup(func() { _ = pool.Close() })
		return pool
	}
	pool := reopen()
	owner := openOwner(pool, "restart")
	defer func() { auditCheck(t, owner.Release(ctx, time.Now().UTC())) }()
	d.Store = orderdispatch.DBStore{DB: pool, Environment: "testnet", AccountID: req.Account.AccountID}
	if _, err := storage.NewTestnetPlanPermit(ctx, pool, owner, approval); !errors.Is(err, storage.ErrTestnetPlanPermit) {
		t.Fatal("владелец получил допуск до сверки", err)
	}
	if err := permit.Permit(ctx); err == nil {
		t.Fatal("допуск завершённой сессии остался действующим")
	}
	out, err = d.Retry(ctx, intent, time.Time{})
	if out.State != execution.StateUnknown || !errors.Is(err, bybit.ErrOrderAbsenceUnconfirmed) || broker.postCount != 1 {
		t.Fatalf("повтор %+v %v, POST=%d", out, err, broker.postCount)
	}
	ts := strconv.FormatInt(broker.at.UnixMilli(), 10)
	broker.marketRows["/v5/order/history"] = []any{map[string]any{"orderId": "bybit-1", "orderLinkId": link, "symbol": "BTCUSDT", "side": "Buy", "orderStatus": "PartiallyFilledCanceled", "qty": "1", "cumExecQty": "0.4", "createdTime": ts, "updatedTime": ts}}
	broker.marketRows["/v5/position/list"] = []any{map[string]any{"symbol": "BTCUSDT", "positionIdx": 0, "side": "Buy", "size": "0.4", "avgPrice": "10", "markPrice": "10", "leverage": "1", "positionIM": "4", "autoAddMargin": 0, "positionStatus": "Normal", "updatedTime": ts}}
	req.End = broker.at.Add(time.Millisecond)
	time.Sleep(time.Until(req.End))
	req.CoveredUntil = req.End
	broker.at = req.End
	delayed := recoverTestnetStartup(ctx, pool, owner, client, req, refresh)
	if delayed.Reconciled || len(delayed.Audit.Findings) == 0 || len(delayed.Audit.Repairs) != 0 || !errors.Is(owner.Permit(ctx), storage.ErrOwnerReconciliationRequired) {
		t.Fatalf("запоздалый fill %+v", delayed.Audit.Findings)
	}
	fill := map[string]any{"orderId": "bybit-1", "orderLinkId": link, "symbol": "BTCUSDT", "side": "Buy", "execId": "exec-1", "execType": "Trade", "execQty": "0.4", "execPrice": "10", "execFee": "0.003", "execTime": ts}
	broker.marketRows["/v5/execution/list"] = []any{fill, fill}
	broker.marketRows["/v5/account/transaction-log"] = []any{map[string]any{"id": "tx-1", "symbol": "BTCUSDT", "type": "TRADE", "transactionTime": ts, "cashFlow": "0", "fee": "0.003", "funding": "0", "change": "-0.003", "currency": "USDT", "tradeId": "exec-1", "orderLinkId": link}}
	recovered := recoverTestnetStartup(ctx, pool, owner, client, req, refresh)
	if !recovered.Reconciled || len(recovered.Audit.Repairs) != 0 {
		t.Fatalf("восстановление %+v", recovered.Audit.Findings)
	}
	_, err = storage.NewTestnetPlanPermit(ctx, pool, owner, approval)
	auditCheck(t, err)
	req.End = broker.at
	req.CoveredUntil = req.End
	finalDB := reopen()
	again := readTestnetStartupAudit(ctx, finalDB, client, req)
	if len(again.Findings) != 0 || len(again.Repairs) != 0 || broker.postCount != 1 {
		t.Fatalf("повторная сверка %+v %+v %d", again.Findings, again.Repairs, broker.postCount)
	}
	attempts, err := storage.ReadTestnetSendAttempts(ctx, finalDB, req.Scope.Environment, req.Scope.AccountID, link)
	auditCheck(t, err)
	facts := again.facts
	if len(attempts) != 1 || len(facts.Intents) != 1 || facts.Intents[0].State != "CANCELLED" || len(facts.Fills) != 1 {
		t.Fatal("состав журнала после рестарта", attempts, facts)
	}
	f := facts.Fills[0]
	if f.ExecutionID != "exec-1" || f.OrderLinkID != link || f.Side != model.FillBuy || !auditEqual(f.Quantity, weeklyQty(t, "0.4")) ||
		!auditEqual(f.ExecutionPrice, weeklyQty(t, "10")) || !auditEqual(f.FeeUSDT, weeklyQty(t, "0.003")) || !auditEqual(facts.Intents[0].FilledQuantity, f.Quantity) {
		t.Fatal("факты частичного исполнения расходятся", f, facts.Intents[0])
	}
}
