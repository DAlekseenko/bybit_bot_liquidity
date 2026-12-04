package main

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	orderdispatch "bybit_bot_liquidity/internal/momentum/dispatch"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
	"bybit_bot_liquidity/internal/momentum/storage/pgtest"
)

// changedAttemptStore меняет условия между durable-попыткой и проверкой непосредственно перед POST.
type changedAttemptStore struct {
	orderdispatch.DBStore
	change func()
}

// BeginAttempt выполняет изменение после подтверждённой записи времени попытки.
func (s changedAttemptStore) BeginAttempt(ctx context.Context, link string, previous int64) (storage.TestnetSendAttempt, error) {
	a, err := s.DBStore.BeginAttempt(ctx, link, previous)
	if err == nil {
		s.change()
	}
	return a, err
}

// TestDispatchRequiresRecoveredPlan проверяет реальные журнал, startup и обе проверки диспетчера перед POST.
func TestDispatchRequiresRecoveredPlan(t *testing.T) {
	for _, mode := range []string{"ok", "halt", "new-audit", "new-plan", "lost", "completed", "failed", "skipped", "completed-before", "incomplete-schema", "wrong-checksum"} {
		t.Run(mode, func(t *testing.T) {
			db, r := auditFixture(t, true)
			ctx := t.Context()
			b, err := storage.ReadTestnetRunBinding(ctx, db, r.Scope, r.RunID)
			auditCheck(t, err)
			id := storage.OwnerIdentity{Environment: "testnet", AccountID: r.Scope.AccountID, StrategyID: r.Scope.StrategyID, SessionID: "permit", Host: "test", ProcessID: 1}
			o, err := storage.AcquireExecutionOwner(ctx, db, id, time.Now().UTC())
			auditCheck(t, err)
			defer func() { _ = o.Release(ctx, time.Now().UTC()) }()
			a := storage.TestnetPlanApproval{Scope: r.Scope, RunID: r.RunID, PlanHash: r.PlanHash, ConfigHash: b.ConfigHash, ControlRevision: b.Control.Revision, Until: time.Now().Add(time.Minute)}
			auditCheck(t, o.MarkReconciled("unverified"))
			if p, err := storage.NewTestnetPlanPermit(ctx, db, o, a); p != nil || !errors.Is(err, storage.ErrTestnetPlanPermit) {
				t.Fatal("неполная сверка дала право отправки")
			}
			fake := &auditTransport{t: t, uid: 42, at: r.End}
			posts := 0
			h := markHTTP(func(req *http.Request) (*http.Response, error) {
				if req.Method == "POST" {
					posts++
					return nil, context.DeadlineExceeded
				}
				return fake.RoundTrip(req)
			})
			c, err := bybit.NewAuthenticatedClient(testnetOrigin, "fake", "fake", &http.Client{Transport: h})
			auditCheck(t, err)
			refresh := func(context.Context) (startupAuditRequest, error) {
				next := r
				next.End = r.End.Add(time.Millisecond)
				time.Sleep(time.Until(next.End))
				next.CoveredUntil = next.End
				fake.at = next.End
				return next, nil
			}
			if out := recoverTestnetStartup(ctx, db, o, c, r, refresh); !out.Reconciled {
				t.Fatal(out.Audit.Findings)
			}
			for _, invalidate := range []func(*storage.TestnetPlanApproval){
				func(x *storage.TestnetPlanApproval) { x.Scope.AccountID = "other" }, func(x *storage.TestnetPlanApproval) { x.RunID = "other" },
				func(x *storage.TestnetPlanApproval) { x.PlanHash = "other" }, func(x *storage.TestnetPlanApproval) { x.ConfigHash = "other" },
				func(x *storage.TestnetPlanApproval) { x.ControlRevision++ }, func(x *storage.TestnetPlanApproval) { x.Until = time.Time{} },
			} {
				bad := a
				invalidate(&bad)
				if p, err := storage.NewTestnetPlanPermit(ctx, db, o, bad); p != nil || !errors.Is(err, storage.ErrTestnetPlanPermit) {
					t.Fatal("чужая привязка принята")
				}
			}
			p, err := storage.NewTestnetPlanPermit(ctx, db, o, a)
			auditCheck(t, err)
			change := func() {
				switch mode {
				case "halt":
					_, err := storage.AppendRiskTransition(ctx, db, storage.RiskTransition{Scope: r.Scope, ExpectedRevision: b.Control.Revision, Action: "HALT", Reason: "operator test", ConfigHash: b.ConfigHash, OccurredAt: time.Now().UTC(), Events: []storage.RiskEventRecord{{EventID: "halt", Kind: "UNKNOWN_ORDER", Detail: "test"}}})
					auditCheck(t, err)
				case "incomplete-schema", "wrong-checksum":
					auditCheck(t, pgtest.DamageMigrationHistory(ctx, db, mode == "incomplete-schema"))
				case "new-audit":
					s, err := storage.BeginTestnetRecovery(ctx, db, o, r.Scope)
					auditCheck(t, err)
					s.Close()
				case "new-plan":
					supersedeAuditPlan(t, db, r)
				case "completed", "failed", "skipped", "completed-before":
					outcome := storage.RunCompleted
					if mode == "failed" {
						outcome = storage.RunFailed
					}
					if mode == "skipped" {
						outcome = storage.RunSkipped
					}
					_, err := storage.CompleteRebalanceRun(ctx, db, storage.RunCompletion{RunID: r.RunID, PlanHash: r.PlanHash, PlanRevision: 1, Outcome: outcome, Reason: "fixture-terminal"})
					auditCheck(t, err)
				case "lost":
					auditCheck(t, o.Release(ctx, time.Now().UTC()))
				}
			}
			if mode == "completed-before" {
				change()
				if err := p.Permit(ctx); !errors.Is(err, storage.ErrTestnetPlanPermit) {
					t.Fatal("действует допуск к завершённому плану", err)
				}
				if got, err := storage.NewTestnetPlanPermit(ctx, db, o, a); got != nil || !errors.Is(err, storage.ErrTestnetPlanPermit) {
					t.Fatal("выдан новый допуск к завершённому плану", err)
				}
				return
			}
			one := b.Plan.Plan.Targets()[0].Quantity
			link, err := execution.OrderLinkID(r.PlanHash, 1, "BTCUSDT", execution.LegIncrease)
			auditCheck(t, err)
			it := execution.OrderIntent{IntentID: "intent", OrderLinkID: link, Environment: "testnet", AccountID: r.Scope.AccountID, RunID: r.RunID, PlanRevision: 1, PlanHash: r.PlanHash, Symbol: "BTCUSDT", Leg: execution.LegIncrease, Side: model.FillBuy, Quantity: one}
			d := orderdispatch.Dispatcher{Owner: p, Exchange: c, Store: changedAttemptStore{orderdispatch.DBStore{DB: db, Environment: "testnet", AccountID: r.Scope.AccountID}, change}}
			out, err := d.Send(ctx, it)
			if mode == "ok" {
				if posts != 1 || out.State != execution.StateUnknown || !errors.Is(err, bybit.ErrOrderAbsenceUnconfirmed) {
					t.Fatalf("разрешённый POST %d %+v %v", posts, out, err)
				}
			} else if posts != 0 || out.State != execution.StateSent || !errors.Is(err, storage.ErrTestnetPlanPermit) || !errors.Is(err, orderdispatch.ErrNotSent) {
				t.Fatalf("запрет %d %+v %v", posts, out, err)
			}
		})
	}
}
