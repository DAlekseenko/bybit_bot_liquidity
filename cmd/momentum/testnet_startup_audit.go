package main

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/recovery"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// auditSource связывает свидетельство доверенного сервера с конкретным счётом и источником.
type auditSource struct {
	Environment string
	Account     bybit.StartupAccountMapping
	Reference   string
}

// startupAuditRequest задаётся сервером, включая проверенные исходные позиции и покрытие истории.
type startupAuditRequest struct {
	Scope                                storage.ControlScope
	RunID, PlanHash                      string
	Account                              bybit.StartupAccountMapping
	Baseline, Coverage                   auditSource
	Positions                            map[string]model.Decimal
	Cash                                 []execution.LedgerEntry
	AsOf, CoveredFrom, CoveredUntil, End time.Time
	Limits                               storage.TestnetFactsLimits
	MaxPages, MaxRecords                 int
}

// startupAuditReport содержит только диагностические предложения, без права на исполнение.
type startupAuditReport struct {
	observedAt        time.Time
	verifiedPositions map[string]model.Decimal
	verifiedOrders    map[string]model.AccountOrder
	verifiedCash      []execution.LedgerEntry
	cashFrom, cashEnd time.Time
	facts             storage.TestnetAccountFacts
	lastAttempts      map[string]int64
	Findings          []execution.Finding
	Repairs           []execution.Repair
}

// blockedAudit описывает проверку, которую необходимо выполнить до повторной диагностики.
func blockedAudit(kind execution.FindingKind, subject string) startupAuditReport {
	return startupAuditReport{Findings: []execution.Finding{{Kind: kind, Subject: subject}}}
}

// readTestnetStartupAudit сверяет факты PostgreSQL и текущего ключа Testnet без изменения состояния.
func readTestnetStartupAudit(ctx context.Context, db *sql.DB, client *bybit.Client, r startupAuditRequest) startupAuditReport {
	if r.Scope.Environment != "testnet" || r.Account.AccountID != r.Scope.AccountID || r.Account.UID == "" {
		return blockedAudit("account_scope_unverified", r.Scope.AccountID)
	}
	validSource := func(s auditSource) bool {
		return s.Environment == r.Scope.Environment && s.Account == r.Account && strings.TrimSpace(s.Reference) != ""
	}
	if !validSource(r.Baseline) || r.Positions == nil || r.AsOf.IsZero() {
		return blockedAudit("baseline_unverified", r.Scope.AccountID)
	}
	if !validSource(r.Coverage) || r.CoveredFrom.IsZero() || r.CoveredFrom.After(r.AsOf) || r.CoveredUntil.Before(r.End) || !r.AsOf.Before(r.End) {
		return blockedAudit("history_coverage_unverified", r.Scope.AccountID)
	}
	f, err := storage.ReadTestnetAccountFacts(ctx, db, r.Scope, r.RunID, r.Limits)
	if err != nil {
		return blockedAudit("storage_facts_unavailable", r.RunID)
	}
	if f.Binding.Plan.Plan.Hash() != r.PlanHash {
		return blockedAudit(execution.FindingStalePlan, r.RunID)
	}
	cfg := f.Binding.Config.Values()
	allowed := map[string]bool{}
	for _, s := range cfg.Symbols {
		allowed[s] = true
	}
	symbols := maps.Clone(allowed)
	for _, it := range f.Intents {
		symbols[it.Symbol] = true
	}
	for _, s := range slices.Sorted(maps.Keys(r.Positions)) {
		if !allowed[s] && !auditEqual(r.Positions[s], model.Zero()) {
			return blockedAudit(execution.FindingForeignPosition, s)
		}
		symbols[s] = true
	}
	e, err := client.ReadBoundMomentumStartupEvidence(ctx, r.Account, bybit.StartupEvidenceRequest{Start: r.AsOf, End: r.End, Symbols: slices.Sorted(maps.Keys(symbols)), MaxPages: r.MaxPages, MaxRecords: r.MaxRecords})
	if err != nil {
		if errors.Is(err, bybit.ErrAccountIdentityMismatch) || errors.Is(err, bybit.ErrAccountIdentityUnavailable) {
			return blockedAudit("account_identity_unverified", r.Scope.AccountID)
		}
		return blockedAudit("broker_evidence_unavailable", r.Account.AccountID)
	}
	for _, p := range e.Evidence.Inventory.Positions {
		if !allowed[p.Symbol] && !auditEqual(p.Size, model.Zero()) {
			return blockedAudit(execution.FindingForeignPosition, p.Symbol)
		}
	}
	var journal recovery.StartupJournal
	var finding *execution.Finding
	if r.Cash == nil {
		journal, finding = recovery.BuildStartupJournal(f, e.Evidence, r.Positions)
	} else {
		journal, finding = recovery.BuildStartupJournalWithCash(f, e.Evidence, r.Positions, r.Cash)
	}
	if finding != nil {
		return blockedAudit(finding.Kind, finding.Subject)
	}
	lastAttempts := map[string]int64{}
	for _, it := range journal.Input.Intents {
		switch it.State {
		case execution.StateCancelled:
			if auditEqual(journal.ExpectedFilled[it.OrderLinkID], it.Filled) {
				continue
			}
		case execution.StateFilled, execution.StateRejected, execution.StatePending:
			continue
		}
		attempts, err := storage.ReadTestnetSendAttempts(ctx, db, r.Scope.Environment, r.Scope.AccountID, it.OrderLinkID)
		if err != nil || len(attempts) == 0 {
			return blockedAudit("send_attempt_unverified", it.OrderLinkID)
		}
		lookup, why := readAuditLookup(ctx, client.LookupMomentumOrder, it, attempts, journal, r)
		if why != "" {
			return blockedAudit(why, it.OrderLinkID)
		}
		lastAttempts[it.OrderLinkID] = attempts[len(attempts)-1].Number
		journal.Input.Lookups[it.OrderLinkID] = lookup
	}
	// Между снимком PostgreSQL и последним ответом биржи могли смениться план или control.
	latest, err := storage.ReadTestnetRunBinding(ctx, db, r.Scope, r.RunID)
	if err != nil {
		return blockedAudit("storage_facts_unavailable", r.RunID)
	}
	if latest.Plan.Plan.Hash() != r.PlanHash {
		return blockedAudit(execution.FindingStalePlan, r.RunID)
	}
	if latest.Control != f.Binding.Control {
		return blockedAudit("control_revision_changed", r.RunID)
	}
	now := time.Now().UTC()
	earliest := r.End
	for _, stamp := range []time.Time{r.End, e.VerifiedAt, e.Evidence.OldestServerTime} {
		if stamp.Before(earliest) {
			earliest = stamp
		}
		if stamp.After(now) || now.Sub(stamp) > cfg.Testnet.MaxDataAge {
			return blockedAudit("broker_evidence_stale", r.Scope.AccountID)
		}
	}
	if ctx.Err() != nil {
		return blockedAudit("audit_interrupted", r.RunID)
	}
	report := execution.ReconcileStartup(journal.Input)
	result := startupAuditReport{Findings: report.Findings, Repairs: report.Repairs, facts: f, lastAttempts: lastAttempts, observedAt: earliest,
		verifiedCash: slices.Clone(r.Cash), cashFrom: r.AsOf, cashEnd: r.End}
	if len(result.Findings) == 0 && len(result.Repairs) == 0 {
		result.verifiedPositions = maps.Clone(journal.Input.Positions)
		result.verifiedOrders = maps.Clone(journal.ActiveOrders)
	}
	return result
}

