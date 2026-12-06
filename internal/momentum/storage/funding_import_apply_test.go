package storage

import (
	"database/sql"
	"errors"
	"reflect"
	"testing"

	"bybit_bot_liquidity/internal/momentum/model"
)

// observationPage создаёт типизированную страницу для текущего включительного запроса.
func observationPage(job StoredFundingImport, times ...int64) model.FundingPage {
	p := model.FundingPage{Environment: job.Window.Stream.Environment, Source: "bybit_v5", Category: "linear",
		Endpoint: "https://api-testnet.bybit.com/v5/market/funding/history", Symbol: job.Window.Stream.Symbol,
		StartTime: job.Window.LowerTime, EndTime: *job.NextEnd, ServerTime: *fundingJobTime(1000),
		Events: make([]model.FundingEvent, 0, len(times))}
	for _, at := range times {
		p.Events = append(p.Events, model.FundingEvent{FundingTime: *fundingJobTime(at), Rate: model.Zero()})
	}
	return p
}

// applyFundingTestPage подтверждает ожидаемый результат новым соединением после COMMIT.
func applyFundingTestPage(t *testing.T, db *sql.DB, old StoredFundingImport, p model.FundingPage) StoredFundingImport {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	migrationResult(t, err, nil)
	defer tx.Rollback()
	want, err := ApplyFundingImportObservation(t.Context(), tx, old, p)
	migrationResult(t, err, nil)
	migrationResult(t, tx.Commit(), nil)
	got, err := ReadFundingImport(t.Context(), completionPool(t, db), old.Window)
	migrationResult(t, err, nil)
	if !reflect.DeepEqual(got, want) || got.Revision != old.Revision+1 {
		t.Fatalf("readback=%+v want=%+v", got, want)
	}
	return got
}

// TestApplyFundingImportObservation проверяет варианты продвижения и изоляцию заданий.
func TestApplyFundingImportObservation(t *testing.T) {
	db := fundingJobFixture(t)
	ctx := t.Context()
	for _, tc := range []struct {
		symbol string
		last   []int64
		want   model.FundingPageAction
	}{
		{"BTCUSDT", []int64{25, 0}, model.FundingPageLowerReached},
		{"ETHUSDT", nil, model.FundingPageEmpty},
		{"HYPEUSDT", []int64{1}, model.FundingPageSourceBoundary},
	} {
		k := fundingJobStates()[0].Window
		k.Stream.Symbol = tc.symbol
		migrationResult(t, InitFundingImport(ctx, db, k), nil)
		old, err := ReadFundingImport(ctx, db, k)
		migrationResult(t, err, nil)
		p := observationPage(old, 100, 50)
		step := applyFundingTestPage(t, db, old, p)
		if step.Action != model.FundingPageContinue || step.NextEnd.UnixMilli() != 49 {
			t.Fatal("неверный курсор")
		}
		tx, err := db.BeginTx(ctx, nil)
		migrationResult(t, err, nil)
		_, err = ApplyFundingImportObservation(ctx, tx, old, p)
		fundingJobError(t, err, ErrFundingImportStale)
		migrationResult(t, tx.Commit(), sql.ErrTxDone)
		done := applyFundingTestPage(t, db, step, observationPage(step, tc.last...))
		if done.Action != tc.want || done.NextEnd != nil {
			t.Fatalf("terminal=%+v", done)
		}
		tx, err = db.BeginTx(ctx, nil)
		migrationResult(t, err, nil)
		_, err = ApplyFundingImportObservation(ctx, tx, done, p)
		fundingJobError(t, err, ErrFundingArgument)
	}
	migrationValue(t, db, "SELECT count(*) FROM momentum.funding", "9")
}

// TestApplyFundingImportRollback проверяет конфликт ставки, чужой источник и внешний откат.
func TestApplyFundingImportRollback(t *testing.T) {
	ctx := t.Context()
	db := fundingJobFixture(t)
	k := fundingJobStates()[0].Window
	migrationResult(t, InitFundingImport(ctx, db, k), nil)
	old, err := ReadFundingImport(ctx, db, k)
	migrationResult(t, err, nil)
	seed := observationPage(old, 50)
	tx, err := db.BeginTx(ctx, nil)
	migrationResult(t, err, nil)
	migrationResult(t, AppendFundingPage(ctx, tx, k.Stream, seed), nil)
	migrationResult(t, tx.Commit(), nil)
	p := observationPage(old, 80, 50)
	p.Events[1].Rate, err = model.ParseRate("0.01")
	migrationResult(t, err, nil)
	tx, err = db.BeginTx(ctx, nil)
	migrationResult(t, err, nil)
	_, err = ApplyFundingImportObservation(ctx, tx, old, p)
	fundingJobError(t, err, ErrFundingConflict)
	migrationResult(t, tx.Commit(), sql.ErrTxDone)
	tx, err = db.BeginTx(ctx, nil)
	migrationResult(t, err, nil)
	p = observationPage(old)
	p.Symbol = "ETHUSDT"
	_, err = ApplyFundingImportObservation(ctx, tx, old, p)
	fundingJobError(t, err, ErrFundingArgument)
	tx, err = db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	migrationResult(t, err, nil)
	_, err = ApplyFundingImportObservation(ctx, tx, old, observationPage(old))
	fundingJobError(t, err, ErrFundingTx)
	tx, err = db.BeginTx(ctx, nil)
	migrationResult(t, err, nil)
	_, err = ApplyFundingImportObservation(ctx, tx, old, observationPage(old, 80, 50))
	migrationResult(t, err, nil)
	migrationResult(t, tx.Rollback(), nil)
	got, err := ReadFundingImport(ctx, completionPool(t, db), k)
	migrationResult(t, err, nil)
	if !reflect.DeepEqual(old, got) {
		t.Fatal("откат изменил checkpoint")
	}
	migrationValue(t, db, "SELECT count(*) FROM momentum.funding", "1")
	if _, err := ApplyFundingImportObservation(ctx, nil, old, p); !errors.Is(err, ErrFundingTx) {
		t.Fatal("не обнаружена отсутствующая транзакция")
	}
}
