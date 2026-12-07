package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// evidenceFixture запускает подписывающий имитатор исключительно на Unix-сокете.
func evidenceFixture(t *testing.T, response func(evidenceQuery) evidenceReply, tamper bool) (string, string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "momentum-evidence-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "api.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/evidence", func(w http.ResponseWriter, req *http.Request) {
		var query evidenceQuery
		if json.NewDecoder(req.Body).Decode(&query) != nil || query.Nonce == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, err := json.Marshal(response(query))
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		sig := ed25519.Sign(private, body)
		if tamper {
			sig[0] ^= 1
		}
		w.Header().Set("X-Momentum-Evidence-Signature", base64.StdEncoding.EncodeToString(sig))
		_, _ = w.Write(body)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	t.Cleanup(func() { _ = srv.Close() })
	go func() { _ = srv.Serve(listener) }()
	return path, base64.StdEncoding.EncodeToString(public)
}

// TestTestnetEvidenceSource проверяет реальные сообщения штатного адаптера, привязку, свежесть и окна.
func TestTestnetEvidenceSource(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	checkpoint := now.Add(-time.Minute)
	a := storage.TestnetPlanApproval{Scope: storage.ControlScope{Environment: "testnet", AccountID: "account", StrategyID: "strategy"}, RunID: "run", PlanHash: "plan", ConfigHash: "cfg", ControlRevision: 3}
	account := bybit.StartupAccountMapping{AccountID: "account", UID: "42"}
	for _, tc := range []struct {
		name    string
		tamper  bool
		markGap bool
		edit    func(*evidenceReply)
	}{
		{name: "valid"},
		{name: "mark gap", markGap: true},
		{name: "signature", tamper: true},
		{name: "wrong UID", edit: func(r *evidenceReply) { r.Query.UID = "43" }},
		{name: "wrong nonce", edit: func(r *evidenceReply) { r.Query.Nonce = "previous request" }},
		{name: "wrong plan", edit: func(r *evidenceReply) { r.Query.Plan = "other" }},
		{name: "wrong revision", edit: func(r *evidenceReply) { r.Query.Revision++ }},
		{name: "expired", edit: func(r *evidenceReply) { r.IssuedAt = checkpoint }},
		{name: "missing coverage", edit: func(r *evidenceReply) { r.CoverageRef = "" }},
		{name: "gap", edit: func(r *evidenceReply) { r.CoveredFrom = checkpoint.Add(time.Millisecond) }},
		{name: "missing initial positions", edit: func(r *evidenceReply) { r.Positions = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := func(q evidenceQuery) evidenceReply {
				r := evidenceReply{Query: q, IssuedAt: now, AsOf: checkpoint, CoveredFrom: checkpoint, CoveredUntil: now,
					BaselineRef: "snapshot", CoverageRef: "continuous", Positions: map[string]string{"BTCUSDT": "1.25"},
					Fills: []evidenceFill{}, Cash: []evidenceCash{}, Marks: map[string]evidenceMark{"BTCUSDT": {"3.5", checkpoint, now}}}
				if q.Kind == "equity" {
					r.AsOf = q.Until
					if tc.markGap {
						r.Marks["BTCUSDT"] = evidenceMark{"3.5", checkpoint, now.Add(-time.Millisecond)}
					}
				}
				if tc.edit != nil {
					tc.edit(&r)
				}
				return r
			}
			path, pin := evidenceFixture(t, response, tc.tamper)
			source, err := newSocketEvidence(path, pin, func() time.Time { return now }, 3*time.Second, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			audit, err := source.Audit(t.Context(), a, account)
			if tc.name != "valid" && !tc.markGap {
				if !errors.Is(err, errEvidence) {
					t.Fatalf("отсутствует отказ для %s: %v", tc.name, err)
				}
				return
			}
			wire, amountErr := audit.Positions["BTCUSDT"].WireDecimal()
			if err != nil || !audit.End.Equal(now) || amountErr != nil || wire != "1.25" {
				t.Fatalf("исходные позиции: %v, %v", audit, err)
			}
			w, s, err := source.Equity(t.Context(), a, account, checkpoint, now)
			if tc.markGap {
				if !errors.Is(err, errEvidence) {
					t.Fatalf("принята цена до cutoff: %v", err)
				}
				return
			}
			if err != nil || s.Account != account || !w.Marks["BTCUSDT"].Time.Equal(now) || w.Fills == nil || w.Cash == nil {
				t.Fatalf("окно equity: %v, %v", w, err)
			}
			if _, _, err := source.Equity(context.Background(), a, account, checkpoint, now.Add(time.Millisecond)); !errors.Is(err, errEvidence) {
				t.Fatalf("принята неподтверждённая верхняя граница: %v", err)
			}
		})
	}
}

// evidenceHistoryTransport сериализует обращения двух имитаторов к контрольному счёту.
type evidenceHistoryTransport struct {
	market *weeklyMarket
	lock   *sync.Mutex
	cash   *[]evidenceCash
}

// RoundTrip передаёт биржевой запрос имитатору под общей блокировкой.
func (h evidenceHistoryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	h.lock.Lock()
	defer h.lock.Unlock()
	res, err := h.market.RoundTrip(r)
	if err != nil || len(*h.cash) == 0 || (r.URL.Path != "/v5/account/transaction-log" && r.URL.Path != "/v5/account/wallet-balance") {
		return res, err
	}
	defer res.Body.Close()
	var payload struct {
		RetCode int            `json:"retCode"`
		Result  map[string]any `json:"result"`
		Time    int64          `json:"time"`
	}
	if err := json.NewDecoder(res.Body).Decode(&payload); err != nil {
		return nil, err
	}
	rows := payload.Result["list"].([]any)
	if r.URL.Path == "/v5/account/transaction-log" {
		for _, cash := range *h.cash {
			kind, funding := "TRANSFER_IN", "0"
			if cash.Kind == "FUNDING" {
				kind, funding = "SETTLEMENT", cash.Amount
			}
			rows = append(rows, map[string]string{"id": cash.ID, "type": kind, "currency": "USDT", "symbol": cash.Symbol,
				"transactionTime": strconv.FormatInt(cash.At.UnixMilli(), 10), "cashFlow": "0", "funding": funding, "fee": "0", "change": cash.Amount})
		}
		payload.Result["list"] = rows
	} else {
		coin := rows[0].(map[string]any)["coin"].([]any)[0].(map[string]any)
		equity := []string{"3.051", "3.041", "3.031"}[len(h.market.sent)]
		coin["equity"], coin["walletBalance"] = equity, equity
	}
	body, err := json.Marshal(payload)
	res.Body = io.NopCloser(bytes.NewReader(body))
	return res, err
}

// TestTestnetWeeklyWithEvidence проходит CLI и рестарт через настроенный подписанный источник.
func TestTestnetWeeklyWithEvidence(t *testing.T) {
	db, m, args := weeklyRunFixture(t)
	var lock sync.Mutex
	cash := []evidenceCash{}
	omitCash := false
	reply := func(q evidenceQuery) evidenceReply {
		lock.Lock()
		defer lock.Unlock()
		r := evidenceReply{Query: q, BaselineRef: m.req.Baseline.Reference, CoverageRef: m.req.Coverage.Reference,
			CoveredFrom: m.req.AsOf, AsOf: m.req.AsOf, Positions: map[string]string{"BTCUSDT": "1", "ETHUSDT": "0", "HYPEUSDT": "0"}}
		if q.Kind == "startup" {
			current, _ := m.Audit(t.Context(), storage.TestnetPlanApproval{}, bybit.StartupAccountMapping{})
			r.CoveredUntil = current.End
			r.Cash = []evidenceCash{}
		} else {
			r.AsOf, r.CoveredUntil = q.Until, q.Until
			for _, x := range m.sent {
				r.Fills = append(r.Fills, evidenceFill{ID: fmt.Sprint("f", len(r.Fills)), Symbol: x.Symbol, Side: model.FillSide(strings.ToUpper(x.Side)), At: x.at, Qty: x.Qty, Price: "1", Fee: "0.01"})
			}
			if r.Fills == nil {
				r.Fills = []evidenceFill{}
			}
			r.Cash = []evidenceCash{}
			mark := evidenceMark{"1", m.req.AsOf, q.Until}
			r.Marks = map[string]evidenceMark{"BTCUSDT": mark, "ETHUSDT": mark, "HYPEUSDT": mark}
		}
		if !omitCash {
			r.Cash = append(r.Cash, cash...)
		}
		r.IssuedAt = time.Now().UTC()
		return r
	}
	socket, pin := evidenceFixture(t, reply, false)
	t.Setenv("MOMENTUM_TESTNET_EVIDENCE_SOCKET", socket)
	t.Setenv("MOMENTUM_TESTNET_EVIDENCE_PUBLIC_KEY", pin)
	var out bytes.Buffer
	stop := errors.New("simulated restart")
	transport := evidenceHistoryTransport{market: m, lock: &lock, cash: &cash}
	rt := paperRuntime{now: time.Now, transport: transport, wait: func(context.Context, time.Duration) error { return stop }}
	cmd := append([]string{"testnet", "run"}, args...)
	if err := dispatch(t.Context(), cmd, &out, rt); !errors.Is(err, stop) || len(m.sent) != 1 {
		t.Fatalf("до рестарта: %v, отправок %d", err, len(m.sent))
	}
	lock.Lock()
	cashAt := m.sent[0].at
	cash = []evidenceCash{{Kind: "FUNDING", ID: "funding-1", Symbol: "BTCUSDT", At: cashAt, Amount: "-0.005"}, {Kind: "TRANSFER", ID: "deposit-1", At: cashAt, Amount: "0.05"}}
	omitCash = true
	lock.Unlock()
	rt.wait = func(context.Context, time.Duration) error { return nil }
	if err := dispatch(t.Context(), cmd, &out, rt); err == nil || len(m.sent) != 1 {
		t.Fatalf("пропуск денежной записи не заблокировал отправку: %v", err)
	}
	lock.Lock()
	omitCash = false
	lock.Unlock()
	if err := dispatch(t.Context(), cmd, &out, rt); err != nil || len(m.sent) != 2 || !strings.Contains(out.String(), `"phase":"DONE"`) {
		t.Fatalf("после рестарта: %v, отправок %d, фазы %s", err, len(m.sent), out.String())
	}
	delta, err := storage.LedgerCashDelta(t.Context(), db, "testnet", m.req.Scope.AccountID, time.Now().UTC())
	if err != nil || !auditEqual(delta, weeklyQty(t, "0.025")) {
		t.Fatalf("денежный итог: %v, ошибка: %v", delta, err)
	}
	t.Setenv("MOMENTUM_TESTNET_EVIDENCE_PUBLIC_KEY", "unavailable")
	calls := m.calls
	if err := dispatch(t.Context(), cmd, &out, rt); err != nil || m.calls != calls {
		t.Fatalf("повтор терминального итога: %v", err)
	}
}
