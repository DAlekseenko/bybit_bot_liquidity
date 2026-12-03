package history

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"bybit_bot_liquidity/internal/momentum/data"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// FreezeRequest задаёт неизменяемое происхождение, окно, опоры модели и необязательное расписание funding.
type FreezeRequest struct {
	Source            data.ManifestSource
	Range             data.ManifestRange
	Symbols           []string
	LoadedAt          time.Time
	AssumptionsFormat string
	Assumptions       []byte
	ExpectedFunding   map[string][]time.Time
}

// FrozenHistory содержит готовые для штатного replay байты без ссылок на исходные срезы.
type FrozenHistory struct {
	Manifest []byte
	SHA256   string
	Objects  map[string][]byte
}

// FreezeHistory читает все потоки одной согласованной транзакцией и материализует проверяемый manifest.
func FreezeHistory(ctx context.Context, db *sql.DB, req FreezeRequest) (FrozenHistory, error) {
	if ctx == nil || db == nil || len(req.Assumptions) == 0 || req.Source.Source != "bybit_v5" || req.Source.Category != "linear" {
		return FrozenHistory{}, ErrHistoryCaptureArgument
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return FrozenHistory{}, errors.Join(ErrHistoryCapture, ctx.Err())
	}
	defer tx.Rollback()
	readers := captureReaders{trade: storage.ReadCandleRangeTx, mark: storage.ReadMarkPriceRangeTx, funding: readFreezeFunding}
	rows, err := captureHistoryTx(ctx, tx, req.Source.Environment, req.Source.DatasetID, req.Symbols, req.Range.Start, req.Range.End, readers)
	if err != nil {
		return FrozenHistory{}, err
	}
	if err := tx.Commit(); err != nil {
		return FrozenHistory{}, errors.Join(ErrHistoryCapture, ctx.Err())
	}
	return encodeFrozenHistory(ctx, req, rows)
}

// readFreezeFunding делит переполненное включительное окно по миллисекундам без предположения о периодичности.
func readFreezeFunding(ctx context.Context, tx *sql.Tx, key storage.FundingStream, start, end time.Time, limit int) ([]model.FundingEvent, error) {
	rows, err := storage.ReadFundingRangeTx(ctx, tx, key, start, end, limit)
	if !errors.Is(err, storage.ErrFundingLimit) || !start.Before(end) {
		return rows, err
	}
	lo := start.UnixMilli()
	mid := time.UnixMilli(lo + (end.UnixMilli()-lo)/2).UTC()
	first, err := readFreezeFunding(ctx, tx, key, start, mid, limit)
	if err != nil {
		return nil, err
	}
	last, err := readFreezeFunding(ctx, tx, key, mid.Add(time.Millisecond), end, limit)
	if err != nil {
		return nil, err
	}
	return append(first, last...), nil
}

// encodeFrozenHistory связывает канонические потоки с их покрытием и снимком допущений.
func encodeFrozenHistory(ctx context.Context, req FreezeRequest, symbols []CapturedSymbol) (FrozenHistory, error) {
	out := FrozenHistory{Objects: make(map[string][]byte)}
	sum := sha256.Sum256(req.Assumptions)
	assumptions := data.ManifestArtifact{Format: req.AssumptionsFormat, SHA256: hex.EncodeToString(sum[:])}
	out.Objects[assumptions.SHA256] = append([]byte(nil), req.Assumptions...)
	manifest := data.ManifestInput{Source: req.Source, Range: req.Range, LoadedAt: req.LoadedAt, ModelAssumptions: assumptions}
	evidence := data.DatasetEvidenceInput{Source: req.Source, Range: req.Range, HistoricalMargin: data.HistoricalMarginEvidence{Status: "unknown", Reason: "historical_margin_rules_not_supplied"}}
	seen := make(map[string]bool, len(symbols))
	for _, s := range symbols {
		seen[s.Symbol] = true
		for _, stream := range []struct{ kind, interval string }{{"trade", "D"}, {"trade", "60"}, {"mark", "D"}, {"mark", "60"}, {"funding", ""}} {
			if err := ctx.Err(); err != nil {
				return FrozenHistory{}, err
			}
			ref, row, raw, err := freezeStream(req, s, stream.kind, stream.interval)
			if err != nil {
				return FrozenHistory{}, err
			}
			manifest.Streams = append(manifest.Streams, ref)
			evidence.Streams = append(evidence.Streams, row)
			out.Objects[ref.Content.SHA256] = raw
		}
	}
	for symbol := range req.ExpectedFunding {
		if !seen[symbol] {
			return FrozenHistory{}, ErrHistoryCaptureArgument
		}
	}
	ev, hash, err := data.EncodeDatasetEvidence(evidence)
	if err != nil {
		return FrozenHistory{}, err
	}
	out.Objects[hash] = ev
	coverage := data.ManifestArtifact{Format: data.DatasetEvidenceFormat, SHA256: hash}
	manifest.MarginEvidence = coverage
	for i := range manifest.Streams {
		manifest.Streams[i].Coverage = coverage
	}
	out.Manifest, out.SHA256, err = data.EncodeManifest(manifest)
	if err != nil {
		return FrozenHistory{}, err
	}
	if err := data.CheckManifestContentBindings(manifest, out.Objects); err != nil {
		return FrozenHistory{}, err
	}
	if err := ctx.Err(); err != nil {
		return FrozenHistory{}, err
	}
	return out, nil
}

