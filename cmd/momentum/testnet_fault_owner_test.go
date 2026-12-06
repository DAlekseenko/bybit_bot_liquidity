package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	orderdispatch "bybit_bot_liquidity/internal/momentum/dispatch"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
	"bybit_bot_liquidity/internal/momentum/storage/pgtest"
)

// TestTestnetFaultOwner теряет настоящий PostgreSQL backend внутри принятого POST и проверяет сохраняющийся HALT.
func TestTestnetFaultOwner(t *testing.T) {
	db, req := auditFixture(t, true)
	ctx := t.Context()
	other, err := storage.OpenMomentumPostgres(ctx, os.Getenv("MOMENTUM_POSTGRES_DSN"))
	auditCheck(t, err)
	defer other.Close()
	id := storage.OwnerIdentity{Environment: "testnet", AccountID: req.Account.AccountID, StrategyID: req.Scope.StrategyID, SessionID: "first", Host: "fixture", ProcessID: 1}
	old, err := storage.AcquireExecutionOwner(ctx, db, id, time.Now().UTC())
	auditCheck(t, err)
	defer old.Release(ctx, time.Now().UTC())
	id.SessionID = "second"
	var next *storage.ExecutionOwner
	link, err := execution.OrderLinkID(req.PlanHash, 1, "BTCUSDT", execution.LegIncrease)
	auditCheck(t, err)
	binding, err := storage.ReadTestnetRunBinding(ctx, other, req.Scope, req.RunID)
	auditCheck(t, err)
	broker := &faultOrderBroker{auditTransport: auditTransport{t: t, uid: 42, at: req.End, marketRows: map[string][]any{}}, link: link}
	transport := markHTTP(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v5/order/create" {
			return broker.RoundTrip(r)
		}
		_, outcome := broker.RoundTrip(r)
		if _, err := storage.AcquireExecutionOwner(ctx, other, id, time.Now().UTC()); !errors.Is(err, storage.ErrOwnerBusy) {
			t.Fatalf("два владельца во время отправки: %v", err)
		}
		halt, err := storage.AppendRiskTransition(ctx, other, storage.RiskTransition{Scope: req.Scope, ExpectedRevision: binding.Control.Revision, Action: "HALT", Reason: "unknown in-flight opening", ConfigHash: binding.ConfigHash, OccurredAt: time.Now().UTC(), Events: []storage.RiskEventRecord{{EventID: "halt-event", Kind: "UNKNOWN_ORDER", Detail: "in-flight"}}})
		auditCheck(t, err)
		if halt.Mode != "HALTED" {
			t.Fatal("остановка не записана")
		}
		auditCheck(t, pgtest.TerminateOwnerBackend(ctx, other, storage.ExecutionOwnerLockKey(id)))
		if !errors.Is(old.Permit(ctx), storage.ErrOwnerLost) {
			t.Fatal("старый владелец сохранил право")
		}
		next, err = storage.AcquireExecutionOwner(ctx, other, id, time.Now().UTC())
		auditCheck(t, err)
		if !errors.Is(next.Permit(ctx), storage.ErrOwnerReconciliationRequired) {
			t.Fatal("захват без сверки")
		}
		return nil, outcome
	})
	client, err := bybit.NewAuthenticatedClient(testnetOrigin, "fixture", "fixture", &http.Client{Transport: transport})
	auditCheck(t, err)
	refresh := func(context.Context) (startupAuditRequest, error) {
		current := req
		current.End = req.End.Add(time.Millisecond)
		time.Sleep(time.Until(current.End))
		current.CoveredUntil = current.End
		broker.at = current.End
		return current, nil
	}
	if got := recoverTestnetStartup(ctx, db, old, client, req, refresh); !got.Reconciled {
		t.Fatalf("первый старт %v", got.Audit.Findings)
	}
	it := execution.OrderIntent{IntentID: "fault-owner", OrderLinkID: link, Environment: "testnet", AccountID: id.AccountID, RunID: req.RunID, PlanRevision: 1, PlanHash: req.PlanHash, Symbol: "BTCUSDT", Leg: execution.LegIncrease, Side: model.FillBuy, Quantity: binding.Plan.Plan.Targets()[0].Quantity}
	permit, err := storage.NewTestnetPlanPermit(ctx, db, old, storage.TestnetPlanApproval{Scope: req.Scope, RunID: req.RunID,
		PlanHash: req.PlanHash, ConfigHash: binding.ConfigHash, ControlRevision: binding.Control.Revision, Until: time.Now().Add(time.Minute)})
	auditCheck(t, err)
	d := orderdispatch.Dispatcher{Store: orderdispatch.DBStore{DB: db, Environment: "testnet", AccountID: id.AccountID}, Owner: permit, Exchange: client}
	out, err := d.Send(ctx, it)
	if next == nil || out.State != execution.StateUnknown || !errors.Is(err, bybit.ErrOrderAbsenceUnconfirmed) {
		t.Fatalf("исход потери соединения %+v %v", out, err)
	}
	defer func() { auditCheck(t, next.Release(ctx, time.Now().UTC())) }()
	req.End = broker.at.Add(time.Millisecond)
	time.Sleep(time.Until(req.End))
	req.CoveredUntil = req.End
	ts := strconv.FormatInt(broker.at.UnixMilli(), 10)
	broker.at = req.End
	unknown := recoverTestnetStartup(ctx, other, next, client, req, refresh)
	if unknown.Reconciled || len(unknown.Audit.Findings) == 0 {
		t.Fatal("неизвестная заявка не остановила нового владельца")
	}
	broker.marketRows["/v5/order/history"] = []any{map[string]any{"orderId": "bybit-1", "orderLinkId": link, "symbol": "BTCUSDT", "side": "Buy", "orderStatus": "Cancelled", "qty": "1", "cumExecQty": "0", "createdTime": ts, "updatedTime": ts}}
	final := recoverTestnetStartup(ctx, other, next, client, req, refresh)
	if final.Reconciled || len(final.Audit.Findings) != 1 || final.Audit.Findings[0].Kind != "control_or_execution_disabled" || !errors.Is(next.Permit(ctx), storage.ErrOwnerReconciliationRequired) {
		t.Fatalf("HALT после сверки %+v", final.Audit.Findings)
	}
	facts := faultJournal(t, other, req, link)
	control := facts.Binding.Control
	if facts.Intents[0].State != "CANCELLED" || len(facts.Fills) != 0 || broker.postCount != 1 || control.Mode != "HALTED" || control.Revision != 2 {
		t.Fatalf("журнал после смены владельца %+v", facts)
	}
	intent := facts.Intents[0]
	row, found, err := client.LookupMomentumOrder(ctx, intent.Symbol, intent.OrderLinkID, intent.CreatedAt)
	auditCheck(t, err)
	if !found || len(req.Positions) != 0 {
		t.Fatal("для сценария нужен подтверждённый терминал и нулевой начальный остаток")
	}
	life, err := execution.NewLifecycle(intent.OrderLinkID, intent.Quantity)
	auditCheck(t, err)
	life, _, err = life.Apply(execution.Evidence{Kind: execution.EvidenceStatus, OrderID: row.OrderID, Status: row.Status, CumExecQty: row.CumExecQty})
	auditCheck(t, err)
	in := execution.CloseAllInput{Halted: true, Now: time.Now().UTC(), MaxAge: time.Minute, Namespace: "cm-", Symbols: facts.Binding.Config.Values().Symbols,
		Ledger: facts.NetFilledQty, Openings: []execution.Lifecycle{life}, Closes: map[string]execution.Lifecycle{}}
	broker.marketRows["/v5/position/list"] = []any{map[string]any{"size": "unavailable"}}
	in.Inventory, err = client.GetMomentumAccountInventory(ctx)
	if err == nil || execution.NextCloseAll(in).Phase != execution.CloseAllBlocked {
		t.Fatal("повреждённый инвентарь принят за ноль")
	}
	delete(broker.marketRows, "/v5/position/list")
	in.Inventory, err = client.GetMomentumAccountInventory(ctx)
	auditCheck(t, err)
	if got := execution.NextCloseAll(in); got.Phase != execution.CloseAllClosed {
		t.Fatalf("подтверждённое закрытие %+v", got)
	}
	missing, err := storage.ReadTestnetAccountFacts(ctx, nil, req.Scope, req.RunID, req.Limits)
	in.Ledger = missing.NetFilledQty
	if err == nil || execution.NextCloseAll(in).Phase != execution.CloseAllBlocked {
		t.Fatal("недоступная БД принята за пустой ledger")
	}
}

