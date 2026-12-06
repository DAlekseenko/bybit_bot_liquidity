package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
	"bybit_bot_liquidity/internal/momentum/storage/pgtest"
)

// weeklyMarket хранит только факты имитатора выделенного счёта.
type weeklyMarket struct {
	t     *testing.T
	req   startupAuditRequest
	at    time.Time
	sent  []weeklyTrade
	calls int
}
type weeklyTrade struct {
	Symbol, Side, OrderLinkID, Qty, SlippageToleranceType, SlippageTolerance string
	ReduceOnly                                                               bool
	at                                                                       time.Time
}

// Audit выдаёт проверенную независимую границу после предыдущего наблюдения.
func (m *weeklyMarket) Audit(ctx context.Context, a storage.TestnetPlanApproval, account bybit.StartupAccountMapping) (startupAuditRequest, error) {
	q := m.req
	next := time.Now().UTC().Truncate(time.Millisecond)
	for !next.After(m.at) {
		time.Sleep(time.Millisecond)
		next = time.Now().UTC().Truncate(time.Millisecond)
	}
	m.at, q.End, q.CoveredUntil = next, next, next
	return q, nil
}

// Equity возвращает полный журнал денежных событий, fills и marks на общий cutoff.
func (m *weeklyMarket) Equity(ctx context.Context, a storage.TestnetPlanApproval, account bybit.StartupAccountMapping, from, until time.Time) (execution.EquityWindow, auditSource, error) {
	w := execution.EquityWindow{From: from, Until: until, Cash: []execution.LedgerEntry{}, Fills: []model.ConfirmedFill{}, Marks: map[string]execution.MarkObservation{}}
	for _, s := range []string{"BTCUSDT", "ETHUSDT", "HYPEUSDT"} {
		w.Marks[s] = execution.MarkObservation{Time: until, Price: weeklyQty(m.t, "1")}
	}
	for i, x := range m.sent {
		side := model.FillSide(strings.ToUpper(x.Side))
		w.Fills = append(w.Fills, model.ConfirmedFill{ExecutionID: fmt.Sprint("f", i), Symbol: x.Symbol, Side: side, ExecutedAt: x.at, Quantity: weeklyQty(m.t, x.Qty), ExecutionPrice: weeklyQty(m.t, "1"), FeeUSDT: weeklyQty(m.t, "0.01")})
	}
	return w, m.req.Coverage, nil
}