// freezeStream кодирует один из пяти потоков и рассчитывает его фактическое покрытие.
func freezeStream(req FreezeRequest, s CapturedSymbol, kind, interval string) (data.ManifestStream, data.StreamEvidence, []byte, error) {
	src := req.Source
	ref := data.ManifestStream{Kind: kind, IntervalCode: interval, Symbol: s.Symbol, Source: src, Range: req.Range}
	row := data.StreamEvidence{Kind: kind, IntervalCode: interval, Symbol: s.Symbol, Range: req.Range}
	base := "https://api-testnet.bybit.com"
	if src.Environment == "mainnet" {
		base = "https://api.bybit.com"
	}
	start, end := req.Range.Start, req.Range.End
	var raw []byte
	var hash string
	var err error
	var bars []storage.StoredCandle
	switch kind {
	case "trade":
		ref.Endpoint, ref.Content.Format = base+"/v5/market/kline", data.TradeCandleContentFormat
		bars = s.TradeDaily
		if interval == "60" {
			bars = s.TradeHourly
		}
		rows := make([]data.TradeCandleContentRow, 0, len(bars))
		for _, v := range bars {
			if v.Confirmed {
				rows = append(rows, data.TradeCandleContentRow(v))
			}
		}
		raw, hash, err = data.EncodeTradeCandleContent(data.TradeCandleContentInput{Environment: src.Environment, DatasetID: src.DatasetID, Source: src.Source, Category: src.Category, Symbol: s.Symbol, IntervalCode: interval, Endpoint: ref.Endpoint, Start: start, End: end, Rows: rows})
	case "mark":
		ref.Endpoint, ref.Content.Format = base+"/v5/market/mark-price-kline", data.MarkPriceContentFormat
		marks := s.MarkDaily
		if interval == "60" {
			marks = s.MarkHourly
		}
		bars = make([]storage.StoredCandle, len(marks))
		confirmed := make([]model.MarkPriceCandle, 0, len(marks))
		for i, v := range marks {
			bars[i] = storage.StoredCandle{OpenTime: v.OpenTime, Confirmed: v.Confirmed}
			if v.Confirmed {
				confirmed = append(confirmed, v)
			}
		}
		raw, hash, err = data.EncodeMarkPriceContent(data.MarkPriceContentInput{Environment: src.Environment, DatasetID: src.DatasetID, Source: src.Source, Category: src.Category, Symbol: s.Symbol, IntervalCode: interval, Endpoint: ref.Endpoint, Start: start, End: end, Rows: confirmed})
	case "funding":
		ref.Endpoint, ref.Content.Format = base+"/v5/market/funding/history", data.FundingContentFormat
		row.Status, row.Reason = "unknown", "expected_funding_schedule_not_supplied"
		if dates, ok := req.ExpectedFunding[s.Symbol]; ok {
			comparison, e := model.CompareFundingCoverage(dates, s.Funding)
			if e != nil {
				return ref, row, nil, e
			}
			row.Status, row.Reason, row.Funding = "compared", "", &data.FundingComparisonEvidence{Expected: dates, Coverage: comparison}
		}
		raw, hash, err = data.EncodeFundingContent(data.FundingContentInput{Environment: src.Environment, DatasetID: src.DatasetID, Source: src.Source, Category: src.Category, Symbol: s.Symbol, Endpoint: ref.Endpoint, Start: start, End: end, Events: s.Funding})
	default:
		return ref, row, nil, ErrHistoryCaptureArgument
	}
	if err != nil {
		return ref, row, nil, err
	}
	if kind != "funding" {
		key := storage.CandleStream{Environment: src.Environment, DatasetID: src.DatasetID, Symbol: s.Symbol, IntervalCode: interval}
		status, e := storage.CheckCandleCoverage(key, start, end, bars)
		if e != nil {
			return ref, row, nil, e
		}
		row.Status = string(status)
	}
	ref.Content.SHA256, row.ContentSHA256 = hash, hash
	return ref, row, raw, nil
}
