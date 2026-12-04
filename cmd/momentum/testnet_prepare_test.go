package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/storage"
)

type prepareMarket struct {
	t       *testing.T
	at      time.Time
	variant string
	calls   int
}

// RoundTrip возвращает только исходные публичные и подписанные GET, проверяя хост и назначения запросов.
func (m *prepareMarket) RoundTrip(r *http.Request) (*http.Response, error) {
	m.t.Helper()
	m.calls++
	if r.Method != "GET" || r.URL.Scheme != "https" || r.URL.Host != "api-testnet.bybit.com" {
		m.t.Fatal("внешняя операция", r.Method, r.URL)
	}
	path := r.URL.Path
	s := r.URL.Query().Get("symbol")
	stamp := m.at
	var result string
	if public := strings.HasPrefix(path, "/v5/market/"); public != (r.Header.Get("X-BAPI-SIGN") == "") {
		m.t.Fatal("подпись", path)
	}
	switch path {
	case "/v5/market/time":
		result = "{}"
	case "/v5/market/kline":
		rows := [][]string{}
		slot := m.at.Truncate(24 * time.Hour)
		for i := 1; i <= 31; i++ {
			p := "100"
			if s == "BTCUSDT" && i == 1 {
				p = "101"
			}
			rows = append(rows, []string{strconv.FormatInt(slot.AddDate(0, 0, -i).UnixMilli(), 10), p, p, p, p, "1", "1"})
		}
		b, _ := json.Marshal(rows)
		result = fmt.Sprintf(`{"category":"linear","symbol":%q,"list":%s}`, s, b)
	case "/v5/user/query-api":
		result = `{"userID":42}`
		if m.variant == "uid" {
			result = `{"userID":99}`
		}
	case "/v5/account/info":
		result = `{"unifiedMarginStatus":5,"marginMode":"ISOLATED_MARGIN","updatedTime":"1700000000000"}`
	case "/v5/order/realtime":
		result = `{"category":"linear","nextPageCursor":"","list":[]}`
	case "/v5/position/list":
		row := ""
		if s != "" || m.variant == "foreign" {
			name := s
			if name == "" {
				name = "FOREIGNUSDT"
			}
			side, size, avg := "", "0", "0"
			if s == "" || m.variant == "changed" && s == "ETHUSDT" {
				side, size, avg = "Buy", "1", "1"
			}
			row = fmt.Sprintf(`{"positionIdx":0,"symbol":%q,"side":%q,"size":%q,"avgPrice":%q,"markPrice":"100","leverage":"1","positionIM":"0","autoAddMargin":0,"positionStatus":"Normal","updatedTime":"1700000000000"}`, name, side, size, avg)
		}
		result = fmt.Sprintf(`{"category":"linear","nextPageCursor":"","list":[%s]}`, row)
	case "/v5/market/instruments-info":
		result = fmt.Sprintf(`{"category":"linear","nextPageCursor":"","list":[{"symbol":%q,"status":"Trading","contractType":"LinearPerpetual","quoteCoin":"USDT","settleCoin":"USDT","lotSizeFilter":{"qtyStep":"0.001","minOrderQty":"0.001","maxMktOrderQty":"100","minNotionalValue":"1"}}]}`, s)
	case "/v5/market/tickers":
		if m.variant == "old" {
			stamp = stamp.Add(-3 * time.Minute)
		}
		if m.variant == "future" {
			stamp = stamp.Add(time.Second)
		}
		result = fmt.Sprintf(`{"category":"linear","list":[{"symbol":%q,"markPrice":"100"}]}`, s)
	case "/v5/account/wallet-balance":
		result = `{"list":[{"accountType":"UNIFIED","coin":[{"coin":"USDT","equity":"9000","walletBalance":"9000","totalPositionIM":"0","totalOrderIM":"0","locked":"0","bonus":"0","borrowAmount":"0","spotBorrow":"0"}]}]}`
	default:
		m.t.Fatal("неизвестный вызов", path)
	}
	data := fmt.Sprintf(`{"retCode":0,"time":%d,"result":%s}`, stamp.UnixMilli(), result)
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(data))}, nil
}

