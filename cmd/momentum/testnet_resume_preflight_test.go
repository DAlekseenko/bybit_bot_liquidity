package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// resumeMarket задаёт подтверждённые остатки и текущую доступную маржу для режима продолжения.
type resumeMarket struct {
	t         *testing.T
	at        time.Time
	qty       map[string]string
	orders    []model.AccountOrder
	available string
}

// RoundTrip воспроизводит единственный полный набор GET, включая открытые заявки и settings по каждому symbol.
func (m *resumeMarket) RoundTrip(r *http.Request) (*http.Response, error) {
	m.t.Helper()
	if r.Method != "GET" || r.URL.Host != "api-testnet.bybit.com" {
		m.t.Fatalf("неожиданный запрос %s %s", r.Method, r.URL)
	}
	s := r.URL.Query().Get("symbol")
	rows := []any{}
	result := map[string]any{"category": "linear", "nextPageCursor": ""}
	stamp := strconv.FormatInt(m.at.UnixMilli(), 10)
	switch r.URL.Path {
	case "/v5/account/info":
		result = map[string]any{"unifiedMarginStatus": 5, "marginMode": "ISOLATED_MARGIN", "updatedTime": stamp}
	case "/v5/account/wallet-balance":
		rows = append(rows, map[string]any{"accountType": "UNIFIED", "coin": []any{map[string]string{"coin": "USDT", "equity": "10000", "walletBalance": m.available, "totalPositionIM": "0", "totalOrderIM": "0", "locked": "0", "bonus": "0", "borrowAmount": "0", "spotBorrow": "0"}}})
	case "/v5/order/realtime":
		for _, o := range m.orders {
			q, _ := o.Qty.WireDecimal()
			l, _ := o.LeavesQty.WireDecimal()
			rows = append(rows, map[string]any{"orderId": o.OrderID, "orderLinkId": o.OrderLinkID, "symbol": o.Symbol, "side": o.Side, "orderStatus": o.Status, "qty": q, "leavesQty": l, "price": "1", "positionIdx": 0, "reduceOnly": o.ReduceOnly, "closeOnTrigger": false, "createdTime": stamp, "updatedTime": stamp})
		}
	case "/v5/position/list":
		for _, symbol := range []string{"BTCUSDT", "ETHUSDT", "HYPEUSDT"} {
			if s != "" && s != symbol {
				continue
			}
			size, side := m.qty[symbol], "Buy"
			if size == "" || size == "0" {
				size, side = "0", ""
				if s == "" {
					continue
				}
			}
			rows = append(rows, map[string]any{"positionIdx": 0, "symbol": symbol, "side": side, "size": size, "avgPrice": "1", "markPrice": "1", "leverage": "1", "positionIM": "0", "autoAddMargin": 0, "positionStatus": "Normal", "updatedTime": stamp})
		}
	case "/v5/market/instruments-info":
		rows = append(rows, map[string]any{"symbol": s, "status": "Trading", "contractType": "LinearPerpetual", "quoteCoin": "USDT", "settleCoin": "USDT", "lotSizeFilter": map[string]string{"qtyStep": "0.01", "minOrderQty": "0.01", "maxMktOrderQty": "1000", "minNotionalValue": "0"}})
	case "/v5/market/tickers":
		rows = append(rows, map[string]string{"symbol": s, "markPrice": "1"})
	default:
		m.t.Fatal("неизвестный GET", r.URL.Path)
	}
	result["list"] = rows
	b, err := json.Marshal(map[string]any{"retCode": 0, "time": m.at.UnixMilli(), "result": result})
	if err != nil {
		m.t.Fatal(err)
	}
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(b))), Request: r}, nil
}

