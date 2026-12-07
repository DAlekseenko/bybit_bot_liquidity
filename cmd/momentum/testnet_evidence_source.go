package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

const evidenceLimit = 2 << 20

var errEvidence = errors.New("independent Testnet evidence unavailable or invalid")

type evidenceQuery struct {
	Kind, Nonce, Environment, Account, UID, Strategy, Run, Plan, Config string
	Revision                                                            uint64
	From, Until                                                         time.Time
}

type evidenceReply struct {
	Query                                     evidenceQuery
	IssuedAt, AsOf, CoveredFrom, CoveredUntil time.Time
	BaselineRef, CoverageRef                  string
	Positions                                 map[string]string
	Fills                                     []evidenceFill
	Cash                                      []evidenceCash
	Marks                                     map[string]evidenceMark
}

type evidenceFill struct {
	ID, Symbol      string
	Side            model.FillSide
	At              time.Time
	Qty, Price, Fee string
}

type evidenceMark struct {
	Price                          string
	EffectiveFrom, VerifiedThrough time.Time
}

type evidenceCash struct {
	Kind       execution.LedgerKind
	ID, Symbol string
	At         time.Time
	Amount     string
}

type socketEvidence struct {
	client     *http.Client
	key        ed25519.PublicKey
	now        func() time.Time
	maxAge     time.Duration
	startupMu  sync.Mutex
	startupEnd time.Time
}

// newSocketEvidence подключает локальный операторский источник с закреплённым публичным ключом.
func newSocketEvidence(path, pin string, now func() time.Time, maxAge, timeout time.Duration) (*socketEvidence, error) {
	key, err := base64.StdEncoding.Strict().DecodeString(pin)
	if err != nil || len(key) != ed25519.PublicKeySize || !filepath.IsAbs(path) || now == nil || maxAge <= 0 || timeout <= 0 {
		return nil, errEvidence
	}
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
	client := &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return &socketEvidence{client: client, key: key, now: now, maxAge: maxAge}, nil
}

// query запрашивает подписанный ответ, привязанный к счёту, допуску и одноразовому запросу.
func (s *socketEvidence) query(ctx context.Context, kind string, a storage.TestnetPlanApproval, account bybit.StartupAccountMapping, from, until time.Time) (evidenceReply, error) {
	var reply evidenceReply
	if a.Scope.Environment != "testnet" || account.AccountID != a.Scope.AccountID || account.UID == "" {
		return reply, errEvidence
	}
	q := evidenceQuery{Kind: kind, Nonce: rand.Text(), Environment: a.Scope.Environment, Account: account.AccountID,
		UID: account.UID, Strategy: a.Scope.StrategyID, Run: a.RunID, Plan: a.PlanHash, Config: a.ConfigHash,
		Revision: a.ControlRevision, From: from.UTC(), Until: until.UTC()}
	body, err := json.Marshal(q)
	if err != nil {
		return reply, errEvidence
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://momentum-evidence/v1/evidence", bytes.NewReader(body))
	if err != nil {
		return reply, errEvidence
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return reply, errEvidence
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, evidenceLimit+1))
	signature, sigErr := base64.StdEncoding.Strict().DecodeString(res.Header.Get("X-Momentum-Evidence-Signature"))
	if err != nil || sigErr != nil || res.StatusCode != http.StatusOK || len(raw) > evidenceLimit ||
		!ed25519.Verify(s.key, raw, signature) || json.Unmarshal(raw, &reply) != nil || reply.Query != q {
		return evidenceReply{}, errEvidence
	}
	now := s.now()
	if reply.IssuedAt.IsZero() || reply.IssuedAt.After(now) || now.Sub(reply.IssuedAt) > s.maxAge ||
		reply.CoveredFrom.IsZero() || reply.CoveredUntil.Before(reply.CoveredFrom) || reply.CoveredUntil.After(reply.IssuedAt) ||
		now.Sub(reply.CoveredUntil) > s.maxAge || reply.CoverageRef == "" {
		return evidenceReply{}, errEvidence
	}
	return reply, nil
}