// TestTestnetHaltedLateFill восстанавливает позднее исполнение через CLI и сохраняет остановку.
func TestTestnetHaltedLateFill(t *testing.T) {
	db, market, args := weeklyRunFixture(t)
	ctx := t.Context()
	stopped := errors.New("остановка после принятого POST")
	rt := paperRuntime{now: time.Now, transport: market, weeklySource: market, wait: func(context.Context, time.Duration) error { return stopped }}
	invoke := func() error {
		return dispatch(ctx, append([]string{"testnet", "run"}, args...), io.Discard, rt)
	}
	if err := invoke(); !errors.Is(err, stopped) || len(market.sent) != 1 {
		t.Fatal("первый шаг", err, market.sent)
	}
	state, err := storage.AppendRiskTransition(ctx, db, storage.RiskTransition{
		Scope: market.req.Scope, ExpectedRevision: 1, Action: "HALT", Reason: "ожидание исполнения",
		ConfigHash: args[7], OccurredAt: time.Now().UTC(),
		Events: []storage.RiskEventRecord{{EventID: "late-fill", Kind: "UNKNOWN_ORDER", Detail: "сверка"}},
	})
	if err != nil || state.Mode != "HALTED" || state.Revision != 2 {
		t.Fatal("остановка", state, err)
	}
	before := market.calls
	if err := invoke(); err == nil || market.calls != before {
		t.Fatal("устаревшая ревизия", err, market.calls)
	}
	args[9] = strconv.FormatUint(state.Revision, 10)
	for range 2 {
		err := invoke()
		if err == nil || !strings.Contains(err.Error(), "control_or_execution_disabled") || len(market.sent) != 1 {
			t.Fatal("запрет после сверки", err, market.sent)
		}
	}
	order := market.sent[0]
	facts := faultJournal(t, db, market.req, order.OrderLinkID)
	if len(facts.Fills) != 1 || facts.Intents[0].State != "FILLED" || facts.Binding.Control != state {
		t.Fatalf("журнал после повторной сверки %+v", facts)
	}
	// Reader сверяет FILL и FEE с qty × price и комиссией: продажа даёт +1 и −0.01 USDT.
	f := facts.Fills[0]
	one, _ := model.ParseQty("1")
	fee, _ := model.ParseAmount("0.01")
	if f.OrderLinkID != order.OrderLinkID || f.Symbol != order.Symbol || f.ExecutionID != "f0" || f.Side != model.FillSell ||
		!auditEqual(f.Quantity, one) || !auditEqual(f.ExecutionPrice, one) || !auditEqual(f.FeeUSDT, fee) {
		t.Fatalf("исполнение и проводки %+v", f)
	}
}

// faultJournal проверяет одну попытку указанной заявки и отсутствие терминального итога недели.
func faultJournal(t *testing.T, db *sql.DB, r startupAuditRequest, link string) storage.TestnetAccountFacts {
	t.Helper()
	ctx := t.Context()
	facts, err := storage.ReadTestnetAccountFacts(ctx, db, r.Scope, r.RunID, r.Limits)
	auditCheck(t, err)
	attempts, err := storage.ReadTestnetSendAttempts(ctx, db, r.Scope.Environment, r.Scope.AccountID, link)
	auditCheck(t, err)
	_, terminal, err := storage.ReadRunCompletion(ctx, db, r.RunID)
	auditCheck(t, err)
	if terminal || len(facts.Intents) != 1 || facts.Intents[0].OrderLinkID != link || len(attempts) != 1 || attempts[0].Number != 1 || attempts[0].StartedAt.IsZero() {
		t.Fatalf("терминал %v, intents %v, попытки %v", terminal, facts.Intents, attempts)
	}
	return facts
}