// TestTestnetResumePreflight проводит продолжение и отмену по сохранённым fills и реальным проводкам PostgreSQL.
func TestTestnetResumePreflight(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now().UTC().Truncate(time.Millisecond)
	db, _, _ := preflightPlan(t, at.Add(-time.Minute))
	cfg, err := config.Load(preflightTestConfig)
	check(err)
	v := cfg.Values()
	scope := storage.ControlScope{Environment: "testnet", AccountID: v.Testnet.AccountID, StrategyID: v.StrategyID}
	m := &resumeMarket{t: t, at: at, qty: map[string]string{}, available: "1.02"}
	client, err := bybit.NewAuthenticatedClient("https://api-testnet.bybit.com", "fixture", "fixture", &http.Client{Transport: m})
	check(err)
	positions := map[string]model.Decimal{}
	active := map[string]model.AccountOrder{}
	var equityError error
	read := func() (execution.Step, []execution.PreflightDenial, error) {
		t.Helper()
		f, err := storage.ReadTestnetAccountFacts(ctx, db, scope, "weekly-594", storage.TestnetFactsLimits{MaxIntents: 10, MaxFills: 10})
		check(err)
		w := weeklyPreflight{positions: positions, active: active, facts: f, equityAt: func(ctx context.Context, u time.Time) (model.Decimal, error) {
			if !u.Equal(at) {
				t.Fatal("cutoff", u)
			}
			return weeklyQty(t, "10000"), equityError
		}}
		d, _, err := checkTestnetPreflight(ctx, client, f.Binding, func() time.Time { return at }, at, func() error { return nil }, &w)
		return w.step, d, err
	}
	step, deny, err := read()
	if err != nil || len(deny) > 0 || len(step.Send) != 1 {
		t.Fatalf("только одна следующая покупка: %v %v %+v", err, deny, step)
	}
	next := step.Send[0]
	row := weeklyRow(next)
	check(storage.RecordOrderIntent(ctx, db, row.OrderIntent))
	check(storage.SetOrderIntentState(ctx, db, scope.Environment, scope.AccountID, next.OrderLinkID, "SENT"))
	if _, _, err = read(); err == nil {
		t.Fatal("неизвестный исход не заблокирован")
	}
	_, err = storage.AcknowledgeOrderIntent(ctx, db, scope.Environment, scope.AccountID, next.OrderLinkID)
	check(err)
	fill := model.ConfirmedFill{ExecutionID: "f1", Symbol: next.Symbol, Side: next.Side, ExecutedAt: at, Quantity: weeklyQty(t, "0.4"), ExecutionPrice: weeklyQty(t, "1"), FeeUSDT: model.Zero()}
	_, err = storage.RecordFill(ctx, db, scope.Environment, scope.AccountID, next.OrderLinkID, fill)
	check(err)
	positions[next.Symbol], m.qty[next.Symbol] = fill.Quantity, "0.4"
	proof := model.AccountOrder{OrderID: "bybit-01", OrderLinkID: next.OrderLinkID, Symbol: next.Symbol, Side: "Buy", Status: "PartiallyFilled", Qty: next.Quantity, LeavesQty: weeklyQty(t, "0.6"), Price: weeklyQty(t, "1"), CreatedTime: at, UpdatedTime: at}
	active[next.OrderLinkID] = proof
	m.orders = []model.AccountOrder{proof}
	m.available = "0"
	step, deny, err = read()
	if err != nil || len(deny) > 0 || len(step.Send) != 0 || step.Phase != execution.PhaseIncreasing {
		t.Fatalf("ожидание известной заявки: %+v %v %v", step, deny, err)
	}
	m.orders[0].OrderID = "foreign-with-same-link"
	if _, _, err = read(); err == nil {
		t.Fatal("чужая заявка прошла проверку")
	}
	m.orders = nil
	step, deny, err = read()
	if err != nil || len(deny) > 0 || len(step.Send) > 0 {
		t.Fatalf("исчезновение заявки: %+v %v %v", step, deny, err)
	}
	check(storage.SetOrderIntentState(ctx, db, scope.Environment, scope.AccountID, next.OrderLinkID, "CANCELLED"))
	delete(active, next.OrderLinkID)
	m.available = "1.02"
	step, deny, err = read()
	if err != nil || len(deny) > 0 || len(step.Send) != 1 || step.Send[0].OrderLinkID == next.OrderLinkID {
		t.Fatal("отменённая частичная заявка отправлена повторно", step, deny, err)
	}
	fill.ExecutionID, fill.Quantity = "f2", weeklyQty(t, "0.6")
	_, err = storage.RecordFill(ctx, db, scope.Environment, scope.AccountID, next.OrderLinkID, fill)
	check(err)
	delete(active, next.OrderLinkID)
	positions[next.Symbol], m.qty[next.Symbol] = next.Quantity, "1"
	m.available = "1.02"
	for i := 0; i < 2; i++ {
		step, deny, err = read()
		if err != nil || len(deny) > 0 || len(step.Send) != 1 {
			t.Fatal("следующий остаток", step, deny, err)
		}
		in := step.Send[0]
		check(storage.RecordOrderIntent(ctx, db, weeklyRow(in).OrderIntent))
		fill.ExecutionID, fill.Quantity, fill.Symbol = fmt.Sprint("buy", i), in.Quantity, in.Symbol
		_, err = storage.RecordFill(ctx, db, scope.Environment, scope.AccountID, in.OrderLinkID, fill)
		check(err)
		positions[in.Symbol], m.qty[in.Symbol] = in.Quantity, "1"
	}
	m.available = "0"
	step, deny, err = read()
	if err != nil || len(deny) > 0 || step.Phase != execution.PhaseDone || len(step.Send) > 0 {
		t.Fatal("DONE блокируется уже использованной маржей", step, deny, err)
	}
	m.qty[next.Symbol] = "0"
	_, deny, err = read()
	if err != nil || len(deny) == 0 {
		t.Fatal("расхождение позиции пропущено", deny, err)
	}
	m.qty[next.Symbol] = "1"
	equityError = errors.New("coverage incomplete")
	if _, _, err = read(); !errors.Is(err, equityError) {
		t.Fatal("неполное покрытие пропущено", err)
	}
}
