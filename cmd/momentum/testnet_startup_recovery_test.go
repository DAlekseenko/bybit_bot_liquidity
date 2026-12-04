package main

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
	"bybit_bot_liquidity/internal/momentum/storage/pgtest"
)

// TestRecoverTestnetStartup проверяет исход неизвестной отправки и fill-before-commit на полном пути.
func TestRecoverTestnetStartup(t *testing.T) {
	for _, mode := range []string{"recover", "closed-old-plan", "halted", "unknown", "wrong-uid", "unchanged-cut", "foreign-baseline", "mutated-positions"} {
		t.Run(mode, func(t *testing.T) {
			db, r := auditFixture(t, mode != "halted")
			ctx := t.Context()
			o, err := storage.AcquireExecutionOwner(ctx, db, storage.OwnerIdentity{Environment: "testnet", AccountID: r.Account.AccountID, StrategyID: r.Scope.StrategyID, SessionID: "audit-session", Host: "test", ProcessID: 7}, time.Now().UTC())
			auditCheck(t, err)
			defer o.Release(context.Background(), time.Now().UTC())
			q, _ := model.ParseQty("2")
			link, err := execution.OrderLinkID(r.PlanHash, 1, "BTCUSDT", execution.LegIncrease)
			auditCheck(t, err)
			it := storage.OrderIntent{IntentID: "sent", Environment: "testnet", AccountID: r.Account.AccountID, RunID: r.RunID, PlanRevision: 1, PlanHash: r.PlanHash, OrderLinkID: link, Symbol: "BTCUSDT", Side: model.FillBuy, Quantity: q}
			auditCheck(t, storage.RecordOrderIntent(ctx, db, it))
			a, err := storage.BeginTestnetSendAttempt(ctx, db, it.Environment, it.AccountID, link, 0)
			auditCheck(t, err)
			r.End = a.StartedAt.Truncate(time.Millisecond).Add(time.Millisecond)
			time.Sleep(time.Until(r.End))
			r.CoveredUntil = r.End
			stamp := strconv.FormatInt(a.StartedAt.UnixMilli(), 10)
			fake := &auditTransport{t: t, uid: 42, at: r.End, marketRows: map[string][]any{
				"/v5/position/list":           {map[string]any{"positionIdx": 0, "symbol": "BTCUSDT", "side": "Buy", "size": "1", "avgPrice": "10", "markPrice": "10", "leverage": "1", "positionIM": "10", "autoAddMargin": 0, "positionStatus": "Normal", "updatedTime": stamp}},
				"/v5/execution/list":          {map[string]string{"execId": "fill", "execType": "Trade", "execTime": stamp, "execPrice": "10", "execQty": "1", "execFee": "0.01", "symbol": "BTCUSDT", "side": "Buy", "orderId": "broker", "orderLinkId": link}},
				"/v5/account/transaction-log": {map[string]string{"id": "tx", "type": "TRADE", "currency": "USDT", "tradeId": "fill", "symbol": "BTCUSDT", "orderLinkId": link, "transactionTime": stamp, "fee": "0.01", "cashFlow": "0", "change": "-0.01"}},
			}, order: map[string]any{"orderId": "broker", "orderLinkId": link, "symbol": "BTCUSDT", "side": "Buy", "positionIdx": 0, "orderStatus": "PartiallyFilled", "qty": "2", "leavesQty": "1", "price": "0", "reduceOnly": false, "closeOnTrigger": false, "cumExecQty": "1", "createdTime": stamp, "updatedTime": stamp}}
			if mode == "closed-old-plan" {
				auditCheck(t, storage.SetOrderIntentState(ctx, db, it.Environment, it.AccountID, link, "CANCELLED"))
				r.PlanHash = supersedeAuditPlan(t, db, r)
				fake.order["orderStatus"] = "Cancelled"
				fake.marketRows["/v5/order/history"] = []any{fake.order}
				fake.order = nil
			}
			client, err := bybit.NewAuthenticatedClient(testnetOrigin, "fake-key", "fake-secret", &http.Client{Transport: fake})
			auditCheck(t, err)
			if mode == "unknown" {
				auditCheck(t, pgtest.FailRecoveryFillCommit(ctx, db))
			}
			reads := 0
			refresh := func(context.Context) (startupAuditRequest, error) {
				reads++
				if !errors.Is(o.Permit(ctx), storage.ErrOwnerReconciliationRequired) || !errors.Is(o.MarkReconciled("unverified"), storage.ErrOwnerReconciliationRequired) {
					t.Fatal("преждевременное снятие блокировки")
				}
				if _, err := storage.BeginTestnetRecovery(ctx, db, o, r.Scope); !errors.Is(err, storage.ErrOwnerBusy) {
					t.Fatalf("параллельный recovery: %v", err)
				}
				next := r
				next.End = time.Now().UTC().Truncate(time.Millisecond)
				next.CoveredUntil = next.End
				switch mode {
				case "wrong-uid":
					fake.uid = 99
				case "unchanged-cut":
					next.End = r.End
				case "foreign-baseline":
					next.Baseline.Reference = "changed"
				case "mutated-positions":
					next.Positions["ETHUSDT"] = model.Zero()
				}
				fake.at = next.End
				return next, nil
			}
			got := recoverTestnetStartup(ctx, db, o, client, r, refresh)
			if reads != 1 || got.Reconciled != (mode == "recover" || mode == "closed-old-plan") {
				t.Fatalf("режим %s, сверок %d, итог %+v", mode, reads, got.Audit.Findings)
			}
			if !got.Reconciled && (!errors.Is(o.Permit(ctx), storage.ErrOwnerReconciliationRequired) || len(got.Audit.Findings) == 0) {
				t.Fatal("при расхождении отсутствует блокировка")
			}
			facts, err := storage.ReadTestnetAccountFacts(ctx, db, r.Scope, r.RunID, r.Limits)
			auditCheck(t, err)
			if mode == "unknown" {
				if len(facts.Fills) != 0 || got.Audit.Findings[len(got.Audit.Findings)-1].Kind != "startup_repairs_commit_unknown" {
					t.Fatal("повтор при неизвестном COMMIT")
				}
			} else if len(facts.Fills) != 1 || facts.Fills[0].ExecutionID != "fill" || facts.Fills[0].OrderLinkID != link {
				t.Fatal("подтверждённое исполнение с двумя проводками отсутствует", facts.Fills)
			}
			if got.Reconciled {
				auditCheck(t, o.Permit(ctx))
				r.End, r.CoveredUntil = fake.at, fake.at
				again := recoverTestnetStartup(ctx, db, o, client, r, refresh)
				if !again.Reconciled || len(again.Audit.Repairs) != 0 {
					t.Fatalf("повторный startup: %+v", again.Audit.Findings)
				}
			}
		})
	}
}

