package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
)

// TestVerifiedEvidenceArchive проверяет подпись, интервалы и сохранение точных значений.
func TestVerifiedEvidenceArchive(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	from, cut, mid, until := time.Now().UTC().Add(-4*time.Hour), time.Now().UTC().Add(-3*time.Hour), time.Now().UTC().Add(-2*time.Hour), time.Now().UTC().Add(-time.Hour)
	base := evidenceQuery{Environment: "testnet", Account: "a", UID: "u", Strategy: "s", Run: "r", Plan: "p", Config: "c", Revision: 4}
	startupQ := base
	startupQ.Kind = "startup"
	equityQ := base
	equityQ.Kind, equityQ.From, equityQ.Until = "equity", cut, mid
	lastQ := base
	lastQ.Kind, lastQ.From, lastQ.Until = "equity", mid, until
	archive := evidenceArchive{Replies: []evidenceReply{
		{Query: startupQ, IssuedAt: until, AsOf: cut, CoveredFrom: from, CoveredUntil: until, BaselineRef: "signed-baseline", CoverageRef: "source-ledger", Positions: map[string]string{"BTCUSDT": "0.000000000000000001"}, Cash: []evidenceCash{}},
		{Query: equityQ, IssuedAt: until, AsOf: mid, CoveredFrom: cut, CoveredUntil: mid, CoverageRef: "source-ledger", Fills: []evidenceFill{{ID: "f1", At: mid, Qty: "0.000000000000000001", Price: "1", Fee: "0"}}, Cash: []evidenceCash{}, Marks: map[string]evidenceMark{"BTCUSDT": {Price: "120", EffectiveFrom: cut, VerifiedThrough: until}}},
		{Query: lastQ, IssuedAt: until, AsOf: until, CoveredFrom: mid, CoveredUntil: until, CoverageRef: "source-ledger", Fills: []evidenceFill{}, Cash: []evidenceCash{{ID: "c1", At: until, Amount: "0.000000000000000001"}}, Marks: map[string]evidenceMark{"BTCUSDT": {Price: "123.456789", EffectiveFrom: until, VerifiedThrough: until}}},
	}}
	raw, _ := json.Marshal(archive)
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw))
	verified, err := newVerifiedEvidenceArchive(raw, sig, pub)
	if err != nil {
		t.Fatal(err)
	}
	q := equityQ
	q.Until = until
	q.Nonce = "one-use"
	late := archive
	late.Replies = append([]evidenceReply(nil), archive.Replies...)
	for i := range late.Replies {
		late.Replies[i].IssuedAt = until.Add(time.Hour)
	}
	late.Replies[1].Marks = map[string]evidenceMark{"BTCUSDT": {Price: "120", EffectiveFrom: cut, VerifiedThrough: until.Add(time.Minute)}}
	late.Replies[2].Marks = map[string]evidenceMark{"BTCUSDT": {Price: "123.456789", EffectiveFrom: until, VerifiedThrough: until.Add(time.Minute)}}
	lateRaw, _ := json.Marshal(late)
	lateVerified, err := newVerifiedEvidenceArchive(lateRaw, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, lateRaw)), pub)
	if err != nil {
		t.Fatal(err)
	}
	lateQuery := q
	lateQuery.Nonce = "late-mark"
	lateReply, err := lateVerified.Lookup(context.Background(), lateQuery)
	if err != nil || !lateReply.Marks["BTCUSDT"].VerifiedThrough.Equal(until) {
		t.Fatalf("late verified mark not clipped to final cutoff: %+v %v", lateReply.Marks, err)
	}
	got, err := verified.Lookup(context.Background(), q)
	if err != nil || got.Query.Nonce != q.Nonce || got.Marks["BTCUSDT"].Price != "123.456789" || len(got.Fills) != 1 || got.Fills[0].Qty != "0.000000000000000001" || len(got.Cash) != 1 {
		t.Fatalf("lookup: %+v %v", got, err)
	}
	flat := archive
	flat.Replies = append([]evidenceReply(nil), archive.Replies...)
	flat.Replies[0].Positions = map[string]string{}
	for i := 1; i < len(flat.Replies); i++ {
		flat.Replies[i].Fills = []evidenceFill{}
		flat.Replies[i].Cash = []evidenceCash{}
		flat.Replies[i].Marks = map[string]evidenceMark{}
	}
	flatRaw, _ := json.Marshal(flat)
	flatVerified, err := newVerifiedEvidenceArchive(flatRaw, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, flatRaw)), pub)
	if err != nil {
		t.Fatalf("empty positions/marks rejected: %v", err)
	}
	flatQuery := equityQ
	flatQuery.Until, flatQuery.Nonce = until, "flat"
	flatReply, err := flatVerified.Lookup(context.Background(), flatQuery)
	if err != nil || flatReply.Marks == nil || len(flatReply.Marks) != 0 {
		t.Fatalf("flat mark set: %+v %v", flatReply.Marks, err)
	}
	emptyInterval := flatQuery
	emptyInterval.From = until
	if _, err := flatVerified.Lookup(context.Background(), emptyInterval); err != nil {
		t.Fatalf("empty flat cutoff rejected: %v", err)
	}
	missingPositions := flat
	missingPositions.Replies = append([]evidenceReply(nil), flat.Replies...)
	missingPositions.Replies[0].Positions = nil
	missingRaw, _ := json.Marshal(missingPositions)
	if _, err := newVerifiedEvidenceArchive(missingRaw, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, missingRaw)), pub); err == nil {
		t.Fatal("nil positions accepted as flat baseline")
	}
	amount, err := model.ParseAmount("100")
	if err != nil {
		t.Fatal(err)
	}
	price, err := model.ParsePrice("10")
	if err != nil {
		t.Fatal(err)
	}
	qty, err := model.ParseQty("1")
	if err != nil {
		t.Fatal(err)
	}
	snapshotInput := model.SnapshotInput{Environment: "testnet", AccountID: "a", ConfigVersion: "v1", CapturedAt: cut, Equity: amount,
		Prices: map[string]model.Decimal{"BTCUSDT": price}, Positions: map[string]model.Decimal{}}
	flatSnapshot, err := model.NewPortfolioSnapshot(snapshotInput)
	if err != nil {
		t.Fatal(err)
	}
	window := execution.EquityWindow{From: cut, Until: until, Fills: []model.ConfirmedFill{}, Cash: []execution.LedgerEntry{}, Marks: map[string]execution.MarkObservation{}}
	if _, err := execution.ProjectReconciledEquity(flatSnapshot, window); err != nil {
		t.Fatalf("flat equity rejected without marks: %v", err)
	}
	snapshotInput.Positions = map[string]model.Decimal{"BTCUSDT": qty}
	longSnapshot, err := model.NewPortfolioSnapshot(snapshotInput)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := execution.ProjectReconciledEquity(longSnapshot, window); err == nil {
		t.Fatal("LONG equity accepted without a mark")
	}
	q.From, q.Until, q.Nonce = mid.Add(time.Minute), until.Add(-time.Nanosecond), "prior-mark"
	prior, err := verified.Lookup(context.Background(), q)
	if err != nil || prior.Marks["BTCUSDT"].Price != "120" {
		t.Fatalf("ранний mark не покрыл cutoff после своего data-window: %+v %v", prior.Marks, err)
	}
	q.Until, q.Nonce = until, "boundary-mark"
	boundary, err := verified.Lookup(context.Background(), q)
	if err != nil || boundary.Marks["BTCUSDT"].Price != "123.456789" {
		t.Fatalf("новый mark не применён на включительной границе: %+v %v", boundary.Marks, err)
	}
	startupQ.Nonce, startupQ.Until = "poll", until
	baseline, err := verified.Lookup(context.Background(), startupQ)
	if err != nil || !baseline.AsOf.Equal(cut) || len(baseline.Cash) != 0 {
		t.Fatalf("startup projection: %+v %v", baseline, err)
	}
	q.Until = until.Add(time.Nanosecond)
	if _, err := verified.Lookup(context.Background(), q); err == nil {
		t.Fatal("uncovered cutoff accepted")
	}
	if _, err := newVerifiedEvidenceArchive(raw, base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize)), pub); err == nil {
		t.Fatal("bad signature accepted")
	}
	for _, shift := range []time.Duration{-time.Second, time.Second} {
		broken := archive
		broken.Replies = append([]evidenceReply(nil), archive.Replies...)
		broken.Replies[1].Query.From = cut.Add(shift)
		broken.Replies[1].CoveredFrom = cut.Add(shift)
		encoded, _ := json.Marshal(broken)
		if _, err := newVerifiedEvidenceArchive(encoded, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, encoded)), pub); err == nil {
			t.Fatalf("accepted interval shift %s", shift)
		}
	}
	gap := archive
	gap.Replies = append([]evidenceReply(nil), archive.Replies...)
	gap.Replies[1].Marks = map[string]evidenceMark{"BTCUSDT": {Price: "120", EffectiveFrom: cut, VerifiedThrough: mid}}
	gap.Replies[2].Marks = map[string]evidenceMark{"BTCUSDT": {Price: "123.456789", EffectiveFrom: until, VerifiedThrough: until}}
	gapRaw, _ := json.Marshal(gap)
	gapVerified, err := newVerifiedEvidenceArchive(gapRaw, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, gapRaw)), pub)
	if err != nil {
		t.Fatal(err)
	}
	gapQuery := equityQ
	gapQuery.From, gapQuery.Until, gapQuery.Nonce = mid.Add(time.Minute), mid.Add(30*time.Minute), "mark-gap"
	gapReply, err := gapVerified.Lookup(context.Background(), gapQuery)
	if err != nil || len(gapReply.Marks) != 0 {
		t.Fatalf("mark gap projection: %+v %v", gapReply.Marks, err)
	}
	gapSnapshotInput := snapshotInput
	gapSnapshotInput.CapturedAt = gapQuery.From
	gapLongSnapshot, err := model.NewPortfolioSnapshot(gapSnapshotInput)
	if err != nil {
		t.Fatal(err)
	}
	gapWindow := execution.EquityWindow{From: gapQuery.From, Until: gapQuery.Until, Fills: []model.ConfirmedFill{},
		Cash: []execution.LedgerEntry{}, Marks: map[string]execution.MarkObservation{}}
	if _, err := execution.ProjectReconciledEquity(gapLongSnapshot, gapWindow); err == nil {
		t.Fatal("LONG equity accepted after mark gap")
	}
	conflict := archive
	conflict.Replies = append([]evidenceReply(nil), archive.Replies...)
	conflict.Replies[2].Marks = map[string]evidenceMark{"BTCUSDT": {Price: "123.456789", EffectiveFrom: cut, VerifiedThrough: until}}
	conflictRaw, _ := json.Marshal(conflict)
	conflictVerified, err := newVerifiedEvidenceArchive(conflictRaw, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, conflictRaw)), pub)
	if err != nil {
		t.Fatal(err)
	}
	markQuery := equityQ
	markQuery.From, markQuery.Until, markQuery.Nonce = mid.Add(time.Minute), until, "same-boundary"
	if _, err := conflictVerified.Lookup(context.Background(), markQuery); err == nil {
		t.Fatal("conflicting marks with the same effective boundary accepted")
	}
	equivalent := archive
	equivalent.Replies = append([]evidenceReply(nil), archive.Replies...)
	equivalent.Replies[2].Marks = map[string]evidenceMark{"BTCUSDT": {Price: "120.00", EffectiveFrom: cut, VerifiedThrough: until}}
	equivalentRaw, _ := json.Marshal(equivalent)
	equivalentVerified, err := newVerifiedEvidenceArchive(equivalentRaw, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, equivalentRaw)), pub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := equivalentVerified.Lookup(context.Background(), markQuery); err != nil {
		t.Fatalf("numerically equal marks rejected: %v", err)
	}
}

