package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
)

var errEvidenceArchive = errors.New("verified evidence archive unavailable or invalid")

type evidenceArchiveStore interface {
	Lookup(context.Context, evidenceQuery) (evidenceReply, error)
}

type evidenceArchive struct{ Replies []evidenceReply }

// newVerifiedEvidenceArchive проверяет подпись и непрерывность неизменяемого архива.
func newVerifiedEvidenceArchive(raw []byte, signature string, key ed25519.PublicKey) (*evidenceArchive, error) {
	sig, err := base64.StdEncoding.Strict().DecodeString(signature)
	if err != nil || len(raw) > evidenceLimit || len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, raw, sig) {
		return nil, errEvidenceArchive
	}
	var a evidenceArchive
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&a) != nil || !atEnd(d) || len(a.Replies) == 0 || a.validate() != nil {
		return nil, errEvidenceArchive
	}
	return &a, nil
}

// atEnd запрещает дополнительные JSON-объекты после ожидаемого документа.
func atEnd(d *json.Decoder) bool {
	var extra any
	return d.Decode(&extra) == io.EOF
}

// validate проверяет привязку, контрольную точку и сплошные интервалы источника.
func (a evidenceArchive) validate() error {
	var start *evidenceReply
	var windows []evidenceReply
	for i := range a.Replies {
		r := a.Replies[i]
		if !validEvidenceScope(r.Query) || r.IssuedAt.IsZero() || r.CoveredFrom.IsZero() || r.CoveredUntil.After(r.IssuedAt) || !r.CoveredUntil.After(r.CoveredFrom) || r.CoverageRef == "" {
			return errEvidenceArchive
		}
		if r.Query.Kind == "startup" {
			if start != nil || r.BaselineRef == "" || len(r.Positions) == 0 || r.Cash == nil || r.AsOf.IsZero() || r.AsOf.Before(r.CoveredFrom) || !r.AsOf.Before(r.CoveredUntil) {
				return errEvidenceArchive
			}
			for symbol, qty := range r.Positions {
				if symbol == "" || qty == "" {
					return errEvidenceArchive
				}
			}
			start = &a.Replies[i]
		} else if r.Query.Kind == "equity" {
			if r.Query.From.IsZero() || !r.Query.Until.After(r.Query.From) || !r.AsOf.Equal(r.Query.Until) || !r.CoveredFrom.Equal(r.Query.From) || !r.CoveredUntil.Equal(r.Query.Until) || r.Fills == nil || r.Cash == nil || len(r.Marks) == 0 {
				return errEvidenceArchive
			}
			windows = append(windows, r)
		} else {
			return errEvidenceArchive
		}
	}
	if start == nil || len(windows) == 0 {
		return errEvidenceArchive
	}
	sort.Slice(windows, func(i, j int) bool { return windows[i].Query.From.Before(windows[j].Query.From) })
	if !sameEvidenceScope(start.Query, windows[0].Query) || !windows[0].Query.From.Equal(start.AsOf) {
		return errEvidenceArchive
	}
	fills, cash := map[string]bool{}, map[string]bool{}
	for i, w := range windows {
		if !sameEvidenceScope(start.Query, w.Query) || w.CoverageRef != start.CoverageRef || w.IssuedAt.After(start.IssuedAt) || i > 0 && !w.Query.From.Equal(windows[i-1].Query.Until) {
			return errEvidenceArchive
		}
		for _, f := range w.Fills {
			if f.ID == "" || f.At.IsZero() || f.At.After(w.Query.Until) || !f.At.After(w.Query.From) || fills[f.ID] {
				return errEvidenceArchive
			}
			fills[f.ID] = true
		}
		for _, c := range w.Cash {
			if c.ID == "" || c.At.IsZero() || c.At.After(w.Query.Until) || !c.At.After(w.Query.From) || cash[c.ID] {
				return errEvidenceArchive
			}
			cash[c.ID] = true
		}
		for symbol, mark := range w.Marks {
			if symbol == "" || mark.Price == "" || mark.EffectiveFrom.IsZero() || mark.EffectiveFrom.After(w.Query.Until) || mark.VerifiedThrough.Before(w.Query.Until) || mark.VerifiedThrough.After(w.IssuedAt) {
				return errEvidenceArchive
			}
		}
	}
	last := windows[len(windows)-1]
	if !last.Query.Until.Equal(start.CoveredUntil) {
		return errEvidenceArchive
	}
	return nil
}

// validEvidenceScope требует полную идентичность Testnet-счёта и запуска.
func validEvidenceScope(q evidenceQuery) bool {
	return q.Environment == "testnet" && q.Account != "" && q.UID != "" && q.Strategy != "" && q.Run != "" && q.Plan != "" && q.Config != "" && q.Revision > 0
}