// auditLookup читает одну подтверждённую запись на границе сохранённой попытки.
type auditLookup func(context.Context, string, string, time.Time) (bybit.OrderRecord, bool, error)

// readAuditLookup сверяет все сохранённые попытки одной заявки с исполнениями и инвентарём счёта.
func readAuditLookup(ctx context.Context, lookup auditLookup, it execution.StoredIntent, attempts []storage.TestnetSendAttempt, j recovery.StartupJournal, r startupAuditRequest) (execution.BrokerLookup, execution.FindingKind) {
	var none execution.BrokerLookup
	var match bybit.OrderRecord
	if len(attempts) == 0 {
		return none, "send_attempt_unverified"
	}
	for i, a := range attempts {
		if a.Number != int64(i+1) || a.StartedAt.IsZero() || !a.StartedAt.Before(r.End) {
			return none, "send_attempt_unverified"
		}
		row, found, err := lookup(ctx, it.Symbol, it.OrderLinkID, a.StartedAt)
		if !found && errors.Is(err, bybit.ErrOrderAbsenceUnconfirmed) {
			continue
		}
		if err != nil {
			return none, "lookup_unverified"
		}
		if !found {
			continue
		}
		if !validAuditOrder(it, row, r.End) || row.CreatedAt.Before(attempts[0].StartedAt.Add(-time.Minute)) || !auditEqual(row.CumExecQty, j.ExpectedFilled[it.OrderLinkID]) ||
			(match.OrderID != "" && (match.OrderID != row.OrderID || match.Status != row.Status || !match.UpdatedAt.Equal(row.UpdatedAt))) {
			return none, "lookup_conflict"
		}
		match = row
	}
	if id := j.OrderIDs[it.OrderLinkID]; id != "" && id != match.OrderID {
		return none, "lookup_conflict"
	}
	if match.OrderID == "" {
		return none, execution.FindingSendUnconfirmed
	}
	if it.State == execution.StateCancelled && (match.Status != "Cancelled" && match.Status != "PartiallyFilledCanceled" && match.Status != "Deactivated" && match.Status != "Filled") {
		return none, "lookup_conflict"
	}
	active := match.Status == "New" || match.Status == "PartiallyFilled" || match.Status == "Untriggered"
	o, seen := j.ActiveOrders[it.OrderLinkID]
	if seen != active || (seen && (o.OrderID != match.OrderID || o.Status != match.Status)) {
		return none, "inventory_lookup_conflict"
	}
	return execution.BrokerLookup{Found: true, Status: match.Status, CumExecQty: match.CumExecQty}, ""
}

// validAuditOrder проверяет статус, времена, сторону и количество найденной заявки.
func validAuditOrder(it execution.StoredIntent, row bybit.OrderRecord, end time.Time) bool {
	n, err := row.CumExecQty.Cmp(it.Quantity)
	z, zErr := row.CumExecQty.Cmp(model.Zero())
	if err != nil || zErr != nil || n > 0 || z < 0 {
		return false
	}
	switch row.Status {
	case "Filled":
		if n != 0 {
			return false
		}
	case "PartiallyFilled", "PartiallyFilledCanceled":
		if z == 0 || n == 0 {
			return false
		}
	case "New", "Rejected", "Untriggered":
		if z != 0 {
			return false
		}
	case "Cancelled", "Deactivated":
	default:
		return false
	}
	side := map[model.FillSide]string{model.FillBuy: "Buy", model.FillSell: "Sell"}[it.Side]
	return row.OrderID != "" && row.OrderLinkID == it.OrderLinkID && row.Symbol == it.Symbol && row.Side == side && auditEqual(row.Qty, it.Quantity) && !row.UpdatedAt.Before(row.CreatedAt) && row.UpdatedAt.Before(end)
}

// auditEqual сравнивает точные значения и отклоняет неинициализированные числа.
func auditEqual(a, b model.Decimal) bool {
	n, err := a.Cmp(b)
	return err == nil && n == 0
}