// Audit получает абсолютные позиции и подтверждённый непрерывный интервал истории.
func (s *socketEvidence) Audit(ctx context.Context, a storage.TestnetPlanApproval, account bybit.StartupAccountMapping) (startupAuditRequest, error) {
	s.startupMu.Lock()
	defer s.startupMu.Unlock()
	r, err := s.query(ctx, "startup", a, account, time.Time{}, s.startupEnd)
	if err != nil || r.BaselineRef == "" || !r.CoveredUntil.After(s.startupEnd) || r.AsOf.IsZero() || r.CoveredFrom.After(r.AsOf) || !r.AsOf.Before(r.CoveredUntil) || r.Positions == nil {
		return startupAuditRequest{}, errEvidence
	}
	cash, err := parseEvidenceCash(r.Cash, r.AsOf, r.CoveredUntil, false)
	if err != nil {
		return startupAuditRequest{}, err
	}
	p := make(map[string]model.Decimal, len(r.Positions))
	for symbol, value := range r.Positions {
		qty, err := model.ParseQty(value)
		if err != nil {
			return startupAuditRequest{}, errEvidence
		}
		p[symbol] = qty
	}
	s.startupEnd = r.CoveredUntil
	return startupAuditRequest{Scope: a.Scope, Account: account, RunID: a.RunID, PlanHash: a.PlanHash, AsOf: r.AsOf,
		Baseline:  auditSource{Environment: "testnet", Account: account, Reference: r.BaselineRef},
		Coverage:  auditSource{Environment: "testnet", Account: account, Reference: r.CoverageRef},
		Positions: p, Cash: cash, CoveredFrom: r.CoveredFrom, CoveredUntil: r.CoveredUntil, End: r.CoveredUntil,
		Limits: storage.TestnetFactsLimits{MaxIntents: 4000, MaxFills: 10000}, MaxPages: 500, MaxRecords: 20000}, nil
}

// Equity читает полный набор записей до точного момента сравнения и передаёт его учёту.
func (s *socketEvidence) Equity(ctx context.Context, a storage.TestnetPlanApproval, account bybit.StartupAccountMapping, from, until time.Time) (execution.EquityWindow, auditSource, error) {
	w := execution.EquityWindow{From: from, Until: until}
	r, err := s.query(ctx, "equity", a, account, from, until)
	if err != nil || from.IsZero() || until.Before(from) || r.CoveredFrom.After(from) || r.CoveredUntil.Before(until) ||
		r.Fills == nil || r.Cash == nil || r.Marks == nil || !r.AsOf.Equal(until) {
		return w, auditSource{}, errEvidence
	}
	w.Fills = make([]model.ConfirmedFill, 0, len(r.Fills))
	w.Cash, err = parseEvidenceCash(r.Cash, from, until, true)
	if err != nil {
		return w, auditSource{}, err
	}
	w.Marks = make(map[string]execution.MarkObservation, len(r.Marks))
	for _, f := range r.Fills {
		qty, qerr := model.ParseQty(f.Qty)
		price, perr := model.ParsePrice(f.Price)
		fee, ferr := model.ParseAmount(f.Fee)
		if qerr != nil || perr != nil || ferr != nil {
			return w, auditSource{}, errEvidence
		}
		w.Fills = append(w.Fills, model.ConfirmedFill{ExecutionID: f.ID, Symbol: f.Symbol, Side: f.Side, ExecutedAt: f.At, Quantity: qty, ExecutionPrice: price, FeeUSDT: fee})
	}
	for symbol, mark := range r.Marks {
		price, err := model.ParsePrice(mark.Price)
		if err != nil || mark.EffectiveFrom.IsZero() || mark.EffectiveFrom.After(until) || mark.VerifiedThrough.Before(until) || mark.VerifiedThrough.After(r.CoveredUntil) {
			return w, auditSource{}, errEvidence
		}
		w.Marks[symbol] = execution.MarkObservation{Price: price, Time: until}
	}
	return w, auditSource{Environment: "testnet", Account: account, Reference: r.CoverageRef}, nil
}

// parseEvidenceCash требует полный диапазон и точные уникальные денежные события.
func parseEvidenceCash(rows []evidenceCash, from, until time.Time, inclusiveEnd bool) ([]execution.LedgerEntry, error) {
	if rows == nil {
		return nil, errEvidence
	}
	cash := make([]execution.LedgerEntry, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		amount, err := model.ParseAmount(row.Amount)
		if err != nil || row.ID == "" || seen[row.ID] || !row.At.After(from) || row.At.After(until) || (!inclusiveEnd && row.At.Equal(until)) ||
			(row.Kind != execution.LedgerFunding && row.Kind != execution.LedgerTransfer) || (row.Kind == execution.LedgerFunding) != (row.Symbol != "") {
			return nil, errEvidence
		}
		seen[row.ID] = true
		cash = append(cash, execution.LedgerEntry{Kind: row.Kind, SourceID: row.ID, Symbol: row.Symbol, AmountUSDT: amount, OccurredAt: row.At})
	}
	return cash, nil
}
