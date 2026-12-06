package storage

import (
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"testing"
	"time"
)

// TestVerifyCashProofInterval закрепляет открытые границы интервала доказательства.
func TestVerifyCashProofInterval(t *testing.T) {
	from, end := time.Unix(100, 0).UTC(), time.Unix(200, 0).UTC()
	proof := TestnetRepairProof{CashFrom: from, CashEnd: end}
	for _, at := range []time.Time{from, end} {
		proof.Cash = []execution.LedgerEntry{{SourceID: "boundary", OccurredAt: at}}
		if verifyCashProof(proof) != ErrTestnetRepairsStale {
			t.Fatalf("boundary timestamp %s must be excluded", at)
		}
	}
	proof.Cash = []execution.LedgerEntry{{SourceID: "inside", OccurredAt: from.Add(time.Second)}}
	if err := verifyCashProof(proof); err != nil {
		t.Fatalf("interior timestamp rejected: %v", err)
	}
}

// TestTestnetStartupCash импортирует только подтверждённые денежные события в транзакции владельца.
func TestTestnetStartupCash(t *testing.T) {
	for _, mode := range []string{"insert", "repeat", "conflict", "extra", "invalid", "bad-interval"} {
		t.Run(mode, func(t *testing.T) {
			db, scope, plan := factsFixture(t)
			ctx := t.Context()
			limits := TestnetFactsLimits{MaxIntents: 5, MaxFills: 5}
			facts, err := ReadTestnetAccountFacts(ctx, db, scope, plan.Metadata.RunID, limits)
			migrationResult(t, err, nil)
			owner := acquireOwner(t, db, OwnerIdentity{Environment: scope.Environment, AccountID: scope.AccountID,
				StrategyID: scope.StrategyID, SessionID: "cash-session", Host: "host", ProcessID: 17}, time.Now().UTC())
			cash := []execution.LedgerEntry{{Kind: execution.LedgerFunding, SourceID: "fund-1", Symbol: "BTCUSDT",
				AmountUSDT: cashAmount(t, "-0.25"), OccurredAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
				{Kind: execution.LedgerTransfer, SourceID: "transfer-1", AmountUSDT: cashAmount(t, "2.5"),
					OccurredAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)}}
			proof := TestnetRepairProof{Facts: facts, Limits: limits, Cash: cash,
				CashFrom: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), CashEnd: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)}
			var want error
			if mode == "conflict" {
				_, err = RecordCashLedgerEntry(ctx, db, CashLedgerEntry{Environment: scope.Environment, AccountID: scope.AccountID,
					Kind: "FUNDING", SourceID: "fund-1", Symbol: "BTCUSDT", AmountUSDT: cashAmount(t, "-0.5"), OccurredAt: cash[0].OccurredAt})
				migrationResult(t, err, nil)
				want = ErrExecutionConflict
			}
			if mode == "extra" {
				_, err = RecordCashLedgerEntry(ctx, db, CashLedgerEntry{Environment: scope.Environment, AccountID: scope.AccountID,
					Kind: "TRANSFER", SourceID: "unproven", AmountUSDT: cashAmount(t, "7"), OccurredAt: cash[0].OccurredAt})
				migrationResult(t, err, nil)
				want = ErrTestnetRepairsStale
			}
			if mode == "invalid" {
				proof.Cash[0].Kind = execution.LedgerTransfer
				want = ErrExecutionArgument
			}
			if mode == "bad-interval" {
				proof.CashEnd = proof.CashFrom
				want = ErrTestnetRepairsStale
			}
			migrationResult(t, ApplyTestnetStartupRepairs(ctx, db, owner, proof, nil), want)
			count := "2"
			if mode == "invalid" || mode == "bad-interval" {
				count = "0"
			}
			if mode == "conflict" || mode == "extra" {
				count = "1"
			}
			migrationValue(t, db, "SELECT count(*) FROM momentum.ledger_entries", count)
			if mode == "insert" || mode == "repeat" {
				migrationResult(t, ApplyTestnetStartupRepairs(ctx, db, owner, proof, nil), nil)
				migrationValue(t, db, "SELECT count(*) FROM momentum.ledger_entries", "2")
			}
		})
	}
}

// cashAmount создаёт точную сумму для сценария cash ledger.
func cashAmount(t *testing.T, value string) model.Decimal {
	t.Helper()
	d, err := model.ParseAmount(value)
	migrationResult(t, err, nil)
	return d
}
