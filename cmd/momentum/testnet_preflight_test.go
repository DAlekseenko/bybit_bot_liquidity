package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

const preflightTestConfig = "../../configs/momentum.testnet.example.yaml"

// preflightPlan хранит реальный канонический план, снимок конфигурации и первую ACTIVE-ревизию.
func preflightPlan(t *testing.T, at time.Time) (*sql.DB, string, string) {
	t.Helper()
	db := testJournal(t)
	ctx := t.Context()
	if err := storage.MigrateMomentumPostgres(ctx, db); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(preflightTestConfig)
	if err != nil {
		t.Fatal(err)
	}
	v := cfg.Values()
	run, err := storage.CreateOrReadRebalanceRun(ctx, db, storage.RebalanceRunInput{RunID: "weekly-594", AccountID: v.Testnet.AccountID, StrategyID: v.StrategyID, ScheduledAt: at, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	prices, quantities := map[string]model.Decimal{}, map[string]model.Decimal{}
	one, _ := model.ParsePrice("1")
	equity, _ := model.ParseAmount("10000")
	var targets []model.Target
	for _, s := range v.Symbols {
		prices[s] = one
		quantities[s] = model.Zero()
		targets = append(targets, model.Target{Symbol: s, Quantity: one})
	}
	snapshot, err := model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "testnet", AccountID: run.AccountID, ConfigVersion: v.ProfileVersion, CapturedAt: at, Equity: equity, Prices: prices, Positions: quantities})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := model.NewTradePlan(model.PlanInput{Snapshot: snapshot, Metadata: model.PlanMetadata{StrategyID: v.StrategyID, RunID: run.RunID, ProfileID: v.Profile, ModelID: v.ModelID, FormulaID: "D-01", ConfigHash: run.ConfigHash, ScheduledAt: at, EquityCutoffAt: at, Revision: 1}, Targets: targets})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storage.StorePlanRevision(ctx, db, plan); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO momentum.control_revisions(environment,account_id,strategy_id,revision,mode,action,actor,reason,config_hash)
 VALUES ('testnet',$1,$2,1,'ACTIVE','INITIALIZE','SYSTEM','fixture',decode($3,'hex'))`, run.AccountID, run.StrategyID, run.ConfigHash)
	if err != nil {
		t.Fatal(err)
	}
	return db, plan.Hash(), run.ConfigHash
}

// TestTestnetPreflightCLI проходит полный штатный dispatch с read-only имитатором биржи и PostgreSQL.
func TestTestnetPreflightCLI(t *testing.T) {
	at := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	db, planHash, configHash := preflightPlan(t, at)
	t.Setenv("MOMENTUM_TESTNET_ACCOUNT_UID", "9007199254740993")
	t.Setenv("MOMENTUM_TESTNET_API_KEY", "synthetic")
	t.Setenv("MOMENTUM_TESTNET_API_SECRET", "synthetic-not-a-key")
	const positions = "/v5/position/list"
	const rule = "/v5/market/instruments-info"
	const tick = "/v5/market/tickers"
	halt := func() {
		t.Helper()
		_, err := db.Exec(`INSERT INTO momentum.control_revisions(environment,account_id,strategy_id,revision,mode,action,actor,reason,config_hash)
 VALUES ('testnet','testnet-subaccount','momentum-v1',2,'HALTED','HALT','OPERATOR','stop',decode($1,'hex'))`, configHash)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, pin string
		calls     int
		want      string
		reason    execution.PreflightReason
	}{
		{"stale plan", strings.Repeat("0", 64), 0, "blocked", "plan_or_config_mismatch"},
		{"wrong uid", planHash, 1, "", ""},
		{"source error", planHash, 2, "", ""},
		{"clean", planHash, 14, "checks_passed", ""},
		{"equity at limit", planHash, 14, "checks_passed", ""},
		{"equity below", planHash, 14, "blocked", "equity_mismatch"},
		{"different cutoff", planHash, 14, "partial", ""},
		{"equity above", planHash, 14, "blocked", "equity_mismatch"},
		{"old rules", planHash, 14, "blocked", execution.ReasonStaleData},
		{"future mark", planHash, 14, "blocked", execution.ReasonStaleData},
		{"position changed", planHash, 14, "blocked", execution.ReasonPositionMismatch},
		{"control changed", planHash, 14, "blocked", "binding_changed"},
		{"halted", planHash, 0, "blocked", "control_blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			transport := markHTTP(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != "GET" || r.URL.Host != "api-testnet.bybit.com" {
					t.Fatalf("неожиданный запрос %s %s", r.Method, r.URL)
				}
				path, s := r.URL.Path, r.URL.Query().Get("symbol")
				if signed := r.Header.Get("X-BAPI-SIGN") != ""; signed == (path == rule || path == tick) {
					t.Fatalf("подпись пути %s", path)
				}
				observed := at
				var result string
				switch path {
				case "/v5/user/query-api":
					result = `{"userID":9007199254740993}`
					if tc.name == "wrong uid" {
						result = `{"userID":9007199254740992}`
					}
				case "/v5/account/info":
					if tc.name == "source error" {
						return nil, fmt.Errorf("do-not-leak-source")
					}
					result = `{"unifiedMarginStatus":5,"marginMode":"ISOLATED_MARGIN","updatedTime":"1700000000000"}`
				case "/v5/account/wallet-balance":
					if tc.name == "different cutoff" {
						observed = at.Add(-time.Second)
					}
					result = `{"list":[{"accountType":"UNIFIED","coin":[{"coin":"USDT","equity":"10000","walletBalance":"10000","totalPositionIM":"0","totalOrderIM":"0","locked":"0","bonus":"0","borrowAmount":"0","spotBorrow":"0"}]}]}`
					for test, equity := range map[string]string{"equity at limit": "9999.99", "equity below": "9999.989999999999999999", "equity above": "10000.010000000000000001"} {
						if tc.name == test {
							result = strings.Replace(result, `"equity":"10000"`, `"equity":"`+equity+`"`, 1)
						}
					}
				case "/v5/order/realtime":
					result = `{"category":"linear","nextPageCursor":"","list":[]}`
				case positions:
					row := ""
					if s != "" {
						side, size := "", "0"
						if tc.name == "position changed" && s == "ETHUSDT" {
							side, size = "Buy", "1"
						}
						row = fmt.Sprintf(`{"positionIdx":0,"symbol":%q,"side":%q,"size":%q,"avgPrice":"0","markPrice":"1","leverage":"1","positionIM":"0","autoAddMargin":0,"positionStatus":"Normal","updatedTime":"1700000000000"}`, s, side, size)
						if tc.name == "control changed" && s == "HYPEUSDT" {
							halt()
						}
					}
					result = fmt.Sprintf(`{"category":"linear","nextPageCursor":"","list":[%s]}`, row)
				case rule:
					if tc.name == "old rules" && s == "BTCUSDT" {
						observed = at.Add(-3 * time.Minute)
					}
					result = fmt.Sprintf(`{"category":"linear","nextPageCursor":"","list":[{"symbol":%q,"status":"Trading","contractType":"LinearPerpetual","quoteCoin":"USDT","settleCoin":"USDT","lotSizeFilter":{"qtyStep":"0.01","minOrderQty":"0.01","maxMktOrderQty":"1000","minNotionalValue":"0"}}]}`, s)
				case tick:
					if tc.name == "future mark" {
						observed = at.Add(time.Second)
					}
					result = fmt.Sprintf(`{"category":"linear","list":[{"symbol":%q,"markPrice":"1"}]}`, s)
				default:
					t.Fatalf("неизвестный GET %s", path)
				}
				enc := fmt.Sprintf(`{"retCode":0,"time":%d,"result":%s}`, observed.UnixMilli(), result)
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(enc))}, nil
			})
			args := []string{"testnet", "preflight", "-config", preflightTestConfig, "-run", "weekly-594", "-plan-hash", tc.pin}
			var out bytes.Buffer
			err := dispatch(t.Context(), args, &out, paperRuntime{now: func() time.Time { return at }, transport: transport})
			if calls != tc.calls || (err == nil) != (tc.want == "checks_passed") {
				t.Fatalf("%d вызовов; %v; %s", calls, err, out.String())
			}
			if tc.want == "" {
				if out.Len() != 0 || strings.Contains(fmt.Sprint(err), "do-not-leak-source") {
					t.Fatal("небезопасная ошибка")
				}
				return
			}
			var report testnetPreflightReport
			if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.Status != tc.want || report.RunID != "weekly-594" {
				t.Fatalf("отчёт %s, %v", out.String(), err)
			}
			if tc.want == "partial" && report.Equity != "not_comparable" {
				t.Fatal("не показан разный cutoff")
			}
			if tc.reason != "" {
				for _, v := range report.Denials {
					if v.Reason == tc.reason {
						return
					}
				}
				t.Fatalf("нет причины %s в %s", tc.reason, out.String())
			}
		})
	}
}
