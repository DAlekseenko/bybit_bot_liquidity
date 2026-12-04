package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/recovery"
	"bybit_bot_liquidity/internal/momentum/storage"
	"bybit_bot_liquidity/internal/momentum/storage/pgtest"
)

// auditTransport имитирует подтверждение UID и пустые завершённые страницы текущего счёта.
type auditTransport struct {
	t          *testing.T
	uid        int
	at         time.Time
	paths      []string
	order      map[string]any
	marketRows map[string][]any
	futurePath string
}

// RoundTrip проверяет Testnet-хост, подпись и все вызовы биржевого reader.
func (f *auditTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != "GET" || r.URL.Host != "api-testnet.bybit.com" || r.Header.Get("X-BAPI-SIGN") == "" {
		f.t.Fatal("неожиданный транспорт")
	}
	f.paths = append(f.paths, r.URL.Path)
	var result any
	switch r.URL.Path {
	case "/v5/user/query-api":
		result = map[string]any{"userID": f.uid}
	case "/v5/order/realtime", "/v5/order/history", "/v5/position/list", "/v5/execution/list", "/v5/account/transaction-log":
		rows := []any{}
		if rowsForPath, ok := f.marketRows[r.URL.Path]; ok && (r.URL.Path != "/v5/execution/list" || r.URL.Query().Get("symbol") == "BTCUSDT") {
			rows = rowsForPath
		}
		if r.URL.Path == "/v5/order/realtime" && f.order != nil {
			rows = append(rows, f.order)
		}
		result = map[string]any{"category": "linear", "list": rows, "nextPageCursor": ""}
	default:
		f.t.Fatal("неожиданный приватный путь", r.URL.Path)
	}
	stamp := f.at
	if r.URL.Path == f.futurePath {
		stamp = stamp.Add(24 * time.Hour)
	}
	wire, err := json.Marshal(map[string]any{"retCode": 0, "time": stamp.UnixMilli(), "result": result})
	if err != nil {
		f.t.Fatal(err)
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(wire))), Header: http.Header{}, Request: r}, nil
}

// auditCheck прерывает тест при ошибке подготовки или чтения проверочного набора.
func auditCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// auditFixture сохраняет проверяемые config, run, план и control в одноразовой БД.
func auditFixture(t *testing.T, enabled bool) (*sql.DB, startupAuditRequest) {
	t.Helper()
	db := testJournal(t)
	ctx := t.Context()
	auditCheck(t, storage.MigrateMomentumPostgres(ctx, db))
	raw, err := os.ReadFile("../../configs/momentum.testnet.example.yaml")
	auditCheck(t, err)
	mode := "HALTED"
	if enabled {
		raw = []byte(strings.Replace(string(raw), "trading_enabled: false", "trading_enabled: true", 1))
		mode = "ACTIVE"
	}
	cfg, err := config.Parse(raw)
	auditCheck(t, err)
	value := cfg.Values()
	now := time.Now().UTC().Truncate(time.Millisecond)
	run, err := storage.CreateOrReadRebalanceRun(ctx, db, storage.RebalanceRunInput{RunID: "audit-run", StrategyID: value.StrategyID, AccountID: value.Testnet.AccountID, ScheduledAt: now, Config: cfg})
	auditCheck(t, err)
	one, err := model.ParseAmount("1")
	auditCheck(t, err)
	snap, err := model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "testnet", AccountID: run.AccountID, ConfigVersion: "v1", CapturedAt: now, Equity: one, Prices: map[string]model.Decimal{"BTCUSDT": one}})
	auditCheck(t, err)
	plan, err := model.NewTradePlan(model.PlanInput{Snapshot: snap, Metadata: model.PlanMetadata{RunID: run.RunID, StrategyID: run.StrategyID, ProfileID: value.Profile, ModelID: value.ModelID, FormulaID: "fixture", ConfigHash: run.ConfigHash, ScheduledAt: now, EquityCutoffAt: now, Revision: 1}, Targets: []model.Target{{Symbol: "BTCUSDT", Quantity: one}}})
	auditCheck(t, err)
	_, err = storage.StorePlanRevision(ctx, db, plan)
	auditCheck(t, err)
	auditCheck(t, pgtest.SeedAuditControl(ctx, db, run.AccountID, run.StrategyID, run.ConfigHash, mode))
	account := bybit.StartupAccountMapping{AccountID: run.AccountID, UID: "42"}
	source := auditSource{Environment: "testnet", Account: account, Reference: "server-receipt-01"}
	return db, startupAuditRequest{Scope: storage.ControlScope{Environment: "testnet", AccountID: run.AccountID, StrategyID: run.StrategyID}, RunID: run.RunID, PlanHash: plan.Hash(), Account: account, Baseline: source, Coverage: source, AsOf: now.Add(-time.Minute), End: now, CoveredFrom: now.Add(-time.Hour), CoveredUntil: now, Positions: map[string]model.Decimal{}, Limits: storage.TestnetFactsLimits{MaxIntents: 10, MaxFills: 10}, MaxPages: 20, MaxRecords: 100}
}

