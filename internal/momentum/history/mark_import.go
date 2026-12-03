package history

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

var (
	// ErrMarkImportFetch означает, что источник не подтвердил страницу.
	ErrMarkImportFetch = errors.New("mark import page fetch failed")
	// ErrMarkImportCommitUnknown требует повторной сверки с сохранённым состоянием.
	ErrMarkImportCommitUnknown = errors.New("mark import commit outcome unknown")
)

// MarkImportPageSource получает одну публичную страницу по границам durable задания.
type MarkImportPageSource func(context.Context, string, string, int64, int64) (model.MarkPricePage, error)

// RunMarkImport создаёт либо возобновляет задание и фиксирует не более maxPages переходов.
func RunMarkImport(ctx context.Context, db *sql.DB, source MarkImportPageSource, key storage.MarkImportWindow, maxPages int) (storage.StoredMarkImport, error) {
	if ctx == nil || db == nil || source == nil || maxPages <= 0 || key.Stream.Environment != "testnet" {
		return storage.StoredMarkImport{}, storage.ErrMarkPriceArgument
	}
	initErr := storage.InitMarkImport(ctx, db, key)
	if initErr != nil && !errors.Is(initErr, storage.ErrMarkImportNotInserted) && !errors.Is(initErr, storage.ErrMarkImportInitUnknown) {
		return storage.StoredMarkImport{}, initErr
	}
	job, err := storage.ReadMarkImport(ctx, db, key)
	if err != nil {
		return storage.StoredMarkImport{}, errors.Join(initErr, err)
	}
	for range maxPages {
		if job.Checkpoint.State == "complete" || job.Checkpoint.State == "blocked" {
			break
		}
		job, err = stepMarkImport(ctx, db, source, job, (*sql.Tx).Commit)
		if err != nil {
			return job, err
		}
	}
	return job, ctx.Err()
}

// stepMarkImport получает страницу до начала транзакции и сохраняет цены вместе с курсором.
func stepMarkImport(ctx context.Context, db *sql.DB, source MarkImportPageSource, job storage.StoredMarkImport, commit func(*sql.Tx) error) (storage.StoredMarkImport, error) {
	key := job.Window
	var page *model.MarkPricePage
	if key.LowerOpen.UnixMilli() > 0 {
		p, err := source(ctx, key.Stream.Symbol, key.Stream.IntervalCode, key.LowerOpen.UnixMilli(), job.Checkpoint.NextEnd.UnixMilli())
		if err != nil {
			return job, candleImportStepFailure(ctx, ErrMarkImportFetch, err)
		}
		page = &p
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return storage.StoredMarkImport{}, candleImportStepFailure(ctx, storage.ErrMarkPrices, err)
	}
	defer tx.Rollback()
	next, reason, err := storage.ApplyMarkImportObservation(ctx, tx, key, job.Checkpoint, page)
	if err != nil {
		return storage.StoredMarkImport{}, err
	}
	expected := storage.StoredMarkImport{Window: key, Checkpoint: next, Reason: string(reason)}
	if page != nil {
		observed := page.ServerTime.UTC()
		expected.LastServerTime = &observed
	}
	if err := commit(tx); err != nil {
		return readMarkCommit(ctx, db, expected, page)
	}
	return expected, nil
}

// readMarkCommit подтверждает неопределённый исход по точному курсору и всем ценам страницы.
func readMarkCommit(ctx context.Context, db *sql.DB, want storage.StoredMarkImport, page *model.MarkPricePage) (storage.StoredMarkImport, error) {
	got, err := storage.ReadMarkImport(ctx, db, want.Window)
	if err != nil || got.Checkpoint != want.Checkpoint || got.Reason != want.Reason ||
		(got.LastServerTime == nil) != (want.LastServerTime == nil) ||
		(got.LastServerTime != nil && !got.LastServerTime.Equal(*want.LastServerTime)) {
		return storage.StoredMarkImport{}, errors.Join(ErrMarkImportCommitUnknown, ctx.Err())
	}
	if got.Reason != "" {
		return got, nil
	}
	candles := page.Candles
	rows, err := storage.ReadMarkPriceRange(ctx, db, storage.CandleStream(want.Window.Stream),
		candles[len(candles)-1].OpenTime, candles[0].OpenTime.Add(time.Millisecond), len(candles))
	if err != nil || len(rows) != len(candles) {
		return storage.StoredMarkImport{}, errors.Join(ErrMarkImportCommitUnknown, ctx.Err())
	}
	for i, row := range rows {
		if !equalMarkRow(row, candles[len(candles)-1-i]) {
			return storage.StoredMarkImport{}, ErrMarkImportCommitUnknown
		}
	}
	return got, nil
}

// equalMarkRow сверяет момент, подтверждение и четыре точные цены.
func equalMarkRow(a, b model.MarkPriceCandle) bool {
	if !a.OpenTime.Equal(b.OpenTime) || a.Confirmed != b.Confirmed {
		return false
	}
	for _, pair := range [][2]model.Decimal{{a.Open, b.Open}, {a.High, b.High}, {a.Low, b.Low}, {a.Close, b.Close}} {
		if cmp, err := pair[0].Cmp(pair[1]); err != nil || cmp != 0 {
			return false
		}
	}
	return true
}