// TestPrepareTestnetWeekly собирает публичные сигналы и проводит реальную подготовку первого плана через CLI.
func TestPrepareTestnetWeekly(t *testing.T) {
	const example = "../../configs/momentum.testnet.example.yaml"
	raw, err := os.ReadFile(example)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "testnet.yaml")
	if err := os.WriteFile(path, bytes.Replace(raw, []byte("trading_enabled: false"), []byte("trading_enabled: true"), 1), 0600); err != nil {
		t.Fatal(err)
	}
	db := testJournal(t)
	ctx := t.Context()
	t.Setenv("MOMENTUM_TESTNET_API_KEY", "fake")
	t.Setenv("MOMENTUM_TESTNET_API_SECRET", "fake")
	t.Setenv("MOMENTUM_TESTNET_ACCOUNT_UID", "42")
	slot := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	at := slot.Add(90 * time.Second)
	m := &prepareMarket{t: t, at: at}
	rt := paperRuntime{transport: m, now: func() time.Time { return at }}
	var out bytes.Buffer
	if err := dispatch(ctx, []string{"collect-once", "-config", path, "-timeout", "30s"}, &out, rt); err != nil {
		t.Fatal(err)
	}
	var receipt success
	if err := json.Unmarshal(out.Bytes(), &receipt); err != nil || m.calls != 4 {
		t.Fatal(err, m.calls)
	}
	args := []string{"testnet", "prepare", "-config", path, "-signals", receipt.BatchHash, "-scheduled", slot.Format(time.RFC3339), "-fee-rate", "0.001", "-window", "10m", "-timeout", "30s"}
	for _, v := range []string{"disabled", "uid", "foreign", "changed", "old", "future", "missing", "fee", "date", "window"} {
		t.Run(v, func(t *testing.T) {
			m.variant = v
			m.calls = 0
			bad := append([]string{}, args...)
			switch v {
			case "missing":
				bad[5] = strings.Repeat("0", 64)
			case "fee":
				bad[9] = "-0.001"
			case "date":
				bad[7] = slot.AddDate(0, 0, -1).Format(time.RFC3339)
			case "disabled":
				bad[3] = example
			case "window":
				bad[11] = "30s"
			}
			out.Reset()
			if err := dispatch(ctx, bad, &out, rt); err == nil || out.Len() != 0 {
				t.Fatalf("допущен ошибочный план %s %v", out.String(), err)
			}
			if v == "disabled" {
				var reserved int
				if err := db.QueryRow("SELECT count(*) FROM momentum.rebalance_runs").Scan(&reserved); err != nil || reserved != 0 || m.calls != 0 {
					t.Fatal("выключенный пример занял слот", reserved, m.calls, err)
				}
			}
			var count int
			if err := db.QueryRow("SELECT count(*) FROM momentum.plan_revisions").Scan(&count); err != nil || count != 0 {
				t.Fatal("сохранён план", count, err)
			}
		})
	}
	m.variant = ""
	m.calls = 0
	out.Reset()
	if err := dispatch(ctx, args, &out, rt); err != nil {
		t.Fatal(err)
	}
	var first preparedTestnetPlan
	if err := json.Unmarshal(out.Bytes(), &first); err != nil || first.Existing || first.Source != receipt.BatchHash || first.Fee != "0.001" || m.calls != 14 || first.Targets["BTCUSDT"] != "29.94" || first.Targets["ETHUSDT"] != "0" || first.Targets["HYPEUSDT"] != "0" || len(first.PlanHash) != 64 {
		t.Fatal(first, m.calls, err)
	}
	saved, err := storage.ReadPlanRevision(ctx, db, first.RunID, 1)
	if err != nil || saved.Plan.Hash() != first.PlanHash || !saved.Plan.Snapshot().CapturedAt().Equal(m.at) {
		t.Fatal(saved.Plan.Hash(), err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	vv := cfg.Values()
	if _, err := storage.LatestControlState(ctx, db, storage.ControlScope{Environment: "testnet", AccountID: vv.Testnet.AccountID, StrategyID: vv.StrategyID}); !errors.Is(err, storage.ErrControlAbsent) {
		t.Fatal("подготовка изменила управление", err)
	}
	m.variant = "uid"
	m.calls = 0
	rt.now = func() time.Time { return at.Add(time.Hour) }
	out.Reset()
	if err := dispatch(ctx, args, &out, rt); err != nil {
		t.Fatal(err)
	}
	var again preparedTestnetPlan
	if err := json.Unmarshal(out.Bytes(), &again); err != nil || !again.Existing || again.RunID != first.RunID || again.PlanHash != first.PlanHash || again.Source != "" || m.calls != 0 {
		t.Fatal(again, err, m.calls)
	}
	if _, err := storage.CompleteRebalanceRun(ctx, db, storage.RunCompletion{RunID: first.RunID, PlanHash: first.PlanHash, PlanRevision: 1, Outcome: storage.RunFailed, Reason: "fixture"}); err != nil {
		t.Fatal(err)
	}
	rt.now = func() time.Time { return at }
	out.Reset()
	if err := dispatch(ctx, args, &out, rt); err == nil || m.calls != 0 || out.Len() != 0 {
		t.Fatal("повтор завершённой недели", m.calls, err)
	}
	// В следующую неделю два независимых вызова могут закончить чтение одновременно.
	slot = slot.AddDate(0, 0, 7)
	at = slot.Add(90 * time.Second)
	m.at, m.variant = at, ""
	out.Reset()
	if err := dispatch(ctx, []string{"collect-once", "-config", path, "-timeout", "30s"}, &out, rt); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	args[5], args[7] = receipt.BatchHash, slot.Format(time.RFC3339)
	type result struct {
		plan preparedTestnetPlan
		err  error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			var output bytes.Buffer
			runtime := paperRuntime{now: func() time.Time { return at }, transport: &prepareMarket{t: t, at: at}}
			var r result
			r.err = dispatch(ctx, args, &output, runtime)
			if r.err == nil {
				r.err = json.Unmarshal(output.Bytes(), &r.plan)
			}
			results <- r
		}()
	}
	lhs, rhs := <-results, <-results
	if lhs.err != nil || rhs.err != nil || lhs.plan.PlanHash == "" || lhs.plan.PlanHash != rhs.plan.PlanHash || lhs.plan.RunID == first.RunID {
		t.Fatal(lhs, rhs)
	}
	var plans int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM momentum.plan_revisions WHERE run_id=$1", lhs.plan.RunID).Scan(&plans); err != nil || plans != 1 {
		t.Fatal(plans, err)
	}

}
