package storage

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"bybit_bot_liquidity/internal/momentum/model"
)

// ErrFundingImportStale обозначает несовпадение ожидаемого и сохранённого шага.
var ErrFundingImportStale = errors.New("funding import checkpoint changed")

// ApplyFundingImportObservation записывает funding и продвигает курсор в транзакции вызывающего кода.
func ApplyFundingImportObservation(ctx context.Context, tx *sql.Tx, expected StoredFundingImport,
	page model.FundingPage) (next StoredFundingImport, err error) {
	if tx == nil {
		return next, fundingFailure(ctx, ErrFundingTx)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if ctx == nil || !validStoredFundingImport(expected) || expected.NextEnd == nil || expected.Revision == math.MaxInt64 {
		return next, fundingFailure(ctx, ErrFundingArgument)
	}
	k := expected.Window
	k.LowerTime, k.UpperTime = k.LowerTime.UTC(), k.UpperTime.UTC()
	req := model.FundingPageRequest{Environment: k.Stream.Environment, Symbol: k.Stream.Symbol, Start: k.LowerTime, End: *expected.NextEnd}
	decision, err := model.NextFundingPage(req, page)
	if err != nil {
		return next, fundingFailure(ctx, ErrFundingArgument)
	}
	args, err := fundingImportJobArgs(k)
	if err != nil {
		return next, fundingFailure(ctx, err)
	}
	if err = lockFundingObservation(ctx, tx, args, expected); err != nil {
		return next, err
	}
	count := len(page.Events)
	server, requestEnd := page.ServerTime.UTC(), expected.NextEnd.UTC()
	candidate := StoredFundingImport{Window: k, Revision: expected.Revision + 1, Action: decision.Action,
		LastPageCount: &count, LastServerTime: &server, LastRequestEnd: &requestEnd}
	if decision.Action == model.FundingPageContinue {
		candidate.NextEnd = &decision.NextEnd
	}
	if count > 0 {
		oldest := page.Events[count-1].FundingTime.UTC()
		candidate.LastPageOldest = &oldest
		if err = AppendFundingPage(ctx, tx, k.Stream, page); err != nil {
			return next, err
		}
	}
	args = append(args, candidate.Revision, string(candidate.Action), candidate.NextEnd, requestEnd, server, count, candidate.LastPageOldest)
	res, err := tx.ExecContext(ctx, `UPDATE momentum.funding_import_progress
 SET revision=$6,action=$7,next_end=$8,last_request_end=$9,last_server_time=$10,last_page_count=$11,last_page_oldest=$12
 WHERE environment=$1 AND dataset_id=$2 AND symbol=$3 AND lower_time=$4 AND upper_time=$5`, args...)
	if err != nil {
		return next, fundingFailure(ctx, nil)
	}
	if changed, err := res.RowsAffected(); err != nil || changed != 1 || ctx.Err() != nil {
		return next, fundingFailure(ctx, nil)
	}
	return candidate, nil
}

// lockFundingObservation блокирует задание и происхождение датасета перед записью страницы.
func lockFundingObservation(ctx context.Context, tx *sql.Tx, args []any, expected StoredFundingImport) error {
	var writable bool
	err := tx.QueryRowContext(ctx, `SELECT current_setting('transaction_isolation')='read committed'
 AND current_setting('transaction_read_only')='off'`).Scan(&writable)
	if err != nil {
		return fundingFailure(ctx, nil)
	}
	if !writable {
		return fundingFailure(ctx, ErrFundingTx)
	}
	var rev int64
	var action string
	var cursor sql.NullTime
	var sourceOK bool
	err = tx.QueryRowContext(ctx, `SELECT p.revision,p.action,p.next_end,d.source='bybit_v5' AND d.category='linear'
 FROM momentum.funding_import_progress p JOIN momentum.datasets d USING(environment,dataset_id)
 WHERE p.environment=$1 AND p.dataset_id=$2 AND p.symbol=$3 AND p.lower_time=$4 AND p.upper_time=$5
 FOR UPDATE OF p FOR SHARE OF d`, args...).Scan(&rev, &action, &cursor, &sourceOK)
	if errors.Is(err, sql.ErrNoRows) {
		return fundingFailure(ctx, ErrFundingImportMissing)
	}
	if err != nil {
		return fundingFailure(ctx, nil)
	}
	if !sourceOK {
		return fundingFailure(ctx, ErrFundingDataset)
	}
	if rev != expected.Revision || action != string(expected.Action) || !cursor.Valid || !cursor.Time.Equal(*expected.NextEnd) {
		return fundingFailure(ctx, ErrFundingImportStale)
	}
	return nil
}