// Lookup строит точный срез из смежных подписанных окон без повторов границ.
func (a *evidenceArchive) Lookup(ctx context.Context, q evidenceQuery) (evidenceReply, error) {
	if ctx.Err() != nil || !validEvidenceScope(q) || q.Nonce == "" {
		return evidenceReply{}, errEvidenceArchive
	}
	var start *evidenceReply
	var windows []evidenceReply
	for i := range a.Replies {
		r := &a.Replies[i]
		if !sameEvidenceScope(r.Query, q) {
			continue
		}
		if r.Query.Kind == "startup" {
			start = r
		} else if r.Query.Kind == "equity" {
			windows = append(windows, *r)
		}
	}
	if start == nil {
		return evidenceReply{}, errEvidenceArchive
	}
	if q.Kind == "startup" {
		if !q.From.IsZero() {
			return evidenceReply{}, errEvidenceArchive
		}
		r := *start
		r.Query = q
		r.Cash = []evidenceCash{}
		for _, w := range windows {
			r.Cash = append(r.Cash, filterStartupCash(w.Cash, start.AsOf, start.CoveredUntil)...)
		}
		return r, nil
	}
	if q.Kind != "equity" || q.From.Before(start.AsOf) || !q.Until.After(q.From) || q.Until.After(start.CoveredUntil) {
		return evidenceReply{}, errEvidenceArchive
	}
	sort.Slice(windows, func(i, j int) bool { return windows[i].Query.From.Before(windows[j].Query.From) })
	r := evidenceReply{Query: q, IssuedAt: start.IssuedAt, AsOf: q.Until, CoveredFrom: start.CoveredFrom, CoveredUntil: start.CoveredUntil, BaselineRef: start.BaselineRef, CoverageRef: start.CoverageRef, Fills: []evidenceFill{}, Cash: []evidenceCash{}, Marks: map[string]evidenceMark{}}
	cursor := q.From
	for _, w := range windows {
		if !w.Query.Until.After(cursor) || !w.Query.From.Before(q.Until) {
			continue
		}
		if w.Query.From.After(cursor) {
			return evidenceReply{}, errEvidenceArchive
		}
		for _, f := range w.Fills {
			if f.At.After(q.From) && !f.At.After(q.Until) {
				r.Fills = append(r.Fills, f)
			}
		}
		for _, c := range w.Cash {
			if c.At.After(q.From) && !c.At.After(q.Until) {
				r.Cash = append(r.Cash, c)
			}
		}
		cursor = w.Query.Until
	}
	for _, w := range windows {
		for s, m := range w.Marks {
			if m.EffectiveFrom.After(q.Until) || m.VerifiedThrough.Before(q.Until) {
				continue
			}
			prior, ok := r.Marks[s]
			if ok && prior.EffectiveFrom.Equal(m.EffectiveFrom) && prior.Price != m.Price {
				priorPrice, priorErr := model.ParsePrice(prior.Price)
				markPrice, markErr := model.ParsePrice(m.Price)
				if priorErr != nil || markErr != nil || !auditEqual(priorPrice, markPrice) {
					return evidenceReply{}, errEvidenceArchive
				}
			}
			if !ok || prior.EffectiveFrom.Before(m.EffectiveFrom) || prior.EffectiveFrom.Equal(m.EffectiveFrom) && prior.VerifiedThrough.Before(m.VerifiedThrough) {
				r.Marks[s] = m
			}
		}
	}
	if cursor.Before(q.Until) || len(r.Marks) == 0 {
		return evidenceReply{}, errEvidenceArchive
	}
	return r, nil
}

// filterStartupCash выбирает денежные события строго внутри (AsOf,CoveredUntil).
func filterStartupCash(rows []evidenceCash, from, until time.Time) []evidenceCash {
	out := make([]evidenceCash, 0)
	for _, row := range rows {
		if row.At.After(from) && row.At.Before(until) {
			out = append(out, row)
		}
	}
	return out
}

// sameEvidenceScope связывает архив с конкретным Testnet-развёртыванием.
func sameEvidenceScope(a, b evidenceQuery) bool {
	return a.Environment == b.Environment && a.Account == b.Account && a.UID == b.UID && a.Strategy == b.Strategy && a.Run == b.Run && a.Plan == b.Plan && a.Config == b.Config && a.Revision == b.Revision
}

type evidenceRegistryHandler struct {
	archive evidenceArchiveStore
	key     ed25519.PrivateKey
	now     func() time.Time
	maxAge  time.Duration
}

// ServeHTTP подписывает только свежие запросы, покрытые проверенным архивом.
func (h evidenceRegistryHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost || req.URL.Path != "/v1/evidence" || h.archive == nil || len(h.key) != ed25519.PrivateKeySize || h.now == nil || h.maxAge <= 0 {
		http.Error(w, "evidence unavailable", http.StatusServiceUnavailable)
		return
	}
	var q evidenceQuery
	d := json.NewDecoder(io.LimitReader(req.Body, evidenceLimit+1))
	d.DisallowUnknownFields()
	if d.Decode(&q) != nil || !atEnd(d) || !validEvidenceScope(q) || q.Nonce == "" {
		http.Error(w, "invalid evidence query", http.StatusBadRequest)
		return
	}
	r, err := h.archive.Lookup(req.Context(), q)
	now := h.now().UTC()
	if err != nil || r.IssuedAt.After(now) || now.Sub(r.IssuedAt) > h.maxAge || r.CoveredUntil.After(r.IssuedAt) {
		http.Error(w, "evidence unavailable", http.StatusServiceUnavailable)
		return
	}
	r.Query, r.IssuedAt = q, now
	body, err := json.Marshal(r)
	if err != nil {
		http.Error(w, "evidence unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Momentum-Evidence-Signature", base64.StdEncoding.EncodeToString(ed25519.Sign(h.key, body)))
	_, _ = w.Write(body)
}
