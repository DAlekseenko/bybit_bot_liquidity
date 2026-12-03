package bybit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"testing"
	"time"
)

const evidenceEpoch = int64(1700000000000)

// evidenceRequest задаёт одно включаемое миллисекундное наблюдение.
func evidenceRequest() StartupEvidenceRequest {
	start := time.UnixMilli(evidenceEpoch).UTC()
	return StartupEvidenceRequest{Start: start, End: start.Add(time.Millisecond), Symbols: []string{"BTCUSDT"}, MaxPages: 30, MaxRecords: 100}
}

// evidenceClient создаёт Testnet-клиента с имитацией ответов на приватные GET.
func evidenceClient(t *testing.T, respond func(*http.Request) (any, int64)) *Client {
	t.Helper()
	return testPostClient(t, "https://api-testnet.bybit.com", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Hostname() != "api-testnet.bybit.com" {
			t.Fatalf("метод или хост %s %s", req.Method, req.URL.Hostname())
		}
		result, at := respond(req)
		wire, err := json.Marshal(map[string]any{"result": result, "retCode": 0, "time": at})
		if err != nil {
			t.Fatal(err)
		}
		return timeResponse(req, http.StatusOK, string(wire)), nil
	}))
}

// evidencePage возвращает ответ с явными списком и непрозрачным курсором.
func evidencePage(cursor string, rows ...any) map[string]any {
	if rows == nil {
		rows = []any{}
	}
	return map[string]any{"category": "linear", "list": rows, "nextPageCursor": cursor}
}

