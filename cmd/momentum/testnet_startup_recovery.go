package main

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"reflect"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// startupRecoveryResult подтверждает только завершение startup-сверки выбранной сессии.
type startupRecoveryResult struct {
	Reconciled bool
	Audit      startupAuditReport
}

// recoverTestnetStartup блокирует владельца, применяет один проверенный пакет и отдельно сверяет результат.
func recoverTestnetStartup(ctx context.Context, db *sql.DB, owner *storage.ExecutionOwner, client *bybit.Client, initial startupAuditRequest, refresh func(context.Context) (startupAuditRequest, error)) startupRecoveryResult {
	deny := func(kind execution.FindingKind) startupRecoveryResult {
		return startupRecoveryResult{Audit: blockedAudit(kind, initial.RunID)}
	}
	s, err := storage.BeginTestnetRecovery(ctx, db, owner, initial.Scope)
	if err != nil {
		return deny("startup_owner_unavailable")
	}
	defer s.Close()
	if refresh == nil {
		return deny("fresh_audit_required")
	}
	initial.Positions = maps.Clone(initial.Positions)
	first := readTestnetStartupAudit(ctx, db, client, initial)
	if len(first.Findings) > 0 {
		return startupRecoveryResult{Audit: first}
	}
	unknown := false
	if len(first.Repairs) > 0 || len(first.verifiedCash) > 0 {
		err := storage.ApplyTestnetStartupRepairs(ctx, db, owner, startupRepairProof(first, initial), first.Repairs)
		unknown = errors.Is(err, storage.ErrTestnetRepairsUnknown)
		if err != nil && !unknown {
			return deny("startup_repairs_rejected")
		}
	}
	next, err := refresh(ctx)
	final := blockedAudit("fresh_audit_required", initial.RunID)
	if err == nil && next.End.After(initial.End) && next.Scope == initial.Scope && next.Account == initial.Account && next.RunID == initial.RunID && next.PlanHash == initial.PlanHash &&
		next.Baseline == initial.Baseline && next.AsOf.Equal(initial.AsOf) && reflect.DeepEqual(next.Positions, initial.Positions) {
		final = readTestnetStartupAudit(ctx, db, client, next)
	}
	if unknown {
		final.Findings = append(final.Findings, execution.Finding{Kind: "startup_repairs_commit_unknown", Subject: initial.RunID})
		return startupRecoveryResult{Audit: final}
	}
	if len(final.Findings) > 0 || len(final.Repairs) > 0 {
		return startupRecoveryResult{Audit: final}
	}
	if !sameVerifiedCash(first.verifiedCash, final.verifiedCash) {
		return deny("cash_changed_during_startup")
	}
	if err := s.Complete(ctx, startupRepairProof(final, next), final.observedAt); err != nil {
		if errors.Is(err, storage.ErrOwnerReconciliationRequired) {
			return deny("control_or_execution_disabled")
		}
		return deny("startup_proof_invalidated")
	}
	return startupRecoveryResult{Reconciled: true, Audit: final}
}

// startupRepairProof переносит только исходный снимок и поколения попыток завершённого аудита.
func startupRepairProof(report startupAuditReport, req startupAuditRequest) storage.TestnetRepairProof {
	return storage.TestnetRepairProof{Facts: report.facts, Limits: req.Limits, LastAttempts: report.lastAttempts, Cash: report.verifiedCash, CashFrom: report.cashFrom, CashEnd: report.cashEnd}
}

// sameVerifiedCash сравнивает точные денежные события независимо от порядка записей.
func sameVerifiedCash(a, b []execution.LedgerEntry) bool {
	if len(a) != len(b) || (a == nil) != (b == nil) {
		return false
	}
	seen := make(map[string]execution.LedgerEntry, len(a))
	for _, v := range a {
		seen[v.SourceID] = v
	}
	for _, v := range b {
		x, ok := seen[v.SourceID]
		if !ok || x.Kind != v.Kind || x.Symbol != v.Symbol || !x.OccurredAt.Equal(v.OccurredAt) || !auditEqual(x.AmountUSDT, v.AmountUSDT) {
			return false
		}
		delete(seen, v.SourceID)
	}
	return len(seen) == 0
}

// equityCashMatchesStartup сверяет обе выписки на общей части интервала.
func equityCashMatchesStartup(a startupAuditReport, w execution.EquityWindow) bool {
	if a.verifiedCash == nil {
		return true
	}
	from := a.cashFrom
	if w.From.After(from) {
		from = w.From
	}
	cut := func(rows []execution.LedgerEntry) []execution.LedgerEntry {
		matched := []execution.LedgerEntry{}
		for _, row := range rows {
			if row.OccurredAt.After(from) && row.OccurredAt.Before(a.cashEnd) && !row.OccurredAt.After(w.Until) {
				matched = append(matched, row)
			}
		}
		return matched
	}
	return sameVerifiedCash(cut(a.verifiedCash), cut(w.Cash))
}