// TestReadTestnetStartupAudit вызывает координатор с реальными readers PostgreSQL и fake HTTP.
func TestReadTestnetStartupAudit(t *testing.T) {
	db, r := auditFixture(t, false)
	for _, mode := range []string{"complete", "foreign-position", "missing-baseline", "wrong-uid", "wrong-baseline", "coverage", "future-server", "future-inventory", "future-history", "stale", "legacy", "stale-plan"} {
		t.Run(mode, func(t *testing.T) {
			req := r
			fake := &auditTransport{t: t, uid: 42, at: req.End}
			client, err := bybit.NewAuthenticatedClient(testnetOrigin, "fake-key", "fake-secret", &http.Client{Transport: fake})
			auditCheck(t, err)
			want := ""
			switch mode {
			case "foreign-position":
				q, _ := model.ParseQty("1")
				req.Positions = map[string]model.Decimal{"XRPUSDT": q}
				want = string(execution.FindingForeignPosition)
			case "missing-baseline":
				req.Positions = nil
				want = "baseline_unverified"
			case "wrong-baseline":
				req.Baseline.Account.UID = "other"
				want = "baseline_unverified"
			case "coverage":
				req.CoveredFrom = req.End
				want = "history_coverage_unverified"
			case "wrong-uid":
				fake.uid = 43
				want = "account_identity_unverified"
			case "stale-plan":
				supersedeAuditPlan(t, db, r)
				want = string(execution.FindingStalePlan)
			case "future-server":
				fake.at = req.End.Add(24 * time.Hour)
				want = "broker_evidence_unavailable"
			case "future-inventory", "future-history":
				fake.futurePath = map[string]string{"future-inventory": "/v5/order/realtime", "future-history": "/v5/account/transaction-log"}[mode]
				want = "broker_evidence_unavailable"
			case "stale":
				req.End = req.AsOf.Add(-time.Hour)
				req.AsOf = req.End.Add(-time.Hour)
				req.CoveredFrom = req.AsOf
				fake.at = req.End
				want = "broker_evidence_stale"
			case "legacy":
				q, _ := model.ParseQty("1")
				link, err := execution.OrderLinkID(r.PlanHash, 1, "BTCUSDT", execution.LegIncrease)
				auditCheck(t, err)
				it := storage.OrderIntent{IntentID: "i", Environment: "testnet", AccountID: r.Account.AccountID, RunID: r.RunID, PlanRevision: 1, PlanHash: r.PlanHash, OrderLinkID: link, Symbol: "BTCUSDT", Side: model.FillBuy, Quantity: q}
				if err := storage.RecordOrderIntent(t.Context(), db, it); err != nil {
					t.Fatal(err)
				}
				if err := storage.SetOrderIntentState(t.Context(), db, "testnet", it.AccountID, link, "SENT"); err != nil {
					t.Fatal(err)
				}
				want = "send_attempt_unverified"
			}
			got := readTestnetStartupAudit(t.Context(), db, client, req)
			if want == "" {
				if got.verifiedPositions == nil || got.verifiedOrders == nil || len(fake.paths) < 5 || len(got.Findings) != 0 || len(got.Repairs) != 0 {
					t.Fatalf("полный аудит %+v, пути %v", got, fake.paths)
				}
			} else if got.verifiedPositions != nil || got.verifiedOrders != nil || len(got.Findings) != 1 || string(got.Findings[0].Kind) != want || len(got.Repairs) != 0 {
				t.Fatalf("аудит %+v, ожидалось %s", got, want)
			}
		})
	}
}