// TestEvidenceRegistryHandler проверяет подпись ответа протокола и обязательные поля запроса.
func TestEvidenceRegistryHandler(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	now := time.Now().UTC()
	base := evidenceQuery{Environment: "testnet", Account: "a", UID: "u", Strategy: "s", Run: "r", Plan: "p", Config: "c", Revision: 1}
	archive := &evidenceArchive{Replies: []evidenceReply{{Query: evidenceQuery{Kind: "startup", Environment: "testnet", Account: "a", UID: "u", Strategy: "s", Run: "r", Plan: "p", Config: "c", Revision: 1}, IssuedAt: now, AsOf: now.Add(-time.Minute), CoveredFrom: now.Add(-time.Hour), CoveredUntil: now, BaselineRef: "base", CoverageRef: "coverage", Positions: map[string]string{"BTCUSDT": "0"}, Cash: []evidenceCash{}}}}
	q := base
	q.Kind, q.Nonce = "startup", "n"
	body, _ := json.Marshal(q)
	req := httptest.NewRequest("POST", "/v1/evidence", bytesReader(body))
	res := httptest.NewRecorder()
	evidenceRegistryHandler{archive: archive, key: priv, now: func() time.Time { return now }, maxAge: time.Minute}.ServeHTTP(res, req)
	var reply evidenceReply
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &reply) != nil {
		t.Fatalf("response: %d %s", res.Code, res.Body.String())
	}
	sig, _ := base64.StdEncoding.DecodeString(res.Header().Get("X-Momentum-Evidence-Signature"))
	if !ed25519.Verify(pub, res.Body.Bytes(), sig) || reply.Query.Nonce != "n" {
		t.Fatal("response signature or nonce invalid")
	}
}

