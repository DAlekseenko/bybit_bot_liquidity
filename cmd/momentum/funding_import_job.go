package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// errFundingCommitUnknown означает, что результат записи страницы не подтверждён.
var errFundingCommitUnknown = errors.New("funding import commit outcome unknown")

// fundingSource получает неподписанную страницу событий в заданном включительном окне.
type fundingSource func(context.Context, string, int64, int64) (model.FundingPage, error)

// importFundingPages возобновляет задание и сохраняет не более maxPages страниц.
func importFundingPages(ctx context.Context, db *sql.DB, source fundingSource, key storage.FundingImportWindow, maxPages int) (storage.StoredFundingImport, error) {
	if ctx == nil || db == nil || source == nil || maxPages <= 0 || key.Stream.Environment != "testnet" {
		return storage.StoredFundingImport{}, storage.ErrFundingArgument
	}
	initErr := storage.InitFundingImport(ctx, db, key)
	if initErr != nil && !errors.Is(initErr, storage.ErrFundingImportNotInserted) && !errors.Is(initErr, storage.ErrFundingImportInitUnknown) {
		return storage.StoredFundingImport{}, initErr
	}
	job, err := storage.ReadFundingImport(ctx, db, key)
	if err != nil {
		return storage.StoredFundingImport{}, errors.Join(initErr, err)
	}
	for i := 0; i < maxPages && job.NextEnd != nil; i++ {
		page, err := source(ctx, key.Stream.Symbol, key.LowerTime.UnixMilli(), job.NextEnd.UnixMilli())
		if err != nil {
			return job, errors.Join(errors.New("funding import page fetch failed"), ctx.Err())
		}
		job, err = saveFundingPage(ctx, db, job, page, (*sql.Tx).Commit)
		if err != nil {
			return job, err
		}
	}
	return job, ctx.Err()
}

// saveFundingPage сохраняет курсор и события одной транзакцией, при потере ответа сверяет результат.
func saveFundingPage(ctx context.Context, db *sql.DB, previous storage.StoredFundingImport, page model.FundingPage, commit func(*sql.Tx) error) (storage.StoredFundingImport, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return previous, errors.Join(storage.ErrFunding, ctx.Err())
	}
	defer tx.Rollback()
	want, err := storage.ApplyFundingImportObservation(ctx, tx, previous, page)
	if err != nil {
		return storage.StoredFundingImport{}, err
	}
	if err := commit(tx); err == nil {
		return want, nil
	}
	got, err := storage.ReadFundingImport(ctx, db, previous.Window)
	if err != nil || !sameFundingObservation(got, want) {
		return storage.StoredFundingImport{}, errors.Join(errFundingCommitUnknown, ctx.Err())
	}
	events := page.Events
	if len(events) > 0 {
		rows, err := storage.ReadFundingRange(ctx, db, previous.Window.Stream, events[len(events)-1].FundingTime, events[0].FundingTime, len(events))
		if err != nil || len(rows) != len(events) {
			return storage.StoredFundingImport{}, errors.Join(errFundingCommitUnknown, ctx.Err())
		}
		for i, row := range rows {
			want := events[len(events)-1-i]
			cmp, err := row.Rate.Cmp(want.Rate)
			if err != nil || cmp != 0 || !row.FundingTime.Equal(want.FundingTime) {
				return storage.StoredFundingImport{}, errFundingCommitUnknown
			}
		}
	}
	return got, nil
}

// sameFundingObservation сопоставляет устойчивые метаданные наблюдения для того же окна.
func sameFundingObservation(a, b storage.StoredFundingImport) bool {
	if a.Window.Stream != b.Window.Stream || !a.Window.LowerTime.Equal(b.Window.LowerTime) || !a.Window.UpperTime.Equal(b.Window.UpperTime) ||
		a.Revision != b.Revision || a.Action != b.Action || a.LastPageCount == nil || b.LastPageCount == nil || *a.LastPageCount != *b.LastPageCount {
		return false
	}
	for _, pair := range [][2]*time.Time{{a.NextEnd, b.NextEnd}, {a.LastRequestEnd, b.LastRequestEnd}, {a.LastServerTime, b.LastServerTime}, {a.LastPageOldest, b.LastPageOldest}} {
		left, right := pair[0], pair[1]
		if (left == nil) != (right == nil) || left != nil && !left.Equal(*right) {
			return false
		}
	}
	return true
}