// RoundTrip обслуживает только закреплённый Testnet, подписанные запросы и две ожидаемые рыночные заявки.
func (m *weeklyMarket) RoundTrip(r *http.Request) (*http.Response, error) {
	t := m.t
	t.Helper()
	m.calls++
	if r.URL.Host != "api-testnet.bybit.com" {
		t.Fatal("unexpected origin", r.URL.Host)
	}
	path, s := r.URL.Path, r.URL.Query().Get("symbol")
	if !strings.HasPrefix(path, "/v5/market/") && r.Header.Get("X-BAPI-SIGN") == "" {
		t.Fatal("unsigned private request", path)
	}
	rows := []any{}
	result := map[string]any{"category": "linear", "nextPageCursor": ""}
	if r.Method == "POST" {
		var x weeklyTrade
		if path != "/v5/order/create" || json.NewDecoder(r.Body).Decode(&x) != nil || x.SlippageToleranceType != "Percent" || x.SlippageTolerance != "0.5" || x.Qty != "1" || x.OrderLinkID == "" {
			t.Fatal("bad order", x)
		}
		if len(m.sent) == 0 && (x.Symbol != "BTCUSDT" || x.Side != "Sell" || !x.ReduceOnly) || len(m.sent) == 1 && (x.Symbol != "ETHUSDT" || x.Side != "Buy" || x.ReduceOnly) || len(m.sent) > 1 {
			t.Fatal("out of phase", x)
		}
		x.at = time.Now().UTC().Truncate(time.Millisecond)
		result = map[string]any{"orderId": fmt.Sprint("order", len(m.sent)), "orderLinkId": x.OrderLinkID}
		m.sent = append(m.sent, x)
	} else if r.Method == "GET" {
		switch path {
		case "/v5/user/query-api":
			result = map[string]any{"userID": 42}
		case "/v5/account/info":
			result = map[string]any{"unifiedMarginStatus": 5, "marginMode": "ISOLATED_MARGIN", "updatedTime": "1700000000000"}
		case "/v5/account/wallet-balance":
			equity := []string{"3.006", "2.996", "2.986"}[len(m.sent)]
			rows = append(rows, map[string]any{"accountType": "UNIFIED", "coin": []any{map[string]string{"coin": "USDT", "equity": equity, "walletBalance": equity, "totalPositionIM": "0", "totalOrderIM": "0", "locked": "0", "bonus": "0", "borrowAmount": "0", "spotBorrow": "0"}}})
		case "/v5/market/instruments-info":
			rows = append(rows, map[string]any{"symbol": s, "status": "Trading", "contractType": "LinearPerpetual", "quoteCoin": "USDT", "settleCoin": "USDT", "lotSizeFilter": map[string]string{"qtyStep": "0.01", "minOrderQty": "0.01", "maxMktOrderQty": "1000", "minNotionalValue": "0"}})
		case "/v5/market/tickers":
			rows = append(rows, map[string]string{"symbol": s, "markPrice": "1"})
		case "/v5/position/list":
			for _, symbol := range []string{"BTCUSDT", "ETHUSDT", "HYPEUSDT"} {
				if s != "" && s != symbol {
					continue
				}
				side, qty := "", "0"
				if symbol == "BTCUSDT" && len(m.sent) == 0 || symbol == "ETHUSDT" && len(m.sent) == 2 {
					side, qty = "Buy", "1"
				}
				if s == "" && side == "" {
					continue
				}
				rows = append(rows, map[string]any{"positionIdx": 0, "symbol": symbol, "side": side, "size": qty, "avgPrice": "1", "markPrice": "1", "leverage": "1", "positionIM": "0", "autoAddMargin": 0, "positionStatus": "Normal", "updatedTime": strconv.FormatInt(m.at.UnixMilli(), 10)})
			}
		case "/v5/execution/list", "/v5/account/transaction-log", "/v5/order/realtime", "/v5/order/history":
			for i, x := range m.sent {
				if s != "" && s != x.Symbol {
					continue
				}
				id, fill, stamp := fmt.Sprint("order", i), fmt.Sprint("f", i), strconv.FormatInt(x.at.UnixMilli(), 10)
				switch path {
				case "/v5/execution/list":
					rows = append(rows, map[string]string{"execId": fill, "execType": "Trade", "execTime": stamp, "execPrice": "1", "execQty": "1", "execFee": "0.01", "symbol": x.Symbol, "side": x.Side, "orderId": id, "orderLinkId": x.OrderLinkID})
				case "/v5/account/transaction-log":
					rows = append(rows, map[string]string{"id": "tx" + fill, "type": "TRADE", "currency": "USDT", "tradeId": fill, "symbol": x.Symbol, "orderLinkId": x.OrderLinkID, "transactionTime": stamp, "cashFlow": "0", "fee": "0.01", "change": "-0.01"})
				case "/v5/order/history":
					if r.URL.Query().Get("orderLinkId") == x.OrderLinkID {
						rows = append(rows, map[string]any{"orderId": id, "orderLinkId": x.OrderLinkID, "symbol": x.Symbol, "side": x.Side, "orderStatus": "Filled", "qty": "1", "cumExecQty": "1", "reduceOnly": x.ReduceOnly, "createdTime": stamp, "updatedTime": stamp})
					}
				}
			}
		default:
			t.Fatalf("unexpected path %s", path)
		}
		result["list"] = rows
	} else {
		t.Fatal(r.Method)
	}
	wire, err := json.Marshal(map[string]any{"retCode": 0, "result": result, "time": m.at.UnixMilli()})
	if err != nil {
		t.Fatal(err)
	}
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(wire)), Request: r}, nil
}

// weeklyRunFixture собирает сигналы и рассчитывает план D-01 через штатные команды на пустом журнале.
func weeklyRunFixture(t *testing.T) (*sql.DB, *weeklyMarket, []string) {
	t.Helper()
	db := testJournal(t)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("MOMENTUM_TESTNET_ACCOUNT_UID", "42")
	t.Setenv("MOMENTUM_TESTNET_API_KEY", "fixture")
	t.Setenv("MOMENTUM_TESTNET_API_SECRET", "fixture")
	raw, err := os.ReadFile("../../configs/momentum.testnet.example.yaml")
	check(err)
	raw = bytes.Replace(raw, []byte("trading_enabled: false"), []byte("trading_enabled: true"), 1)
	path := filepath.Join(t.TempDir(), "testnet.yaml")
	check(os.WriteFile(path, raw, 0600))
	cfg, err := config.Parse(raw)
	check(err)
	v := cfg.Values()
	a := bybit.StartupAccountMapping{AccountID: v.Testnet.AccountID, UID: "42"}
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	monday := day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
	public := &cliMarket{T: t, now: monday.Add(time.Second), rising: "ETHUSDT"}
	rt := paperRuntime{now: time.Now, transport: public}
	var out bytes.Buffer
	check(dispatch(ctx, []string{"collect-once", "-config", path, "-timeout", "30s"}, &out, rt))
	var sig success
	check(json.Unmarshal(out.Bytes(), &sig))
	m := &weeklyMarket{t: t, at: now.Truncate(time.Millisecond)}
	rt.transport = m
	out.Reset()
	check(dispatch(ctx, []string{"testnet", "prepare", "-config", path, "-signals", sig.BatchHash, "-scheduled", monday.Format(time.RFC3339), "-fee-rate", "0.001", "-window", "168h", "-timeout", "30s"}, &out, rt))
	var plan preparedTestnetPlan
	check(json.Unmarshal(out.Bytes(), &plan))
	if public.calls != 4 || plan.Existing || plan.Source != sig.BatchHash || len(m.sent) != 0 || plan.Targets["BTCUSDT"] != "0" || plan.Targets["ETHUSDT"] != "1" || plan.Targets["HYPEUSDT"] != "0" {
		t.Fatal("неверные источники или цели D-01", sig, plan, m.sent)
	}
	scope := storage.ControlScope{Environment: "testnet", AccountID: a.AccountID, StrategyID: v.StrategyID}
	if _, err := storage.LatestControlState(ctx, db, scope); !errors.Is(err, storage.ErrControlAbsent) {
		t.Fatal("неожиданное управление после подготовки", err)
	}
	// Авторизация исходного счёта и активности явно задаётся фикстурой независимо от плана.
	check(pgtest.SeedAuditControl(ctx, db, a.AccountID, v.StrategyID, plan.ConfigHash, "ACTIVE"))
	baseline := auditSource{Environment: "testnet", Account: a, Reference: "test-only-initial-positions"}
	coverage := auditSource{Environment: "testnet", Account: a, Reference: "test-only-complete-ledger"}
	pos := map[string]model.Decimal{"BTCUSDT": weeklyQty(t, "1"), "ETHUSDT": model.Zero(), "HYPEUSDT": model.Zero()}
	m.req = startupAuditRequest{Scope: scope, RunID: plan.RunID, PlanHash: plan.PlanHash, Account: a, Baseline: baseline, Coverage: coverage, Positions: pos, AsOf: plan.Cutoff, CoveredFrom: plan.Cutoff, Limits: storage.TestnetFactsLimits{MaxIntents: 10, MaxFills: 20}, MaxPages: 20, MaxRecords: 50}
	return db, m, []string{"-config", path, "-run", plan.RunID, "-plan-hash", plan.PlanHash, "-config-hash", plan.ConfigHash, "-control-revision", "1", "-account", a.AccountID, "-strategy", v.StrategyID, "-until", now.Add(time.Minute).Format(time.RFC3339Nano), "-approve-send"}
}