type evidenceLookupFunc func(context.Context, evidenceQuery) (evidenceReply, error)

// Lookup выполняет тестовый запрос к архиву и позволяет детерминированно менять часы во время чтения.
func (f evidenceLookupFunc) Lookup(ctx context.Context, q evidenceQuery) (evidenceReply, error) {
	return f(ctx, q)
}

// TestEvidenceRegistryUsesCurrentTimeAfterLookup проверяет часы после архивного чтения и запрещает истинно будущие данные.
func TestEvidenceRegistryUsesCurrentTimeAfterLookup(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Unix(1_700_000_000, 0).UTC()
	issued := started.Add(time.Second)
	current := started
	q := evidenceQuery{Kind: "startup", Environment: "testnet", Account: "a", UID: "u", Strategy: "s", Run: "r", Plan: "p", Config: "c", Revision: 1, Nonce: "n"}
	reply := evidenceReply{IssuedAt: issued, AsOf: started.Add(-time.Minute), CoveredFrom: started.Add(-time.Hour), CoveredUntil: started.Add(-time.Second),
		BaselineRef: "base", CoverageRef: "coverage", Positions: map[string]string{"BTCUSDT": "0"}, Cash: []evidenceCash{}}
	lookup := evidenceLookupFunc(func(_ context.Context, query evidenceQuery) (evidenceReply, error) {
		current = issued
		reply.Query = query
		return reply, nil
	})
	body, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	handler := evidenceRegistryHandler{archive: lookup, key: priv, now: func() time.Time { return current }, maxAge: time.Minute}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest("POST", "/v1/evidence", bytesReader(body)))
	if response.Code != 200 {
		t.Fatalf("новый ответ после Lookup отклонён: %d %s", response.Code, response.Body.String())
	}
	signature, err := base64.StdEncoding.DecodeString(response.Header().Get("X-Momentum-Evidence-Signature"))
	if err != nil || !ed25519.Verify(pub, response.Body.Bytes(), signature) {
		t.Fatal("ответ с актуальными часами не подписан")
	}
	future := reply
	future.IssuedAt = current.Add(time.Second)
	futureArchive := evidenceLookupFunc(func(_ context.Context, query evidenceQuery) (evidenceReply, error) {
		future.Query = query
		return future, nil
	})
	handler.archive = futureArchive
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest("POST", "/v1/evidence", bytesReader(body)))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("действительно будущая подпись принята: %d %s", response.Code, response.Body.String())
	}
}

// bytesReader создаёт независимый поток запроса.
func bytesReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }
