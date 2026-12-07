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
)

// TestTestnetVerifiedCash сохраняет различие между неполученным и проверенным пустым доказательством.
func TestTestnetVerifiedCash(t *testing.T) {
	stamp := time.Unix(200, 0).UTC()
	exact := testCashEvidenceAmount(t, "-0.000000000000000001")
	fee := execution.LedgerEntry{Kind: execution.LedgerFunding, SourceID: "fund", Symbol: "BTCUSDT", AmountUSDT: exact, OccurredAt: stamp}
	deposit := execution.LedgerEntry{Kind: execution.LedgerTransfer, SourceID: "deposit", AmountUSDT: model.Zero(), OccurredAt: stamp}
	changed := fee
	changed.AmountUSDT = model.Zero()
	for _, tc := range []struct {
		label string
		a, b  []execution.LedgerEntry
		want  bool
	}{
		{"missing vs empty", nil, []execution.LedgerEntry{}, false},
		{"empty vs empty", []execution.LedgerEntry{}, []execution.LedgerEntry{}, true},
		{"order independent", []execution.LedgerEntry{fee, deposit}, []execution.LedgerEntry{deposit, fee}, true},
		{"amount changed", []execution.LedgerEntry{fee, deposit}, []execution.LedgerEntry{changed, deposit}, false},
		{"duplicate", []execution.LedgerEntry{fee, deposit}, []execution.LedgerEntry{fee, fee}, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			if got := sameVerifiedCash(tc.a, tc.b); got != tc.want {
				t.Fatalf("получено %v, ожидается %v", got, tc.want)
			}
		})
	}
}

// TestTestnetEquityCashOverlap сверяет только общий интервал и его подтверждённые записи.
func TestTestnetEquityCashOverlap(t *testing.T) {
	now := time.Unix(400, 0).UTC()
	e := execution.LedgerEntry{Kind: execution.LedgerTransfer, SourceID: "shared", AmountUSDT: testCashEvidenceAmount(t, "1.25"), OccurredAt: now}
	boundary := e
	boundary.SourceID = "later"
	boundary.OccurredAt = now.Add(time.Second)
	audit := startupAuditReport{verifiedCash: []execution.LedgerEntry{e}, cashFrom: now.Add(-time.Second), cashEnd: boundary.OccurredAt}
	window := execution.EquityWindow{From: now.Add(-time.Second), Until: boundary.OccurredAt, Cash: []execution.LedgerEntry{e, boundary}}
	if !equityCashMatchesStartup(audit, window) {
		t.Fatal("запись на исключённой границе изменила результат")
	}
	window.Cash = []execution.LedgerEntry{boundary}
	if equityCashMatchesStartup(audit, window) {
		t.Fatal("пропущенная общая запись принята")
	}
}

// testCashEvidenceAmount создаёт точную сумму денежного события для теста.
func testCashEvidenceAmount(t *testing.T, value string) model.Decimal {
	t.Helper()
	n, err := model.ParseAmount(value)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestRecoverTestnetStartupCash проверяет запись подтверждённого перевода и запрет неполного набора.
func TestRecoverTestnetStartupCash(t *testing.T) {
	for _, mode := range []string{"complete", "missing", "changed"} {
		t.Run(mode, func(t *testing.T) {
			db, req := auditFixture(t, true)
			ctx := t.Context()
			owner, err := storage.AcquireExecutionOwner(ctx, db, storage.OwnerIdentity{
				Environment: "testnet", AccountID: req.Scope.AccountID, StrategyID: req.Scope.StrategyID,
				SessionID: "cash-audit", Host: "fixture", ProcessID: 5,
			}, time.Now().UTC())
			auditCheck(t, err)
			defer func() { _ = owner.Release(context.Background(), time.Now().UTC()) }()
			occurred := req.AsOf.Add(time.Second)
			row := map[string]string{"id": "transfer", "type": "TRANSFER_IN", "currency": "USDT",
				"transactionTime": strconv.FormatInt(occurred.UnixMilli(), 10), "change": "2.50"}
			fake := &auditTransport{t: t, uid: 42, at: req.End, marketRows: map[string][]any{"/v5/account/transaction-log": {row}}}
			client, err := bybit.NewAuthenticatedClient(testnetOrigin, "fixture", "fixture", &http.Client{Transport: fake})
			auditCheck(t, err)
			amount := testCashEvidenceAmount(t, "2.5")
			req.Cash = []execution.LedgerEntry{{Kind: execution.LedgerTransfer, SourceID: "transfer", AmountUSDT: amount, OccurredAt: occurred}}
			if mode == "missing" {
				req.Cash = []execution.LedgerEntry{}
			}
			refresh := func(context.Context) (startupAuditRequest, error) {
				next := req
				next.End = req.End.Add(time.Millisecond)
				time.Sleep(time.Until(next.End))
				next.CoveredUntil, fake.at = next.End, next.End
				if mode == "changed" {
					next.Cash = []execution.LedgerEntry{}
					fake.marketRows["/v5/account/transaction-log"] = []any{}
				}
				return next, nil
			}
			got := recoverTestnetStartup(ctx, db, owner, client, req, refresh)
			if got.Reconciled != (mode == "complete") {
				t.Fatalf("режим %s, неожиданная сверка: %+v", mode, got.Audit.Findings)
			}
			if mode == "complete" {
				auditCheck(t, owner.Permit(ctx))
				cash, err := storage.LedgerCashDelta(ctx, db, "testnet", req.Scope.AccountID, req.End)
				auditCheck(t, err)
				if !auditEqual(cash, amount) {
					t.Fatalf("перевод не сохранён: %v", cash)
				}
			} else if !errors.Is(owner.Permit(ctx), storage.ErrOwnerReconciliationRequired) {
				t.Fatal("допуск открыт без полного доказательства")
			}
		})
	}
}