// TestTestnetWeeklyMonday проводит две фазы через настоящий dispatcher и повторяет неизменённый план после рестарта.
func TestTestnetWeeklyMonday(t *testing.T) {
	db, m, args := weeklyRunFixture(t)
	var out bytes.Buffer
	rt := paperRuntime{now: time.Now, transport: m, wait: func(context.Context, time.Duration) error { return nil }}
	invoke := func(a []string, source weeklySource) error {
		rt.weeklySource = source
		return dispatch(t.Context(), append([]string{"testnet", "run"}, a...), &out, rt)
	}
	if err := invoke(append(slices.Clone(args), "-approve-send"), m); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatal("duplicate approval", err)
	}
	t.Run("default source unavailable", func(t *testing.T) {
		t.Setenv("MOMENTUM_POSTGRES_DSN", "unavailable")
		if err := run(append([]string{"testnet", "run"}, args...), &out, m); err == nil || !strings.Contains(err.Error(), "baseline/coverage unverified") || !strings.Contains(err.Error(), "cannot open Testnet execution journal") || len(m.sent) != 0 {
			t.Fatal(err)
		}
	})
	changed := slices.Clone(args)
	changed[5] = strings.Repeat("0", 64)
	if err := invoke(changed, m); err == nil {
		t.Fatal("stale plan accepted")
	}
	if err := invoke(args[:len(args)-1], m); err == nil || len(m.sent) != 0 {
		t.Fatal("missing approval accepted", err)
	}
	stop := errors.New("process restart")
	rt.wait = func(context.Context, time.Duration) error { return stop }
	if err := invoke(args, m); !errors.Is(err, stop) || len(m.sent) != 1 {
		t.Fatalf("first step: %v %+v", err, m.sent)
	}
	rt.wait = func(context.Context, time.Duration) error { return nil }
	if err := invoke(args, m); err != nil || len(m.sent) != 2 || !strings.Contains(out.String(), `"phase":"DONE"`) {
		t.Fatalf("restart: %v, phases %s, orders %+v", err, out.String(), m.sent)
	}
	facts, err := storage.ReadTestnetAccountFacts(t.Context(), db, m.req.Scope, m.req.RunID, m.req.Limits)
	if err != nil || len(facts.Fills) != 2 || len(facts.Intents) != 2 {
		t.Fatalf("состав журнала: %+v, %v", facts, err)
	}
	for _, intent := range facts.Intents {
		if intent.State != "FILLED" || !auditEqual(intent.FilledQuantity, weeklyQty(t, "1")) {
			t.Fatal("неподтверждённая заявка", intent)
		}
	}
	for _, fill := range facts.Fills {
		if !auditEqual(fill.Quantity, weeklyQty(t, "1")) || !auditEqual(fill.ExecutionPrice, weeklyQty(t, "1")) || !auditEqual(fill.FeeUSDT, weeklyQty(t, "0.01")) {
			t.Fatal("сумма исполнения или проводок", fill)
		}
	}
	requests := m.calls
	if err := run(append([]string{"testnet", "run"}, args...), &out, m); err != nil || m.calls != requests || len(m.sent) != 2 {
		t.Fatal("done replay without broker source", err, m.sent)
	}
	_, err = storage.AppendRiskTransition(t.Context(), db, storage.RiskTransition{
		Scope: m.req.Scope, ExpectedRevision: 1, Action: "HALT", Reason: "weekly test", ConfigHash: args[7], OccurredAt: time.Now().UTC(),
		Events: []storage.RiskEventRecord{{EventID: "weekly-halt", Kind: "UNKNOWN_ORDER", Detail: "weekly"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := invoke(args, m); err == nil || len(m.sent) != 2 {
		t.Fatal("HALTED accepted", err)
	}
	disabled, err := config.Load("../../configs/momentum.testnet.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, disabledHash, err := disabled.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	disabledArgs := slices.Clone(args)
	disabledArgs[1], disabledArgs[7] = "../../configs/momentum.testnet.example.yaml", disabledHash
	if err := invoke(disabledArgs, m); err == nil || !strings.Contains(err.Error(), "disabled") || len(m.sent) != 2 {
		t.Fatal("disabled config", err)
	}
}

// TestTestnetWeeklyTerminal не допускает ни одного POST для пропущенной, неуспешной или иначе закрытой недели.
func TestTestnetWeeklyTerminal(t *testing.T) {
	for _, outcome := range []storage.RunOutcome{storage.RunFailed, storage.RunSkipped, storage.RunCompleted} {
		t.Run(string(outcome), func(t *testing.T) {
			db, m, args := weeklyRunFixture(t)
			_, err := storage.CompleteRebalanceRun(t.Context(), db, storage.RunCompletion{RunID: m.req.RunID, PlanRevision: 1, PlanHash: m.req.PlanHash, Outcome: outcome, Reason: "other terminal source"})
			if err != nil {
				t.Fatal(err)
			}
			rt := paperRuntime{now: time.Now, transport: m, weeklySource: m}
			err = dispatch(t.Context(), append([]string{"testnet", "run"}, args...), io.Discard, rt)
			if err == nil || !strings.Contains(err.Error(), "conflicting terminal") || len(m.sent) != 0 {
				t.Fatal("чужой итог принят", err, m.sent)
			}
		})
	}
}