// TestTestnetRecoverySessionIsolation проверяет чужой scope и старый handle после повторного захвата.
func TestTestnetRecoverySessionIsolation(t *testing.T) {
	db, r := auditFixture(t, true)
	ctx := t.Context()
	id := storage.OwnerIdentity{Environment: "testnet", AccountID: r.Scope.AccountID, StrategyID: r.Scope.StrategyID, SessionID: "isolated", Host: "test", ProcessID: 1}
	o, err := storage.AcquireExecutionOwner(ctx, db, id, time.Now().UTC())
	auditCheck(t, err)
	defer o.Release(ctx, time.Now().UTC())
	wrong := r.Scope
	wrong.AccountID = "other"
	if _, err := storage.BeginTestnetRecovery(ctx, db, o, wrong); !errors.Is(err, storage.ErrOwnerArgument) {
		t.Fatal("чужая область", err)
	}
	first, err := storage.BeginTestnetRecovery(ctx, db, o, r.Scope)
	auditCheck(t, err)
	first.Close()
	if err := o.MarkReconciled("legacy"); !errors.Is(err, storage.ErrOwnerReconciliationRequired) {
		t.Fatal("общий допуск снял блокировку", err)
	}
	second, err := storage.BeginTestnetRecovery(ctx, db, o, r.Scope)
	auditCheck(t, err)
	defer second.Close()
	proof := storage.TestnetRepairProof{Facts: storage.TestnetAccountFacts{Binding: storage.TestnetRunBinding{Scope: r.Scope}}, Limits: r.Limits}
	if err := first.Complete(ctx, proof, time.Now().UTC()); !errors.Is(err, storage.ErrTestnetRepairsStale) || !errors.Is(o.Permit(ctx), storage.ErrOwnerReconciliationRequired) {
		t.Fatal("старый handle снял блокировку", err)
	}
}