// TestStartupEvidenceWindows проверяет одинаковое покрытие лент, курсоры и сохранение всех типов событий.
func TestStartupEvidenceWindows(t *testing.T) {
	r := evidenceRequest()
	r.Symbols = []string{"ETHUSDT", "BTCUSDT"}
	r.End = r.End.Add(7 * 24 * time.Hour)
	const cursor = "a/+%?="
	seam := r.End.Add(-time.Millisecond).UnixMilli()
	last := r.End.UnixMilli()
	var calls []string
	client := evidenceClient(t, func(req *http.Request) (any, int64) {
		q := req.URL.Query()
		switch req.URL.Path {
		case "/v5/position/list":
			if q.Get("symbol") != "" || q.Get("settleCoin") != "USDT" {
				t.Fatal(q)
			}
			if q.Get("cursor") == "" {
				return evidencePage(cursor, json.RawMessage(invPosBTC)), last + 7
			}
			return evidencePage("", json.RawMessage(invPosXRP)), last + 1
		case "/v5/order/realtime":
			return evidencePage(""), last + 4
		}
		stream := q.Get("symbol")
		if req.URL.Path == "/v5/account/transaction-log" {
			stream = "txn"
		} else if req.URL.Path != "/v5/execution/list" {
			t.Fatal(req.URL.Path)
		}
		start, end := q.Get("startTime"), q.Get("endTime")
		calls = append(calls, fmt.Sprintf("%s:%s:%s:%s", stream, start, end, q.Get("cursor")))
		if start != strconv.FormatInt(evidenceEpoch, 10) {
			return evidencePage(""), last
		}
		switch stream {
		case "BTCUSDT":
			trade := executionRow("fill", "Trade", start)
			if q.Get("cursor") == cursor {
				trade["execPrice"] += ".000"
				return evidencePage("", trade, executionRow("fund", "Funding", start)), last + 2
			}
			return evidencePage(cursor, trade), last
		case "txn":
			txn := map[string]string{"id": "t", "type": "SETTLEMENT", "currency": "USDT", "transactionTime": start, "funding": "-0.125"}
			if q.Get("cursor") == cursor {
				txn["cashFlow"] = "0.000"
				return evidencePage("", txn), last
			}
			return evidencePage(cursor, txn), last
		default:
			return evidencePage(""), last
		}
	})
	got, err := client.ReadMomentumStartupEvidence(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for n, bounds := range [][2]int64{{evidenceEpoch, seam - 1}, {seam, seam}} {
		for _, stream := range []string{"BTCUSDT", "ETHUSDT", "txn"} {
			base := fmt.Sprintf("%s:%d:%d:", stream, bounds[0], bounds[1])
			want = append(want, base)
			if n == 0 && stream != "ETHUSDT" {
				want = append(want, base+cursor)
			}
		}
	}
	if !reflect.DeepEqual(calls, want) || got.Windows != 2 || got.HistoryPages != 8 || got.RawRecords != 5 ||
		!got.Start.Equal(r.Start) || !got.End.Equal(r.End) || !reflect.DeepEqual(got.Symbols, []string{"BTCUSDT", "ETHUSDT"}) ||
		got.OldestServerTime.UnixMilli() != last || got.Inventory.ServerTime.UnixMilli() != last+1 || len(got.Inventory.Positions) != 2 ||
		got.Inventory.Positions[1].Symbol != "XRPUSDT" || len(got.Executions) != 2 || len(got.Transactions) != 1 {
		t.Fatalf("снимок=%+v, запросы=%v", got, calls)
	}
	funding := got.Executions[1]
	if !got.Executions[0].IsTrade || funding.IsTrade || funding.ExecutionID != "fund" ||
		funding.Symbol != "BTCUSDT" || !funding.At.Equal(r.Start) || r.Symbols[0] != "ETHUSDT" {
		t.Fatal("нарушена идентичность события или изменён входной список")
	}
}

// TestStartupEvidenceFaults проверяет пустой результат при сбое любой части и исчерпании бюджета.
func TestStartupEvidenceFaults(t *testing.T) {
	for _, mode := range []string{"pages", "records", "cycle", "no-cursor", "no-list", "stale-history", "stale-inventory",
		"late-error", "wrong-category", "conflicting-trade", "conflicting-transaction", "cancel-last"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := evidenceRequest()
			if mode == "pages" {
				r.MaxPages = 1
			}
			if mode == "records" {
				r.MaxRecords = 1
			}
			client := evidenceClient(t, func(req *http.Request) (any, int64) {
				previous := req.URL.Query().Get("cursor") != ""
				at := strconv.FormatInt(evidenceEpoch, 10)
				switch req.URL.Path {
				case "/v5/position/list", "/v5/order/realtime":
					if mode == "stale-inventory" {
						return evidencePage(""), evidenceEpoch - 1
					}
				case "/v5/execution/list":
					trade := executionRow("fill", "Trade", at)
					switch mode {
					case "cycle":
						return evidencePage("loop"), evidenceEpoch
					case "wrong-category":
						page := evidencePage("")
						page["category"] = "inverse"
						return page, evidenceEpoch
					case "no-cursor":
						return map[string]any{"list": []any{}}, evidenceEpoch
					case "no-list":
						return map[string]any{"nextPageCursor": ""}, evidenceEpoch
					case "stale-history":
						return evidencePage(""), evidenceEpoch - 1
					case "records", "conflicting-trade":
						if !previous {
							return evidencePage("next", trade), evidenceEpoch
						}
						if mode == "conflicting-trade" {
							trade["execQty"] = "0.005"
						}
						return evidencePage("", trade), evidenceEpoch
					default:
						return evidencePage("", trade), evidenceEpoch
					}
				case "/v5/account/transaction-log":
					switch mode {
					case "late-error":
						return evidencePage("", map[string]string{"type": "TRADE", "id": "x", "currency": "USDC", "transactionTime": at}), evidenceEpoch
					case "conflicting-transaction":
						row := map[string]string{"type": "TRADE", "id": "x", "currency": "USDT", "transactionTime": at}
						if !previous {
							return evidencePage("more", row), evidenceEpoch
						}
						row["fee"] = "0.01"
						return evidencePage("", row), evidenceEpoch
					case "cancel-last":
						cancel()
					}
				}
				return evidencePage(""), evidenceEpoch
			})
			got, err := client.ReadMomentumStartupEvidence(ctx, r)
			if !errors.Is(err, ErrStartupEvidenceUnavailable) || !reflect.DeepEqual(got, StartupEvidence{}) {
				t.Fatalf("выданы частичные данные %+v: %v", got, err)
			}
			if (mode == "records" || mode == "pages") && !errors.Is(err, ErrStartupEvidenceLimit) ||
				mode == "cancel-last" && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}

// TestStartupEvidenceGuards проверяет успешную пустую историю, границы режима и отказ до I/O.
func TestStartupEvidenceGuards(t *testing.T) {
	client := evidenceClient(t, func(*http.Request) (any, int64) { return evidencePage(""), evidenceEpoch })
	r := evidenceRequest()
	got, err := client.ReadMomentumStartupEvidence(t.Context(), r)
	if err != nil || got.Windows != 1 || got.HistoryPages != 2 || got.RawRecords != 0 ||
		got.Inventory.Positions == nil || got.Inventory.Orders == nil || len(got.Executions)+len(got.Transactions) != 0 {
		t.Fatalf("пустая история не подтверждена %+v: %v", got, err)
	}
	guard := evidenceClient(t, func(*http.Request) (any, int64) {
		t.Fatal("неожиданный сетевой запрос")
		return nil, 0
	})
	for _, mutate := range []func(*StartupEvidenceRequest){
		func(v *StartupEvidenceRequest) { v.End = v.Start }, func(v *StartupEvidenceRequest) { v.End = v.End.Add(time.Nanosecond) },
		func(v *StartupEvidenceRequest) { v.Symbols = nil }, func(v *StartupEvidenceRequest) { v.Symbols = []string{"USDT"} },
		func(v *StartupEvidenceRequest) { v.Symbols = []string{"BT CPUSDT"} }, func(v *StartupEvidenceRequest) { v.Symbols = []string{"BTCUSDT", "BTCUSDT"} },
		func(v *StartupEvidenceRequest) { v.MaxPages = 0 }, func(v *StartupEvidenceRequest) { v.MaxRecords = -1 },
	} {
		bad := r
		mutate(&bad)
		if _, err := guard.ReadMomentumStartupEvidence(t.Context(), bad); !errors.Is(err, ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := guard.ReadMomentumStartupEvidence(canceled, r); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	mainnet := testPostClient(t, "https://api.bybit.com", roundTripperFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("запрос в Mainnet")
		return nil, nil
	}))
	if _, err := mainnet.ReadMomentumStartupEvidence(t.Context(), r); !errors.Is(err, ErrInvalidArgument) {
		t.Fatal(err)
	}
}

// TestStartupEvidenceTransportFailure отклоняет набор, если биржа отказала в последнем запросе истории.
func TestStartupEvidenceTransportFailure(t *testing.T) {
	client, seen := historyServer(t, map[string]any{
		"/v5/position/list": evidencePage(""), "/v5/order/realtime": evidencePage(""),
		"/v5/execution/list": evidencePage("", executionRow("confirmed", "Trade", "1700000000000")),
	})
	got, err := client.ReadMomentumStartupEvidence(t.Context(), evidenceRequest())
	if !errors.Is(err, ErrStartupEvidenceUnavailable) || !reflect.DeepEqual(got, StartupEvidence{}) || len(*seen) != 4 {
		t.Fatalf("неподтверждённый набор %+v, %v, запросы=%d", got, err, len(*seen))
	}
}