// TestReadAuditLookup сверяет сохранённые времена, полноту выдачи и точный накопленный объём.
func TestReadAuditLookup(t *testing.T) {
	start := time.Unix(1700000000, 0).UTC()
	q, _ := model.ParseQty("2")
	it := execution.StoredIntent{OrderLinkID: "cm-x", Symbol: "BTCUSDT", Side: model.FillBuy, Quantity: q}
	req := startupAuditRequest{AsOf: start, End: start.Add(time.Hour)}
	attempts := []storage.TestnetSendAttempt{{Number: 1, StartedAt: start}, {Number: 2, StartedAt: start.Add(time.Minute)}}
	for _, mode := range []string{"found", "past-attempt", "incomplete-then-found", "absent", "error", "conflict", "underfilled", "unknown", "different-id", "gap", "inventory-missing"} {
		t.Run(mode, func(t *testing.T) {
			j := recovery.StartupJournal{ExpectedFilled: map[string]model.Decimal{"cm-x": q}, OrderIDs: map[string]string{"cm-x": "exchange"}, ActiveOrders: map[string]model.AccountOrder{}}
			a := append([]storage.TestnetSendAttempt(nil), attempts...)
			if mode == "past-attempt" {
				a[0].StartedAt = start.Add(-time.Hour)
			}
			if mode == "gap" {
				a[1].Number = 4
			}
			calls := 0
			lookup := func(_ context.Context, s, l string, at time.Time) (bybit.OrderRecord, bool, error) {
				if s != it.Symbol || l != it.OrderLinkID || !at.Equal(a[calls].StartedAt) {
					t.Fatal("перепутаны границы попыток")
				}
				calls++
				row := bybit.OrderRecord{OrderID: "exchange", OrderLinkID: l, Symbol: s, Side: "Buy", Status: "Filled", Qty: q, CumExecQty: q, CreatedAt: start, UpdatedAt: start.Add(time.Second)}
				switch mode {
				case "incomplete-then-found":
					if calls == 1 {
						return bybit.OrderRecord{}, false, bybit.ErrOrderAbsenceUnconfirmed
					}
				case "absent":
					return bybit.OrderRecord{}, false, nil
				case "error":
					return bybit.OrderRecord{}, false, errors.New("unavailable")
				case "different-id":
					row.OrderID = "other"
				case "underfilled":
					row.CumExecQty = model.Zero()
				case "unknown":
					row.Status = "unknown"
				case "inventory-missing":
					row.Status = "PartiallyFilled"
				case "conflict":
					if calls == 2 {
						row.UpdatedAt = start.Add(time.Minute)
					}
				}
				return row, true, nil
			}
			got, reason := readAuditLookup(t.Context(), lookup, it, a, j, req)
			if mode == "found" || mode == "past-attempt" || mode == "incomplete-then-found" {
				if calls != 2 || !got.Found || reason != "" {
					t.Fatalf("lookup %+v %s", got, reason)
				}
			} else if got.Found || reason == "" {
				t.Fatal("принято противоречивое свидетельство")
			}
		})
	}
}

// TestReadTestnetStartupAuditRepair читает настоящую попытку и сохраняет предложение ACK без изменения БД.
func TestReadTestnetStartupAuditRepair(t *testing.T) {
	db, r := auditFixture(t, false)
	ctx := t.Context()
	link, err := execution.OrderLinkID(r.PlanHash, 1, "BTCUSDT", execution.LegIncrease)
	auditCheck(t, err)
	q, _ := model.ParseQty("1")
	it := storage.OrderIntent{IntentID: "sent", Environment: r.Scope.Environment, AccountID: r.Account.AccountID, RunID: r.RunID, PlanRevision: 1, PlanHash: r.PlanHash, OrderLinkID: link, Symbol: "BTCUSDT", Side: model.FillBuy, Quantity: q}
	if err := storage.RecordOrderIntent(ctx, db, it); err != nil {
		t.Fatal(err)
	}
	a, err := storage.BeginTestnetSendAttempt(ctx, db, it.Environment, it.AccountID, link, 0)
	auditCheck(t, err)
	r.End = a.StartedAt.Truncate(time.Millisecond).Add(time.Millisecond)
	r.CoveredUntil = r.End
	time.Sleep(time.Until(r.End))
	stamp := strconv.FormatInt(a.StartedAt.UnixMilli(), 10)
	fake := &auditTransport{t: t, uid: 42, at: r.End, order: map[string]any{"orderId": "exchange", "orderLinkId": link, "symbol": it.Symbol, "side": "Buy", "positionIdx": 0, "orderStatus": "New", "qty": "1", "leavesQty": "1", "price": "0", "reduceOnly": false, "closeOnTrigger": false, "cumExecQty": "0", "createdTime": stamp, "updatedTime": stamp}}
	client, err := bybit.NewAuthenticatedClient(testnetOrigin, "fake-key", "fake-secret", &http.Client{Transport: fake})
	auditCheck(t, err)
	got := readTestnetStartupAudit(ctx, db, client, r)
	if got.verifiedPositions != nil || got.verifiedOrders != nil || len(got.Findings) != 0 || len(got.Repairs) != 1 || got.Repairs[0].State != execution.StateAcknowledged || got.Repairs[0].OrderLinkID != link {
		t.Fatalf("предложение восстановления %+v", got)
	}
	facts, err := storage.ReadTestnetAccountFacts(ctx, db, r.Scope, r.RunID, r.Limits)
	if err != nil || len(facts.Intents) != 1 || facts.Intents[0].OrderLinkID != link || facts.Intents[0].State != "SENT" {
		t.Fatalf("аудит изменил intent: %+v %v", facts.Intents, err)
	}
}

// supersedeAuditPlan публикует вторую проверяемую ревизию того же запуска в тестовой БД.
func supersedeAuditPlan(t *testing.T, db *sql.DB, r startupAuditRequest) string {
	t.Helper()
	old, err := storage.ReadPlanRevision(t.Context(), db, r.RunID, 1)
	auditCheck(t, err)
	meta := old.Plan.Metadata()
	meta.Revision, meta.PreviousHash = 2, old.Plan.Hash()
	next, err := model.NewTradePlan(model.PlanInput{Metadata: meta, Snapshot: old.Plan.Snapshot(), Targets: old.Plan.Targets()})
	auditCheck(t, err)
	if _, err = storage.StorePlanRevision(t.Context(), db, next); err != nil {
		t.Fatal(err)
	}
	return next.Hash()
}
